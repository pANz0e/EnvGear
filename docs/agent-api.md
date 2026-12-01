# 智能体基类使用说明

`internal/agent` 把「对话-工具循环」封装了一次。后续模块（worker / analyzer / verifier）
只需要提供系统提示词与工具集，就能复用全部机制，不必重复实现。

## 一行式用法

```go
ag, err := agent.New(agent.Options{
    Name:         "worker",
    Client:       llm.NewOpenAI(llm.OpenAIOptions{...}),
    Prompts:      promptLoader,       // internal/prompts.Loader
    Registry:     registry,           // internal/tools.Registry
    MaxSteps:     30,
    MaxWallClock: 5 * time.Minute,
    Logger:       logger,
})

res, err := ag.Run(ctx, agent.Input{
    PromptName: "worker.system.md",           // prompts/ 目录下的文件名
    PromptVars: map[string]string{"Stage": s.ID, "Goal": s.Goal},
    User:       taskText,
})
```

`res.Answer` 是最终回答，`res.Messages` 是完整转录，`res.ToolRecords` 是每次工具调用。

## 基类提供的能力

| 能力 | 行为 | 相关参数 |
|---|---|---|
| 工具调用循环 | 模型请求工具 → 执行 → 结果回灌 → 继续 | `MaxSteps` |
| 并行工具调用 | 同一轮里的多个工具并发执行 | `ParallelTools` |
| 上下文压缩 | 超阈值时把中段历史摘要化，保留任务原文与最近消息 | `MaxContextChar`、`KeepRecent` |
| 长度兜底 | 模型报上下文超长时先削工具输出再压缩，然后重试同一步 | 自动 |
| 错误恢复 | 网络/限流/5xx 退避重试；鉴权错误直接失败；工具错误回灌给模型 | `MaxRetries`、`ToolTimeout` |
| 重复调用守卫 | 同样参数重复调用同一工具超过 3 次会被拦截并提示换做法 | 自动 |
| 连续失败熔断 | 连续 3 次全失败给出警告，连续 5 次或重复拦截 4 次则强制收尾 | 自动 |
| 墙钟熔断 | 单次会话超过时间预算则强制收尾 | `MaxWallClock` |
| 请求观察 | 每次真正发请求前回调完整消息列表，调度器用它落盘上下文 | `OnRequest` |
| 步数收尾 | 用完步数后要求模型不带工具给出结论 | 自动 |
| 子智能体 | 注册 `spawn_subagent` 后，可把独立子任务隔离到子上下文 | `tools.NewSubAgentTool(ag)` |

## 设计边界（刻意不做）

- 不实现流式输出：规划/分析这类低频调用不值得。
- 不做记忆持久化：转录由调用方落盘（调度器负责）。
- 不做多智能体消息总线：那是调度器的职责，基类只服务「一个智能体一次会话」。
- 不在基类里写业务提示词：提示词统一放 `prompts/`，按名字加载。

## 关于子智能体的注册顺序

`spawn_subagent` 需要持有智能体本身，所以必须**先建智能体、再把工具补进注册表**：

```go
recon := tools.NewReconRegistry(tools.ReconOptions{Env: env, SearchBackend: backend})
ag, _ := agent.New(agent.Options{Registry: recon.Registry, ...})
recon.Registry.Add(tools.NewSubAgentTool(ag))   // 注册表是可变指针，顺序很重要
```

子智能体拿到的是**排除** `spawn_subagent` 与 `background_run` 的工具集副本，
因此不会无限递归，也不会去管理后台任务。

## 工具契约

实现 `tools.Tool` 即可接入：

```go
type Tool interface {
    Name() string
    Description() string           // 给模型看的一句话说明
    Schema() string                // JSON Schema 文本
    Run(ctx context.Context, args json.RawMessage) (string, error)
    Slow() bool                    // true 表示可配合 background_run 后台执行
}
```

约定：

- 返回错误不是致命错误，会被包成 `[error] ...` 文本回灌给模型，让它自己调整。
- 输出会被截断到 `ToolOutputMaxChars`，因此工具应当自己先做压缩（摘要而不是全文）。
- 文件系统工具必须用 `Env.SafePath` 限制在允许的根目录内。
- 规划期工具应当是只读外部世界、只写物料暂存区。

## 提示词维护

- 全部放在 `prompts/`，`<模块>.<用途>.md` 命名。
- 内嵌进二进制（`prompts/prompts.go` 的 `embed`），同时支持磁盘同名目录覆盖，便于调提示词不必重新编译。
- 文件名常量集中在 `internal/prompts.Loader` 旁边，新增模块时在这里加一条。
