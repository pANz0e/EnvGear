# 模型调用日志（llm_calls）

每次调用大模型都会往本地追加一条 JSONL 记录，默认开启。

## 为什么需要它

`transcript.json` 只记录对话消息。它回答不了这些问题：

- 这一步到底发出去多少上下文？是不是上下文太长导致的判断退化？
- 这次调用花了多久？命中重试了吗？
- 模型返回了 `reasoning_content` 之类的字段吗？我们是不是把它丢了？
- 失败的那次是限流还是网络？

日志把这些都记下来，而且是在 `llm.Client` 这一层截获的——**智能体代码完全不感知**。

## 接入方式

装饰器模式，一行代码：

```go
client := llmlog.Wrap(llm.NewOpenAI(opts), recorder, "planner")
```

`recorder` 由调度器在任务开始时创建（`internal/scheduler`），生命周期跟随任务，
各阶段共享同一个记录器，阶段本身不需要管理文件。`resume` / `reexport` 从磁盘恢复任务时
会重新挂上记录器，因此调度器、规划器、执行者、导出翻译的调用都会落盘
（`agent` 字段分别是 `scheduler` / `planner` / `worker/<容器>` / `export/dockerfile`）。

## 文件布局

```
runs/<任务标识>/llm/
  tools.json          本次会话的工具清单（只写一次，避免每行重复）
  calls-000.jsonl     一行一次调用
  calls-001.jsonl     超过 max_file_mb 后轮转
```

## 一行长什么样

```json
{
  "seq": 3,
  "ts": "2026-11-21T21:30:12.345+08:00",
  "agent": "planner",
  "provider": "deepseek",
  "model": "deepseek-chat",
  "attempt": 1,
  "latency_ms": 1840,
  "request": {
    "temperature": 0.2,
    "max_tokens": 0,
    "native_web_search": false,
    "tool_count": 9,
    "context_chars": 15320,
    "messages_total": 7,
    "new_from": 5,
    "context_reset": false,
    "new_messages": [
      {"role": "tool", "chars": 436, "sha1": "9f2c1a3b7d10", "content": "..."}
    ],
    "messages": [
      {"role": "system", "chars": 8100, "sha1": "a1b2c3d4e5f6", "preview": "你是一个…"}
    ]
  },
  "response": {
    "content": "",
    "tool_calls": [{"id": "call_1", "name": "fs_list", "arguments": "{\"path\":\".\"}"}],
    "finish_reason": "tool_calls",
    "usage": {"prompt_tokens": 4210, "completion_tokens": 88, "total_tokens": 4298},
    "native_search_used": false
  }
}
```

字段取舍说明：

| 字段 | 含义 |
|---|---|
| `new_messages` | 本次真正**新增**的消息全文。排查行为主要看这里 |
| `messages` | 完整上下文的结构摘要：角色 / 字符数 / 内容哈希 / 前 120 字符预览 |
| `messages[].content` | 仅在 `full_request: true` 时出现，含全文，可直接回放 |
| `new_from` | 新增消息的起始下标 |
| `context_reset` | 上下文被压缩过（或长度回退），本次整段重记 |
| `response.extra` | 服务商返回但我们没有建模的字段（如 `reasoning_content`），原样保留 |
| `error.transient` | 该错误是否被判定为可重试，和重试逻辑用的是同一套判断 |

## 增量是怎么算的

用**首条消息（系统提示词）的哈希**标识会话——规划器与子智能体的系统提示词不同，
所以共享同一个客户端也不会把两个会话的增量算混。

每次调用比较「上次记录到的消息条数」与「上次最后一条消息的哈希」：

- 都一致 → 只记尾部新增；
- 条数变少、或最后一条消息变了 → 判定为上下文被压缩，整段重记并标 `context_reset`。

宁可重复记录一点，也不让增量算错。日志失真比日志变长麻烦得多。

## 体积与安全

| 参数 | 默认 | 作用 |
|---|---|---|
| `enabled` | `true` | 总开关 |
| `dir` | 空（跟随任务目录） | 日志目录 |
| `full_request` | `false` | 是否额外存完整上下文 |
| `max_line_bytes` | 1 MiB | 单行上限：先裁正文到 2000 字节，再退化为只留元信息 |
| `max_file_mb` | 64 | 单文件轮转阈值 |
| `redact` | `true` | 把 `sk-xxx`、`Bearer xxx` 掩码成 `<REDACTED>` |

**注意**：日志会把用户输入与模型输出原样落盘，可能包含目标环境的口令或内网地址。
`runs/` 已在 `.gitignore` 里，请确认它不落在会被同步或备份的位置。

写日志失败不会中断任务：记录器只累加内部错误计数，调度器在阶段结束时打印一条警告。

## 关闭方法

```yaml
logging:
  llm_calls:
    enabled: false
```

关掉后 `llmlog.Wrap` 直接返回内部客户端，没有任何额外开销。
