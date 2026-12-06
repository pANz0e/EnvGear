// Package prompts 提供提示词加载器：优先磁盘覆盖，回退内嵌默认值。
package prompts

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	promptfs "envgear/prompts"
)

// 提示词文件名约定：<模块>.<角色>.md，例如 planner.system.md。
const (
	PlannerSystem  = "planner.system.md"
	PlannerRepair  = "planner.repair.md"
	PlannerReplan  = "planner.replan.md"
	WorkerSystem   = "worker.system.md"
	VerifyDiagnose = "verify.diagnose.md"
	// SchedulerSystem 是「贯穿整个任务生命周期」的调度智能体提示词。
	SchedulerSystem = "scheduler.system.md"
	// SchedulerSupervise 是「阶段失败修复」的短会话提示词。
	SchedulerSupervise = "scheduler.supervise.md"
	// ExportDockerfile 是「把构建配方翻译成 Dockerfile」的一次性对话提示词。
	ExportDockerfile = "export.dockerfile.md"
	SubAgentSystem   = "shared/subagent.system.md"
	CompactionNote   = "shared/compaction.system.md"
)

// Loader 读取提示词。
type Loader struct {
	embedded fs.FS
	// overrideDir 非空时优先从该目录读取同名文件。
	overrideDir string
}

// New 创建加载器。overrideDir 可以为空，表示只用内嵌提示词。
func New(overrideDir string) *Loader {
	l := &Loader{embedded: promptfs.FS}
	if overrideDir != "" {
		if st, err := os.Stat(overrideDir); err == nil && st.IsDir() {
			l.overrideDir = overrideDir
		}
	}
	return l
}

// OverrideDir 返回当前生效的磁盘覆盖目录（可能为空）。
func (l *Loader) OverrideDir() string { return l.overrideDir }

// Get 读取一份提示词。name 形如 "planner.system.md" 或 "shared/subagent.system.md"。
func (l *Loader) Get(name string) (string, error) {
	name = filepath.ToSlash(strings.TrimSpace(name))
	if name == "" {
		return "", fmt.Errorf("提示词名为空")
	}
	if l.overrideDir != "" {
		p := filepath.Join(l.overrideDir, filepath.FromSlash(name))
		if raw, err := os.ReadFile(p); err == nil {
			return string(raw), nil
		}
	}
	raw, err := fs.ReadFile(l.embedded, name)
	if err != nil {
		return "", fmt.Errorf("找不到提示词 %q（内嵌资源与磁盘覆盖目录都没有）: %w", name, err)
	}
	return string(raw), nil
}

// MustGet 读取失败时 panic，仅用于启动期校验。
func MustGet(l *Loader, name string) string {
	s, err := l.Get(name)
	if err != nil {
		panic(err)
	}
	return s
}

// Names 列出内嵌提示词。
func (l *Loader) Names() []string {
	var out []string
	_ = fs.WalkDir(l.embedded, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		out = append(out, p)
		return nil
	})
	sort.Strings(out)
	return out
}
