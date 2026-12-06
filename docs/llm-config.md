# `configs/llm.yaml` 字段说明

这份文件是**运行侧配置**：决定用哪个模型、每个角色用什么参数、工具怎么用。
它和环境构建计划（`internal/contracts` 里的 Guide IR）是两回事，互不影响——
换模型不会让历史计划失去解释力。

## 加载流程

```
读文件 → yaml 解析 → 补默认值(applyDefaults) → 校验(validate)
```

三条要点：

1. **未知字段会被静默忽略**。yaml 解析是宽松的，所以把 `timeout_sec` 拼成 `timeout` 不会报错，
   只会「不生效」。改动后请用 `envgear doctor` 确认没被跳过。
2. **校验只做硬性检查**：provider 必须有 `name` / `base_url` / `model`，`kind` 只接受 `openai_compatible`，
   角色与 `tools.retrieval.provider` 引用的 provider 必须存在。其余都是「填错就按默认值走」。
3. **字段的「生效情况」在本文件里逐个标注**，因为确实存在「声明了但当前没用上」的字段，
   我不想让你以为它能用。

图例：✅ 生效 · ⚠️ 仅声明（代码不读取，留作元数据/未来扩展） · 按默认值

---

## 1. 顶层

| 字段 | 类型 | 必填 | 默认 | 说明 |
|---|---|---|---|---|
| `schema_version` | string | 否 | 无 | 仅作标识，当前取值 `llm-config/v2`；代码不校验它 |
| `providers` | 数组 | **是** | — | 至少一个模型服务商，见 §2 |
| `roles` | 映射 | 建议 | — | 角色 → 服务商绑定，见 §3 |
| `agent` | 对象 | 否 | 见 §4 | 智能体基类的默认参数 |
| `planner` | 对象 | 否 | 见 §3.2 | 规划器的计划层预算 |
| `scheduler` | 对象 | 否 | 见 §3.1 | 调度方式与墙钟预算 |
| `competition` | 对象 | 否 | 见 §3.2 | 比赛交付（answer.zip） |
| `tools` | 对象 | 否 | 见 §5 | 工具层参数 |
| `logging` | 对象 | 否 | 见 §6 | 模型调用日志 |

---

## 2. `providers[]` —— 模型服务商

```yaml
providers:
  - name: deepseek
    kind: openai_compatible
    base_url: "https://api.deepseek.com/v1"
    api_key_env: "DEEPSEEK_API_KEY"
    model: "deepseek-flash"
    timeout_sec: 180
    context_window_tokens: 128000
    capabilities:
      web_search:
        server_tool: false
      function_calling: true
      long_context: true
```

| 字段 | 类型 | 必填 | 默认 | 生效 | 说明 |
|---|---|---|---|---|---|
| `name` | string | **是** | — | ✅ | 唯一标识；`roles.*.provider` 与 `tools.retrieval.provider` 用它引用 |
| `kind` | string | 否 | `openai_compatible` | ✅ | **只接受这一个值**，其它值直接报错 |
| `base_url` | string | **是** | — | ✅ | 对话地址 = `base_url` + `/chat/completions`；检索地址 = `base_url` + `/tools/search`、`/tools/fetch` |
| `api_key` | string | 否 | 空 | ✅ | 内联密钥。**不推荐**：会落盘进版本库。优先用 `api_key_env` |
| `api_key_env` | string | 否 | 空 | ✅ | 密钥所在的环境变量名，如 `DEEPSEEK_API_KEY` |
| `model` | string | **是** | — | ✅ | 模型名；`roles.<角色>.model` 可覆盖 |
| `timeout_sec` | int | 否 | `180` | ✅ | 单次对话请求超时（秒），覆盖整个请求-响应 |
| `context_window_tokens` | int | 否 | `128000` | ✅ | 模型上下文窗口。**决定压缩阈值**：阈值字符数 = 本值 × 3 × 70% |

`api_key` 与 `api_key_env` 的关系：`api_key` 非空就用它，否则回落到环境变量；
两者都拿不到密钥时，`Resolve` 报错（`--api-key` 命令行参数可临时覆盖）。

### `capabilities` —— 能力声明

```yaml
capabilities:
  web_search:
    server_tool: false
    max_results_per_query: 10
    returns_page_content: false
  function_calling: true
  long_context: true
```

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `web_search.server_tool` | bool | `false` | ✅ | 服务商能否在**对话内**自行检索。为 `true` 时请求里会带上服务端工具条目 |
| `web_search.max_results_per_query` | int | `0` | ⚠️ | 目前不随请求发送，仅作记录 |
| `web_search.returns_page_content` | bool | `false` | ⚠️ | 传给客户端作为元数据，当前无逻辑依赖它 |
| `function_calling` | bool | `false` | ⚠️ | 仅声明。工具的能力默认可用，不受此开关限制 |
| `long_context` | bool | `false` | ⚠️ | 仅声明 |

**`server_tool` 的边界**：它只代表「服务商在对话内自行执行检索」这一种能力（目前只有智谱 GLM 形状）。
服务商提供的**检索接口**（DeepSeek 的 `/v1/tools/search`）不在这里表达，见 §5.1 `tools.retrieval`。

⚠️ **DeepSeek 必须保持 `server_tool: false`**：它的模型内检索叫 `deepseek_web_search`，
形状与 GLM 的 `web_search` 不兼容，开了会被服务端拒绝（400）。

---

## 3. `roles{}` —— 角色绑定

```yaml
roles:
  planner:
    provider: deepseek
    allow_native_web_search: true
    allow_builtin_web_search: true
    max_steps: 32
```

键名是角色名；**当前实际解析 `scheduler` / `planner` / `worker`**。
`scheduler` 缺失时会退回 `planner` 的解析结果；`worker` 缺失时执行阶段会失败。
`pipeline` 调度模式下不需要调度器模型。

| 字段 | 类型 | 必填 | 默认 | 生效 | 说明 |
|---|---|---|---|---|---|
| `provider` | string | **是** | — | ✅ | 必须是 `providers[].name` 之一 |
| `model` | string | 否 | 取 provider 的 `model` | ✅ | 角色级模型覆盖 |
| `allow_native_web_search` | bool | 否 | `false` | ✅ | 是否允许用服务商的服务端检索（还需 provider 的 `server_tool: true` 才真正生效） |
| `allow_builtin_web_search` | bool | 否 | `false` | ✅ | 是否注册自建检索后端。设为 `false` 且没有服务商检索时，`web_search` 会明确报「不可用」 |
| `max_steps` | int | 否 | 取 `agent.max_steps` | ✅ | 该角色的单次会话步数上限 |
| `max_context_chars` | int | 否 | `0` | ✅ | 角色级压缩阈值覆盖；`>0` 时优先于 `agent.max_context_chars` |

### 检索优先级链

`planner_stage.buildRetrievalBackends` 里的顺序：

```
1. 服务端工具     roles.<角色>.allow_native_web_search && provider.capabilities.web_search.server_tool
2. 检索接口       tools.retrieval.provider 指向的 provider 且密钥可用
3. 自建后端       roles.<角色>.allow_builtin_web_search && tools.web_search.builtin_backend
```

前两级都不可用时，`web_search` 仍会注册，但调用会返回「检索后端不可用」的明确说明。

---

### 3.1 `scheduler` —— 调度方式

```yaml
scheduler:
  mode: pipeline            # pipeline（默认）| supervised | llm
  max_wall_clock_sec: 7200
  require_export_verify: true
  supervisor_max_steps: 8
  supervisor_wall_clock_sec: 1800
  supervisor_max_sessions: 2
```

| 字段 | 默认 | 说明 |
|---|---|---|
| `mode` | `pipeline` | `pipeline` 固定六阶段顺序；`supervised` 失败时启动短会话修复者；`llm` 用长会话调度智能体 |
| `max_wall_clock_sec` | `7200` | 调度会话墙钟上限；阶段工具另按计划预算执行 |
| `require_export_verify` | `true` | `finish(success)` 前必须有通过的导出验证；关掉会允许只凭运行期验收成功 |
| `supervisor_max_steps` | `8` | supervised 修复会话的步数上限 |
| `supervisor_wall_clock_sec` | `1800` | supervised 修复会话墙钟；要覆盖被重跑的 execute |
| `supervisor_max_sessions` | `2` | 单任务最多触发几次失败修复 |

调度器角色还需要 `roles.scheduler`（provider / model / max_steps）；`pipeline` 模式下不会调用它，
`supervised` / `llm` 模式下需要。

### 3.2 `planner` —— 规划器计划层预算

```yaml
planner:
  max_stages: 8
  max_steps: 30
  max_wall_clock_sec: 360
  max_validation_experiments: 2
  max_cmds_per_stage: 80
```

| 字段 | 默认 | 硬上限 | 说明 |
|---|---|---|---|
| `max_stages` | `8` | `8` | 计划里的检查点数量；会写进系统提示词 |
| `max_steps` | `roles.planner.max_steps` | `30` | 规划器工具调用步数 |
| `max_wall_clock_sec` | `agent.max_wall_clock_sec` | `360` | 规划器墙钟 |
| `max_validation_experiments` | `2` | `5` | 规划期允许的验证性实验次数 |
| `max_cmds_per_stage` | `80` | `200` | 每个检查点的命令预算；执行侧还有 60 条下限 |

规划器的步数与墙钟也可以继续写在 `roles.planner.max_steps` / `agent.max_wall_clock_sec`；
`planner.*` 显式值优先，但都会被硬上限截断。这些值会以
`{{.MaxSteps}}` / `{{.MaxWallClockSec}}` / `{{.MaxStages}}` / `{{.MaxCmdsPerStage}}` 等形式
注入 `planner.system.md`。

### 3.3 `competition` —— 比赛交付

```yaml
competition:
  enabled: true            # 本工作区默认开启
  task_id: ""               # 留空则从任务描述里的 task-XXXX 提取
  answer_dir: "answer"
  task_prefix: "task-"
  zip: true
```

启用后，最终验证通过会生成 `answer/task-XXXX/{environment,trace,notes.md}` 与 `answer.zip`。
只有「CVE 复现 + 单容器」任务会打包；项目运行或多容器任务会跳过并写日志，
不会让任务失败。

## 4. `agent` —— 智能体基类默认参数

```yaml
agent:
  max_steps: 40
  max_context_chars: 0
  keep_recent_messages: 6
  max_retries: 3
  tool_timeout_sec: 180
  tool_output_max_chars: 24000
  parallel_tool_calls: true
  temperature: 0.2
  max_wall_clock_sec: 300
```

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `max_steps` | int | `40` | ✅ | 单次会话最多几次模型往返；用完会要求模型不带工具给出结论 |
| `max_context_chars` | int | `0` | ✅ | `0` = 按 provider 的 `context_window_tokens` 自动推算；`>0` = 直接用这个字符数 |
| `keep_recent_messages` | int | `6` | ✅ | 压缩时保留最近多少条消息（至少 1） |
| `max_retries` | int | `3` | ✅ | 单次模型调用的重试次数（仅对网络/限流/5xx 生效）。**显式写 `0` 有效**，表示不重试 |
| `tool_timeout_sec` | int | `180` | ✅ | 单次工具调用超时 |
| `tool_output_max_chars` | int | `24000` | ✅ | 单条工具输出回灌给模型前的截断长度 |
| `parallel_tool_calls` | bool | `true` | ✅ | 同一轮的多个工具调用是否并发执行。**显式写 `false` 有效** |
| `temperature` | float | `0.2` | ✅ | 采样温度。**显式写 `0` 有效**（输出更确定） |
| `max_wall_clock_sec` | int | `300` | ✅ | 单次会话墙钟预算，超时强制收尾 |

### 压缩阈值的算法

```
阈值字符数 = context_window_tokens × 3 字符/token × 70%
```

- 128k 窗口 → 268,800 字符
- 1M 窗口 → 约 2,100,000 字符

不写死一个数的原因：128k 与 1M 用同一个阈值，前者会在快满时才压缩，后者会在只用了百分之几时就白压一次。
需要手工压测时再填 `max_context_chars` 覆盖。

---

## 5. `tools` —— 工具层

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `allow_shell_tools` | bool | `false` | ✅ | 总开关：控制 `git_clone` 与 `shell` 是否注册。设为 `false` 这两个工具彻底消失 |

### 5.0 `tools.runtime` —— 执行期参数

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `shell_timeout_sec` | int | `600` | worker 容器内单条命令超时 |
| `shell_summary_bytes` | int | `4000` | 回给 worker 的输出摘要上限；完整输出落盘 |
| `probe_timeout_sec` | int | `60` | 单条检查点探针 / 验收命令超时 |
| `ready_timeout_sec` | int | `120` | 等待容器就绪上限 |
| `max_parallel_workers` | int | `4` | 同时执行的容器数上限 |
| `stage_max_rounds` | int | `3` | 检查点未写 `retries` 时的默认轮次 |
| `max_replans` | int | `2` | 单任务允许的局部重规划次数 |
| `snapshot_after_stage` | bool | `true` | 每个检查点成功后 `docker commit` 一个回滚点 |
| `snapshot_keep` | int | `1` | 每容器最多保留几个快照；产生第二个时清理第一个 |
| `cleanup_snapshots_on_success` | bool | `true` | 任务成功交付后删除全部回滚快照 |
| `rollback_on_retry` | bool | `true` | 检查点重试前回滚到最近成功快照 |
| `cleanup` | string | `keep` | `keep` 保留现场 / `remove` 任务结束回收容器与快照 |
| `resource_budget_ratio` | float | `0.4` | 容器资源总量占宿主可用量的比例上限 |
| `image_mirror` | string | 空 | 镜像加速器前缀；拉取顺序：本地 → 官方 → 加速器 |
| `image_pull_timeout_sec` | int | `900` | 单次镜像拉取上限 |
| `verify_diagnosis` | bool | `true` | 验收未通过时是否调一次 LLM 写归因（不改变判定） |

### 5.1 `tools.retrieval` —— 服务商检索接口

这是「在我们这侧执行的函数工具」：模型通过 function calling 决定何时检索，我们的代码发一次 HTTP 拿结构化结果。

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `provider` | string | 空 | ✅ | 取 `providers[].name`。空 = 不使用服务商检索接口，回退到 `builtin_backend` |
| `search_count` | int | 取 `web_search.max_results` | ✅ | 每次检索返回条数；厂商上限通常 1~50 |
| `search_need_content` | bool | `false` | ✅ | `true` 时服务端在结果里附带网页正文，**显著增大上下文**；一般交给 `web_fetch` 按需取 |
| `use_for_fetch` | bool | `true` | ✅ | `web_fetch` 是否优先用服务商抓取（返回 Markdown）。失败会自动回退本地抓取并写明原因 |

### 5.2 `tools.web_search` —— 检索工具

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `builtin_backend` | string | `duckduckgo` | ✅ | `searxng` \| `duckduckgo` \| `none`。`none` = 不提供自建检索 |
| `base_url` | string | 空 | ✅ | `builtin_backend: searxng` 时**必填**，指向 SearXNG 实例 |
| `max_results` | int | `8` | ✅ | 模型未指定条数时的默认返回数 |
| `timeout_sec` | int | `25` | ✅ | 自建后端（SearXNG / DuckDuckGo）的请求超时 |

### 5.3 `tools.web_fetch` —— 网页抓取

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `max_bytes` | int | `4194304`（4 MiB） | ✅ | 单次抓取读取上限 |
| `timeout_sec` | int | `30` | ✅ | 本地抓取超时；同时启用 25 秒「响应头超时」，防止被中间设备挂住 |
| `max_redirects` | int | `5` | ✅ | 重定向上限，每一跳都会重新做地址过滤 |
| `user_agent` | string | `envgear/0.1 (+recon)` | ✅ | 抓取用的 UA |
| `deny_private_addresses` | bool | **`true`** | ✅ | 是否拒绝回环/私有网段/链路本地地址。安全开关默认开：漏配时宁可抓不到内网页面，也不能把内网地址发出去 |
| `max_total_bytes` | int | `0` | ✅ | 规划期累计抓取上限；`0` 表示不限 |

### 5.4 `tools.download` —— 制品下载

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `max_bytes` | int | `536870912`（512 MiB） | ✅ | 单文件下载上限，超过即中止并删除临时文件 |
| `timeout_sec` | int | `300` | ✅ | 下载客户端超时（比网页抓取长，因为文件大） |
| `sha256_required` | bool | `false` | ✅ | `true` 时**下载必须带 `expected_sha256` 才放行**。适合「可复现优先」的场景：先取官方 `.sha256` 文件再带摘要下载 |

### 5.5 `tools.git_clone` —— 仓库克隆

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `depth` | int | `1` | ✅ | 浅克隆深度，模型未指定时使用 |
| `timeout_sec` | int | `180` | ✅ | 单次克隆超时 |
| `max_repo_mb` | int | `512` | ✅ | 克隆后体积上限；超出会**删除克隆目录并报错**，避免写满磁盘 |

### 5.6 `tools.shell` —— 兜底 shell

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `enabled` | bool | `false` | ✅ | 是否注册 `shell`（还需 `allow_shell_tools: true`） |
| `timeout_sec` | int | `120` | ✅ | 单条命令超时；超时会提示改用 `background_run` |
| `max_output_bytes` | int | `65536` | ✅ | 输出上限，超出截断并标记 |
| `prefer_bash` | bool | `false` | ✅ | Windows 上是否改用 bash。默认用 PowerShell——本机 `bash` 常指向 WSL，工作目录会变成 `/mnt/…`，与项目根不一致 |

安全边界（属于「防误伤」，不是沙箱）：工作目录限制在项目根内、破坏性命令片段被拒绝、
子进程环境剥离所有 `API_KEY` / `TOKEN` / `SECRET` 类变量。

### 5.7 `tools.fs` —— 文件系统工具

| 字段 | 类型 | 默认 | 生效 | 说明 |
|---|---|---|---|---|
| `grep_max_hits` | int | `80` | ✅ | `fs_grep` 单次最多返回的命中行数 |
| `grep_max_file_mb` | int | `2` | ✅ | 检索时跳过的超大文件阈值 |
| `read_max_bytes` | int | `98304`（96 KiB） | ✅ | `fs_read` 单次返回的字节上限 |
| `list_max_items` | int | `400` | ✅ | `fs_list` 最多列出的条目数 |

---

## 6. `logging` —— 日志与模型调用记录

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `worker_cmd_logs` | string | `failures` | `full` 全部保留；`failures` 只保留失败/超时命令的完整输出；`off` 不落盘 |
| `max_cmd_output_bytes` | int | `1048576` | 单条命令 stdout/stderr 上限；超出保留头尾并写截断标记 |
| `planner_transcript` | bool | `true` | `planner/transcript.json` + `raw.txt` |
| `worker_transcripts` | bool | `true` | `workers/*/transcript.json` |
| `evidence` | bool | `true` | 逐条探针的 `stdout.log` / `stderr.log` / `result.json` |
| `scheduler_context` | bool | `true` | `scheduler/context.jsonl` + `last_context.json`（仅 llm 模式） |
| `supervisor_artifacts` | bool | `true` | `supervisor/` 下的修复会话产物 |
| `llm_calls.enabled` | bool | **`true`** | 总开关。没写 = 开启；只有显式写 `false` 才关闭 |
| `llm_calls.dir` | string | 空 | 空 = 落在 `runs/<任务标识>/llm/` |
| `llm_calls.full_request` | bool | `false` | `true` 时额外保存完整上下文，可直接离线回放；体积会大很多 |
| `llm_calls.max_line_bytes` | int | `1048576` | 单行上限；超限先裁正文到 2000 字节，再退化为只留元信息 |
| `llm_calls.max_file_mb` | int | `64` | 单文件轮转阈值 |
| `llm_calls.redact` | bool | `true` | 把 `sk-…`、`Bearer …` 掩码成 `<REDACTED>`；没写 = 开启 |

日志格式见 [`llm-call-log.md`](llm-call-log.md)。

---

## 7. 校验会拒绝什么

| 情况 | 结果 |
|---|---|
| `providers` 为空 | 报错：配置里没有任何 provider |
| provider 缺 `name` / `base_url` / `model` | 报错，指明是第几个 provider |
| provider `name` 重复 | 报错 |
| `kind` 不是 `openai_compatible` | 报错 |
| 角色绑定了不存在的 provider | 报错 |
| `tools.retrieval.provider` 指向不存在的 provider | 报错 |
| 取不到密钥（`api_key` 与 `api_key_env` 都空/环境变量为空） | `Resolve` 报错，提示该设哪个环境变量 |

其余字段填错（例如 `builtin_backend: 拼错`）不会报错，只会按默认值或降级处理——
用 `envgear doctor` 和运行日志确认实际生效情况。

---

## 8. 三种常见配法

### 8.1 DeepSeek + 服务商检索接口（默认推荐）

```yaml
providers:
  - name: deepseek
    base_url: "https://api.deepseek.com/v1"
    api_key_env: "DEEPSEEK_API_KEY"
    model: "deepseek-flash"
    context_window_tokens: 128000
    capabilities:
      web_search:
        server_tool: false      # DeepSeek 的模型内检索形状不同，必须关
tools:
  retrieval:
    provider: "deepseek"        # 用 /v1/tools/search，可控可计数
    use_for_fetch: true         # 抓取也用服务商的，返回 Markdown
roles:
  planner:
    provider: deepseek
    allow_builtin_web_search: true
```

### 8.2 智谱 GLM + 服务端检索

```yaml
providers:
  - name: glm
    base_url: "https://open.bigmodel.cn/api/paas/v4"
    api_key_env: "GLM_API_KEY"
    model: "glm-4-plus"
    capabilities:
      web_search:
        server_tool: true       # 模型在服务端自行检索
        returns_page_content: true
roles:
  planner:
    provider: glm
    allow_native_web_search: true
    allow_builtin_web_search: false   # 有服务端检索了，不必再挂自建后端
```

### 8.3 完全离线 / 不联网

```yaml
tools:
  retrieval:
    provider: ""                # 不用服务商检索
  web_search:
    builtin_backend: none       # 不用自建检索
  shell:
    enabled: false
roles:
  planner:
    provider: deepseek
    allow_native_web_search: false
    allow_builtin_web_search: false
```

此时 `web_search` 调用会返回明确的「检索后端不可用」，规划器会据此改为假设或请求补充信息，
而不是卡在联网上。
