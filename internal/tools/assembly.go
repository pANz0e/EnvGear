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

// ReconOptions 是装配「侦察工具集」的参数。
type ReconOptions struct {
	Env *Env
	// SearchBackend 为 nil 时 web_search 仍会注册，但调用会返回明确的不可用说明。
	SearchBackend SearchBackend
	// NativeSearchNote 在服务商已提供原生检索时给模型一句提示。
	NativeSearchNote string
	// Spawner 为 nil 时不注册 spawn_subagent。
	Spawner Spawner
}

// ReconResult 是装配结果。
type ReconResult struct {
	Registry *Registry
	Runner   *Runner
}

// NewReconRegistry 装配规划期使用的工具集。
//
// 这里刻意只放「读取世界」的工具：文件系统、网页、物料获取、后台执行、子智能体。
// 没有任何可以修改环境或执行任意命令的工具，这是规划期的安全边界。
func NewReconRegistry(opts ReconOptions) *ReconResult {
	env := opts.Env
	reg := NewRegistry()

	// 文件系统（只读）
	reg.Add(NewListTool(env))
	reg.Add(NewReadTool(env))
	reg.Add(NewGrepTool(env))

	// 联网
	reg.Add(NewFetchTool(env))
	reg.Add(NewSearchTool(env, opts.SearchBackend, opts.NativeSearchNote))

	// 物料获取
	reg.Add(NewDownloadTool(env))
	reg.Add(NewUnpackTool(env))
	if env.AllowShell && ToolAvailable("git") {
		reg.Add(NewGitCloneTool(env))
	}

	// 后台执行
	runner := NewRunner(context.Background(), 5*time.Minute, 4)
	reg.Add(NewBackgroundRunTool(runner))
	reg.Add(NewBackgroundPollTool(runner))
	runner.Bind(reg)

	// 子智能体
	if opts.Spawner != nil {
		reg.Add(NewSubAgentTool(opts.Spawner))
	}

	return &ReconResult{Registry: reg, Runner: runner}
}
