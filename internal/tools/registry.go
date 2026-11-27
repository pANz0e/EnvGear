// Package tools 定义工具契约与注册表。
//
// 设计原则：
//   - 工具是纯代码，不调用大模型。
//   - 工具只读外部世界，写入仅限工作目录与物料暂存区。
//   - 工具不执行任意 shell（除显式开启且走白名单的实现）。
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"envgear/internal/llm"
)

// Tool 是一个可被模型调用的工具。
type Tool interface {
	Name() string
	Description() string
	// Schema 返回 JSON Schema 文本。
	Schema() string
	// Run 执行工具。错误会被回传给模型而不是中断会话。
	Run(ctx context.Context, args json.RawMessage) (string, error)
	// Slow 表示该工具可能耗时较久，适合配合 background_run 使用。
	Slow() bool
}

// Meta 是工具可选回传的结构化元数据（例如 shell 的退出码）。
//
// 为什么需要：工具返回值是给人/模型看的文本，但调度器需要**机械可判**的事实
// （命令成功了吗、超时了吗、日志在哪）。让工具顺带写进 Meta，就不必去解析文本。
//
// 用法：调用方把 Meta 放进 ctx，工具通过 MetaFrom 取到并写入。
// 每次工具调用一个独立的 Meta，天然并发安全。
type Meta map[string]string

type metaCtxKey struct{}

// WithMeta 把 Meta 挂到 ctx 上。
func WithMeta(ctx context.Context, m Meta) context.Context {
	if m == nil {
		return ctx
	}
	return context.WithValue(ctx, metaCtxKey{}, m)
}

// MetaFrom 取回 Meta；没有则返回 nil。
func MetaFrom(ctx context.Context) Meta {
	if v, ok := ctx.Value(metaCtxKey{}).(Meta); ok {
		return v
	}
	return nil
}

// SetMeta 是工具侧写元数据的便捷方法（ctx 上没有 Meta 时静默忽略）。
func SetMeta(ctx context.Context, key, value string) {
	if m := MetaFrom(ctx); m != nil {
		m[key] = value
	}
}

// Limits 是工具层的成本闸门。
type Limits struct {
	MaxFetchBytes      int64
	MaxTotalFetchBytes int64
	MaxDownloadBytes   int64
	MaxReadBytes       int
	MaxListItems       int
	GrepMaxHits        int
	GrepMaxFileBytes   int64
	MaxRedirects       int
	UserAgent          string
	DenyPrivate        bool
}

// DefaultLimits 是保守的默认值。
func DefaultLimits() Limits {
	return Limits{
		MaxFetchBytes:      4 << 20,
		MaxTotalFetchBytes: 32 << 20,
		MaxDownloadBytes:   512 << 20,
		MaxReadBytes:       96 << 10,
		MaxListItems:       400,
		GrepMaxHits:        80,
		GrepMaxFileBytes:   2 << 20,
		MaxRedirects:       5,
		UserAgent:          "envgear/0.1",
		DenyPrivate:        true,
	}
}

// Env 是所有工具共享的运行环境。
type Env struct {
	// RootDir 是允许读写的根目录（通常是当前任务的源码/工作目录）。
	RootDir string
	// StagingDir 是物料暂存区，规划期取到的物料落在这里。
	StagingDir string
	// AllowAbsRead 允许**读取**工作目录之外的绝对路径。
	//
	// 规划器需要它：用户会在自然语言里说「源码在 /path/to/proj」，
	// 规划器必须能去确认那个路径真的存在、里面有什么，否则无法把物料路径写进计划。
	// 写操作仍然被限制在工作目录内。
	AllowAbsRead bool
	// AllowShell 决定是否注册需要外部进程的工具（git / tar）。
	AllowShell bool
	// HTTP 是网页抓取用的客户端（短超时）。
	HTTP *http.Client
	// DownloadHTTP 是制品下载用的客户端（长超时，允许大文件）。
	DownloadHTTP *http.Client
	Limits       Limits

	fetchedBytes int64 // 累计抓取字节，用于总量预算
}

// AddFetched 累加抓取字节并返回累计值。
func (e *Env) AddFetched(n int64) int64 {
	return atomic.AddInt64(&e.fetchedBytes, n)
}

// Fetched 返回已抓取字节数。
func (e *Env) Fetched() int64 { return atomic.LoadInt64(&e.fetchedBytes) }

// SafePath 把用户给出的路径解析到允许的根目录之内，阻止路径穿越。
// 允许的根有两个：工作目录（RootDir）与物料暂存区（StagingDir），
// 因为规划期工具产出的路径本来就落在暂存区。
func (e *Env) SafePath(p string) (string, error) {
	roots := e.allowedRoots()
	if len(roots) == 0 {
		return "", fmt.Errorf("工作目录未设置")
	}
	if strings.TrimSpace(p) == "" {
		p = "."
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Join(roots[0], p)
	}
	abs, err := filepath.Abs(abs)
	if err != nil {
		return "", fmt.Errorf("解析路径失败: %w", err)
	}
	if e.AllowAbsRead && filepath.IsAbs(p) {
		// 只读工具（fs_list / fs_read / fs_find / fs_grep）走这条路读到工作目录之外。
		// 写操作不经过 SafePath，仍然被限制在工作目录内。
		return abs, nil
	}
	for _, root := range roots {
		rel, relErr := filepath.Rel(root, abs)
		if relErr != nil {
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return abs, nil
	}
	return "", fmt.Errorf("路径越界（只能访问 %s 之内）: %s", strings.Join(roots, " 或 "), p)
}

func (e *Env) allowedRoots() []string {
	var roots []string
	for _, r := range []string{e.RootDir, e.StagingDir} {
		if r == "" {
			continue
		}
		if abs, err := filepath.Abs(r); err == nil {
			roots = append(roots, abs)
		}
	}
	return roots
}

// StagingPath 把文件名解析到暂存区之内。
func (e *Env) StagingPath(name string) (string, error) {
	if e.StagingDir == "" {
		return "", fmt.Errorf("物料暂存区未设置")
	}
	if err := os.MkdirAll(e.StagingDir, 0o755); err != nil {
		return "", fmt.Errorf("创建暂存区失败: %w", err)
	}
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("缺少文件名")
	}
	// 只取基名，禁止用相对路径逃逸。
	base := filepath.Base(filepath.FromSlash(name))
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("非法文件名: %s", name)
	}
	return filepath.Join(e.StagingDir, base), nil
}

// Registry 是工具注册表。
type Registry struct {
	order  []string
	byName map[string]Tool
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{byName: map[string]Tool{}}
}

// Add 注册一个工具（重名会覆盖，便于测试替身）。
func (r *Registry) Add(t Tool) {
	name := t.Name()
	if _, ok := r.byName[name]; !ok {
		r.order = append(r.order, name)
	}
	r.byName[name] = t
}

// Get 按名字取工具。
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

// Names 返回已注册工具名。
func (r *Registry) Names() []string {
	out := make([]string, len(r.order))
	copy(out, r.order)
	sort.Strings(out)
	return out
}

// Specs 返回给模型的工具说明。
func (r *Registry) Specs() []llm.ToolSpec {
	out := make([]llm.ToolSpec, 0, len(r.order))
	for _, n := range r.Names() {
		t := r.byName[n]
		out = append(out, llm.ToolSpec{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  json.RawMessage(t.Schema()),
		})
	}
	return out
}

// decodeArgs 解析工具参数，出错时给出可读信息。
func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("参数解析失败（应为 JSON 对象）: %w; 原文=%s", err, string(raw))
	}
	return nil
}

// truncateText 截断过长文本，避免把上下文撑爆。
func truncateText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("\n...[已截断，原始长度 %d 字节]", len(s))
}
