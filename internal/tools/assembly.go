package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Spawner 是智能体提供的「派生子智能体」能力。
//
// 定义在 tools 侧、由 agent 侧实现，这样工具包不依赖智能体包，避免循环依赖。
type Spawner interface {
	// Spawn 用给定任务描述启动一个子智能体，返回它的最终回答。
	Spawn(ctx context.Context, task string) (string, error)
}

type subAgentArgs struct {
	Task string `json:"task"`
}

// SubAgentTool 把一个独立子任务交给子智能体处理，返回其结论。
//
// 用途：把「读一个大目录、翻一堆文档」这类会撑爆主上下文的活儿隔离到子上下文里，
// 主智能体只拿到结论。
type SubAgentTool struct{ spawner Spawner }

// NewSubAgentTool 创建 spawn_subagent。
func NewSubAgentTool(s Spawner) *SubAgentTool { return &SubAgentTool{spawner: s} }

func (t *SubAgentTool) Name() string { return "spawn_subagent" }
func (t *SubAgentTool) Slow() bool   { return true }
func (t *SubAgentTool) Description() string {
	return "派生一个子智能体去完成一个独立的调研子任务（例如「阅读这个仓库并总结构建方式」）。" +
		"子智能体有自己独立的上下文与同样的只读工具，只把结论返回给主智能体，因此不会占用主上下文。"
}

func (t *SubAgentTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"task":{"type":"string","description":"交给子智能体的完整任务描述（它看不到主对话，必须自包含）"}},` +
		`"required":["task"]}`
}

func (t *SubAgentTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a subAgentArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if a.Task == "" {
		return "", fmt.Errorf("task 不能为空")
	}
	if t.spawner == nil {
		return "", fmt.Errorf("子智能体能力未启用")
	}
	out, err := t.spawner.Spawn(ctx, a.Task)
	if err != nil {
		return "", fmt.Errorf("子智能体执行失败: %w", err)
	}
	return "【子智能体结论】\n" + out, nil
}

// -----------------------------------------------------------------------------
// 装配
// -----------------------------------------------------------------------------

// Profile 描述一个智能体需要哪些工具组。
//
// 这是「所有 agent 共用同一套装配逻辑」的开关，而不是为某个 agent 写死：
//   - 规划器用 ReconProfile（读外部世界 + 取物料 + shell 兜底）；
//   - 将来的 worker 会用执行 profile（容器内 exec、写文件）；
//   - analyzer 用只读排查 profile。
//
// 新增一种智能体时只需声明一个 Profile，不必复制装配代码。
type Profile struct {
	Name string
	// FS 文件系统只读：fs_list / fs_read / fs_grep
	FS bool
	// Web 联网：web_search / web_fetch
	Web bool
	// Material 物料获取：download / unpack / git_clone
	Material bool
	// Shell 兜底：shell
	Shell bool
	// Background 后台执行：background_run / background_poll
	Background bool
	// SubAgent 子智能体：spawn_subagent
	SubAgent bool
}

// ReconProfile 是规划期使用的工具分组。
//
// 原则：只读外部世界、只写物料暂存区。shell 作为兜底存在，
// 用于专用工具覆盖不到的边角检查，并且带有破坏性命令拦截与密钥剥离。
var ReconProfile = Profile{
	Name:       "recon",
	FS:         true,
	Web:        true,
	Material:   true,
	Shell:      true,
	Background: true,
	SubAgent:   true,
}

// Options 是装配参数。
type Options struct {
	Env *Env
	// SearchBackend 为 nil 时 web_search 仍会注册，但调用会返回明确的不可用说明。
	SearchBackend SearchBackend
	// SearchDefaultMax 是 web_search 未指定条数时的默认值。
	SearchDefaultMax int
	// FetchBackend 为 nil 时 web_fetch 只用本地 HTTP 抓取。
	FetchBackend Fetcher
	// NativeSearchNote 在服务商已提供原生检索时给模型一句提示。
	NativeSearchNote string
	// Shell 是兜底 shell 工具的配置。
	Shell ShellOptions
	// Material 是物料获取工具（download / git_clone）的配置。
	Material MaterialOptions
	// Spawner 为 nil 时不注册 spawn_subagent。
	Spawner Spawner
}

// Result 是装配结果。
type Result struct {
	Registry *Registry
	Runner   *Runner
}

// Assemble 按 profile 装配工具集。
//
// 这里刻意只放「读取世界与准备物料」的工具：没有能修改容器、能改系统配置的入口。
// 唯一可能产生副作用的 shell 带拦截规则，且只用于兜底。
func Assemble(profile Profile, opts Options) *Result {
	env := opts.Env
	reg := NewRegistry()

	if profile.FS {
		reg.Add(NewListTool(env))
		reg.Add(NewReadTool(env))
		reg.Add(NewGrepTool(env))
		reg.Add(NewFindTool(env))
	}

	if profile.Web {
		reg.Add(NewFetchTool(env, opts.FetchBackend))
		reg.Add(NewSearchTool(env, opts.SearchBackend, opts.NativeSearchNote, opts.SearchDefaultMax))
	}

	if profile.Material {
		reg.Add(NewDownloadTool(env, opts.Material))
		reg.Add(NewUnpackTool(env))
		if env.AllowShell && ToolAvailable("git") {
			reg.Add(NewGitCloneTool(env, opts.Material))
		}
	}

	if profile.Shell && opts.Shell.Enabled {
		reg.Add(NewShellTool(env, opts.Shell))
	}

	var runner *Runner
	if profile.Background {
		runner = NewRunner(context.Background(), 5*time.Minute, 4)
		reg.Add(NewBackgroundRunTool(runner))
		reg.Add(NewBackgroundPollTool(runner))
	}

	// 子智能体工具需要持有智能体本身，因此注册表先建好、由调用方在建成智能体后补进来。
	// 这里只保证 profile 请求了才允许补。
	if profile.SubAgent && opts.Spawner != nil {
		reg.Add(NewSubAgentTool(opts.Spawner))
	}

	if runner != nil {
		runner.Bind(reg)
	}
	return &Result{Registry: reg, Runner: runner}
}

// AllowsSubAgent 告诉调用方是否需要（以及允许）事后补注册 spawn_subagent。
func (p Profile) AllowsSubAgent() bool { return p.SubAgent }
