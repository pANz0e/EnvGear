// Package exec 是与「容器内执行」打交道的最小原语。
//
// 它只做四件事：在指定目标里跑一条命令、捕获输出、按上限截断、把断言求值成通过/失败。
// 三个调用者共用它：
//   - 派发循环跑 stage 探针
//   - 验收阶段跑 oracle
//   - worker 的 shell 工具
//
// 刻意不包含：重试、修复策略、状态机。那些是上层的事。
package exec

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"envgear/internal/contracts"
)

// ControlTarget 是「在宿主机上执行」的特殊目标名，与计划里的 "@control" 一致。
const ControlTarget = "@control"

// Spec 描述一次执行请求。
type Spec struct {
	// Target 是容器名；等于 ControlTarget 时在宿主机执行。
	Target string
	// Cmd 是要执行的命令，交给 sh -lc 解释。
	Cmd string
	// Timeout 为 0 时取默认值。
	Timeout time.Duration
	// OutDir 非空时把完整 stdout/stderr 落盘到该目录。
	OutDir string
	// SummaryBytes 是回传给调用方的摘要上限（头尾各取一半）。
	SummaryBytes int
}

// Result 是一次执行的观测结果。
type Result struct {
	ExitCode int
	// Stdout 是完整标准输出（超过硬上限会被截断），用于断言求值。
	Stdout string
	// Stderr 同上。
	Stderr string
	// Summary 是给模型看的摘要：头部 + 尾部，中间用标记代替。
	Summary string
	// TimedOut 表示因超时被中止。
	TimedOut bool
	Duration time.Duration
	// StdoutPath / StderrPath 是完整日志落盘位置，未落盘时为空。
	StdoutPath string
	StderrPath string
}

// Runner 执行命令。
type Runner interface {
	Run(ctx context.Context, spec Spec) (Result, error)
}

const (
	defaultTimeout  = 60 * time.Second
	defaultSummary  = 4000
	hardCaptureSize = 16 << 20
)

func withDefaults(s Spec) Spec {
	if s.Timeout <= 0 {
		s.Timeout = defaultTimeout
	}
	if s.SummaryBytes <= 0 {
		s.SummaryBytes = defaultSummary
	}
	return s
}

// Eval 用 Expect 判定一次执行结果。
//
// 只处理三种能直接从观测求值的断言：exit_code / stdout_matches / stdout_equals，
// 外加 negative_check 用的 not_triggered（期望「不触发」= 命令非零退出）。
// 需要额外探测的条件（如文件存在）应当由计划写成 `test -f /path` 命令。
//
// 关于 `stdout_matches` 的一个关键细节：Go 的正则里 `$` 表示「文本结束」，
// **不会**像 PCRE 那样匹配结尾换行之前的位置。而计划作者（包括模型）几乎
// 一定会写 `^某个值$`，而命令输出天然带一个换行。如果只按原文匹配，
// 这类断言会全部误判为失败（实测踩到过：CVE 回调明明打到了，却被判 fail）。
// 所以这里先按原文匹配，再按「去掉尾部换行」匹配一次。
func Eval(e contracts.Expect, r Result) (bool, string) {
	if e.ExitCode != nil && r.ExitCode != *e.ExitCode {
		reason := fmt.Sprintf("退出码 %d，期望 %d", r.ExitCode, *e.ExitCode)
		if r.TimedOut {
			reason = fmt.Sprintf("执行超时（%s），期望退出码 %d", r.Duration.Round(time.Millisecond), *e.ExitCode)
		}
		return false, reason
	}
	if e.StdoutMatches != "" {
		re, err := regexp.Compile(e.StdoutMatches)
		if err != nil {
			return false, "断言里的正则非法: " + err.Error()
		}
		if !re.MatchString(r.Stdout) && !re.MatchString(trimTrailingNewlines(r.Stdout)) {
			return false, fmt.Sprintf("stdout 没有匹配 /%s/", e.StdoutMatches)
		}
	}
	if e.StdoutEquals != "" {
		if strings.TrimRight(r.Stdout, "\r\n") != strings.TrimRight(e.StdoutEquals, "\r\n") {
			return false, "stdout 与期望值不完全一致"
		}
	}
	if e.NotTriggered != nil {
		triggered := r.ExitCode == 0
		if triggered == *e.NotTriggered {
			// 期望「不触发」而实际触发了，或反过来。
			if *e.NotTriggered {
				return false, "命令意外成功，说明目标被触发（期望不触发）"
			}
			return false, "命令失败，但期望它成功"
		}
	}
	return true, "ok"
}

// trimTrailingNewlines 去掉结尾的所有换行符，用于容忍 `^value$` 这类断言。
// Go 正则里 $ 表示「文本结束」，不会匹配结尾换行之前的位置；而命令输出天然带换行。
func trimTrailingNewlines(s string) string { return strings.TrimRight(s, "\r\n") }

// summarize 生成「头部 + 尾部」摘要，中间用标记代替。
func summarize(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	half := limit / 2
	head := s[:half]
	tail := s[len(s)-half:]
	return head + fmt.Sprintf("\n...[中间省略 %d 字节，可用 read_log / grep_log 查看全文]...\n", len(s)-limit) + tail
}

// captureBuffer 在内存里保留最多 hardCaptureSize 字节，超出即丢弃后续内容并标记。
type captureBuffer struct {
	buf       []byte
	truncated bool
	limit     int
}

func newCaptureBuffer() *captureBuffer {
	return &captureBuffer{buf: make([]byte, 0, 4096), limit: hardCaptureSize}
}

func (c *captureBuffer) Write(p []byte) (int, error) {
	room := c.limit - len(c.buf)
	if room <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > room {
		c.buf = append(c.buf, p[:room]...)
		c.truncated = true
		return len(p), nil
	}
	c.buf = append(c.buf, p...)
	return len(p), nil
}

func (c *captureBuffer) String() string {
	s := string(c.buf)
	if c.truncated {
		s += "\n...[完整输出超过内存上限，已截断；完整日志见落盘文件]"
	}
	return s
}
