# 联网检索的两条路径与选型

DeepSeek 提供两条**完全不同**的联网能力。判断该用哪条，决定了检索可不可控、可不可计数、要不要付按次费用。

## 路径 A：Search / Fetch 独立接口（本项目采用）

```
POST https://api.deepseek.com/v1/tools/search   {query, count, need_content}
POST https://api.deepseek.com/v1/tools/fetch    {url}
Authorization: Bearer <key>
```

- 这是**普通 HTTP 调用**，由我们的代码执行。
- 在我们的架构里它是一个**函数工具的后端**：模型通过 function calling 决定何时检索，
  我们发一次请求拿结构化结果，再回灌给模型。
- 返回结构化 `results[]`：`title / url / snippet / summary / content / site_name / date / authority / rerank_score`。
- Fetch 直接返回 **Markdown 正文**，比本地剥 HTML 质量高得多。
- 支持 `site:` / `-site:` / `lang:` / `after:` / `before:` / `"精确短语"` 等检索语法。
- 计费：每 1,000 次成功请求 ¥5（Search、Fetch 各 5 元）。失败或无结果不计费。
- 限速：Search 100 QPS、Fetch 25 QPS（账号级）。

## 路径 B：联网工具（服务端工具）

```json
"tools": [
  {"type": "deepseek_web_search"},
  {"type": "deepseek_read_url"}
]
```

- 工具在**服务商侧**执行，客户端不执行任何东西。
- 模型自己决定搜不搜、搜几次；我们无法精确计数。
- 要求模型是 `deepseek-flash`；`tool_choice` 不能指定这两个工具。
- 响应里工具调用在扩展字段 `message.server_tool_calls`（按「步」组织，每步带自己的 `reasoning_content`），
  引用在 `message.annotations`；网页正文被服务端消化，只回传 sources/page 与加密 `signature`。
- 与思考模式组合成「深度思考搜索」。
- 计费：**不计费**，只算 token。
- 多轮时必须把 assistant 消息连同 `server_tool_calls` 原样回传，否则之前读过的网页不再进入上下文。

## 官方定位与我们的选择

文档明确区分了两者：**联网工具为 Chatbot 设计，Agent 或自己的程序应当用 Search / Fetch 接口。**

规划器属于后者，因此选路径 A。理由不是省钱（每次检索 ¥0.005 可忽略），而是三条结构性理由：

1. **可控**：一问一检索，什么时候查、查几次由我们的代码决定。
2. **可审计**：每次检索是一次可计数的 HTTP 调用，能精确写进计划的 `recon_summary`。
3. **可取舍**：结果结构完整，能自己裁剪、自己决定要不要取正文。

代价是可控性换来的那点费用，以及要自己管「检索 → 挑地址 → 抓正文」的流程——而这条流程本来就是我们要的。

## 本项目的落点

| 能力 | 实现 | 配置 |
|---|---|---|
| 检索 | `tools.DeepSeekRetrieval` 实现 `SearchBackend` | `tools.retrieval.provider` |
| 抓取 | 同一个类型实现 `Fetcher`，`web_fetch` 优先用它 | `tools.retrieval.use_for_fetch` |
| 兜底 | 未配置服务商时回退 SearXNG / DuckDuckGo + 本地 HTTP 抓取 | `tools.web_search.builtin_backend` |

**失败不会中断规划**：服务商抓取失败（404/403 等）时 `web_fetch` 自动回退本地抓取，
并在输出里写明 `（服务商抓取失败，已回退本地抓取：…）`；检索后端不可用只影响 `web_search` 这一个工具。

**安全约束**：即使把抓取交给服务商，地址仍先过一遍本地过滤——
内网/回环地址不会被发到第三方去。

## 关于「原生检索」开关

配置里只有两个开关，各自表达一件独立的事，不再有第三种模式：

| 配置 | 表达什么 |
|---|---|
| `capabilities.web_search.server_tool: true` | 服务商能在**对话内**自行检索（服务端工具） |
| `tools.retrieval.provider: "deepseek"` | 服务商提供**可调用的检索接口**（我们这侧执行） |

`server_tool` 走的是**智谱 GLM 形状**的请求：

```json
{"type": "web_search", "web_search": {"enable": true, "search_result": true}}
```

这与 DeepSeek 的 `deepseek_web_search` **不兼容**。因此：

- GLM（或同形状的服务商）→ `server_tool: true`
- DeepSeek → **必须 `server_tool: false`**，改用 `tools.retrieval`

如果对 DeepSeek 误开 `server_tool`，请求里的工具条目会被服务端拒绝（400）。

## 优先级链

`scheduler.buildRetrievalBackends` 里的顺序，回答「有就用服务商的，没有就用我们的」：

1. **服务端工具**（`server_tool: true`）→ 模型在服务端检索，我们不干预、不计数
2. **检索接口**（`retrieval.provider` 非空且密钥可用）→ 我们这侧的函数工具，可控可计数
3. **自建后端**（`web_search.builtin_backend`）→ SearXNG / DuckDuckGo

抓取（`web_fetch`）单独一条：`retrieval.use_for_fetch: true` 时优先用服务商 Fetch（返回 Markdown），
失败自动回退本地 HTTP 抓取并写明原因。

密钥缺失或 provider 不存在时只会告警并回退，**不会让整次规划失败**。

## 验证方式

单元测试用 `httptest` 覆盖请求形状、字段映射、错误分类与回退逻辑，不需要网络。

另有两条**真实接口**测试，默认跳过：

```powershell
$env:ENVGEAR_LIVE_TEST = "1"
$env:DEEPSEEK_API_KEY = "sk-..."
go test ./internal/tools/ -run Live -v
```

它们存在的意义是：官方文档里的字段名（`summary` / `site_name` / `authority` / `date`）
是照着文档实现的，必须用真实响应校验一次，否则只是「文档一致性测试」。
注意这两条会真实计费（每次检索 ¥0.005 量级）。
