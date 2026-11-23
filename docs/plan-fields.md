# `plan.yaml` / `plan.json` 字段说明

这份文档逐个说明计划（`contracts.Plan`）里的**每一个字段**：它是什么意思、谁在读它、
以及**它在当前代码里到底有没有生效**。

字段被声明、被 `Normalize` 补默认值、被 `Validate` 校验，都不等于「起作用」。
所以每个字段都标了实际状态：

| 标记 | 含义 |
|---|---|
| ✅ **生效** | 有代码读取，且会影响实际行为 |
| 📋 **仅记录** | 会写进报告 / 落盘 / 展示给人，但不驱动任何行为 |
| 🔍 **仅校验** | 只被校验器或 `Normalize` 用到，运行时不读 |
| ❌ **未使用** | 声明了，但全代码没有任何读取 |

> 一轮审计后新增的接线（本轮接上的）：`budget.max_wall_clock_sec`、`budget.max_cmds_per_stage`、
> `stages[].max_rounds`、`targets[].depends_on`、`cleanup.on_failure`、`cleanup.snapshot_after_stage`。

---

## 1. 顶层 `Plan`

| 字段 | 类型 | 必填 | 状态 | 说明 |
|---|---|---|---|---|
| `plan_id` | string | 否 | 📋 | 计划标识，落盘用。运行时不做处理 |
| `task_id` | string | 是（校验会查） | 📋 | 计划归属的任务；**compose 项目名现在取自「运行」的 taskId，不是它**（用 `--plan` 反复跑时才知道为什么） |
| `revision` | int | 否（默认 1） | 📋 | 计划版本号。重规划未实现，但报告里会显示「第 N 版」 |
| `decision` | string | 是 | ✅ | `proceed` / `need_info` / `need_confirmation`。`need_info` 会让 prepare 与 execute 直接跳过 |
| `decision_reason` | string | 否 | 📋 | 写进 summary.md |
| `confidence` | number | 否 | 📋 | 写进 summary.md |
| `assumptions[]` | array | 否 | 📋 | 写进 summary.md；planner 被要求「缺项必须假设并留痕」 |
| `open_questions[]` | array | 否 | ✅ | `decision == need_info` 时打印到 stderr，任务停住等人 |
| `traceability[]` | array | 否 | 📋 | 设计理由，渲染进 summary.md 的「设计理由」一节 |
| `recon_summary` | object | 否 | ✅ + 📋 | 侦察统计，写进 summary.md；其中 `search_backend` 由系统实测值覆盖模型自报值 |

`assumptions[]` 子字段：`id` / `statement` / `basis` / `if_wrong` —— 全部 📋（只进报告）。
`traceability[]` 子字段：`stage` / `why` —— 📋（报告渲染）。

`recon_summary` 子字段：

| 字段 | 状态 | 说明 |
|---|---|---|
| `tool_calls` | ✅ + 📋 | 实际工具调用次数（系统统计后覆盖模型自报） |
| `materials_fetched` | ✅ + 📋 | 成功取到的物料数 |
| `search_backend` | ✅ + 📋 | 实际用的检索后端（`deepseek` / `duckduckgo` / `native` / `none`） |
| `search_queries` | ✅ + 📋 | 检索次数 |
| `urls_fetched` | ✅ + 📋 | 抓取/下载次数 |
| `blocked_addresses` | 📋 | 被地址过滤拦下的请求；当前不填充 |
| `degraded` | 📋 | 是否发生过检索降级；当前恒为 false（降级本身在日志里） |

---

## 2. `guide.task`

| 字段 | 类型 | 必填 | 状态 | 说明 |
|---|---|---|---|---|
| `task_id` | string | 是 | 📋 | 任务标识 |
| `kind` | string | 是 | 🔍 | `cve_repro` / `project_run`；只被校验器用来判「CVE 任务必须有 cve_id」 |
| `summary` | string | 否 | 📋 | 一句话摘要，渲染进 summary.md 的「任务摘要」 |
| `raw_input` | string | 否 | ❌ | 用户原话。真实用户输入是运行时从命令行传的，计划里这份没人读 |
| `inputs` | object | 否 | 🔍 | 结构化输入，见下 |
| `planning` | object | 否 | 部分 | 规划自由度，见下 |

### 2.1 `guide.task.inputs`

| 字段 | 状态 | 说明 |
|---|---|---|
| `cve_id` | 🔍 | 只被校验器检查（`kind == cve_repro` 时必填） |
| `component` | ❌ | 受影响组件。无读取方 |
| `affected_versions` | ❌ | 受影响版本区间。无读取方 |
| `repo_url` | ❌ | 计划里保留的溯源地址。**没有读取方**——真正的物料来源在 `materials[].origin.url` |
| `commit` | ❌ | 提交号。无读取方 |
| `language` | ❌ | 语言。无读取方 |
| `run_hint` | ✅ | 写进 worker 的派发消息（「项目运行方式」）+ summary.md，见第 12 节 |

### 2.2 `guide.task.planning`

| 字段 | 状态 | 说明 |
|---|---|---|
| `allow_autofill` | ❌ | 计划里这份不驱动行为；真正起作用的是命令行的 `--allow-autofill` |
| `max_stage_count` | 🔍 | 只用于校验时「stage 数超上限 → 警告」 |
| `allow_network_egress` | ❌ | 无读取方。容器出口网络目前不受此字段控制 |

---

## 3. `guide.base`

| 字段 | 状态 | 说明 |
|---|---|---|
| `provider` | 🔍 | 只会被补成 `docker` 并参与校验；实际执行固定用 docker |
| `arch` | ❌ | 无读取方（**这是个真实缺口**：跨架构镜像还没支持） |
| `network_policy.egress` | ❌ | 无读取方。容器出口策略目前不生效 |

---

## 4. `guide.budget`

这一组是**任务级预算**，与运行侧配置 `tools.runtime` / `agent` 是两层：
计划写的是「这个任务要多少」，配置写的是「默认给多少」。计划优先。

| 字段 | 状态 | 说明 |
|---|---|---|
| `max_rounds` | ❌ | 整任务「失败→修复」轮次上限。任务级修复循环未实现（目前只有 stage 级重试） |
| `max_wall_clock_sec` | ✅ | **本轮接上**：execute 阶段用它设 `context` 超时，到点停止派发 |
| `max_cmds_per_stage` | ✅ | **本轮接上**：worker 的 `shell` 工具在每个 stage 内按此计数，超限直接拒绝执行并提示收尾 |
| `max_llm_calls` | ❌ | 全局 LLM 调用上限。无读取方 |
| `max_replans` | ❌ | 重规划次数上限。重规划未实现 |
| `max_plan_retries` | ❌ | 规划整体重试上限。规划重试未实现 |

---

## 5. `guide.evidence`

| 字段 | 状态 | 说明 |
|---|---|---|
| `stdout_tail_lines` | ❌ | 无读取方。摘要长度实际由 `tools.runtime.shell_summary_bytes` 决定 |
| `keep_full_log` | ❌ | 无读取方。**现在恒为「保留全量」**（这是刻意的，但字段没起作用） |
| `capture_artifacts` | ❌ | 无读取方。`stages[].artifacts` 也没实现，所以产物收集整体未实现 |
| `dir` | ❌ | 无读取方。证据目录实际是 `runs/<任务>/evidence/` |

**结论**：整个 `evidence` 段目前都不生效。其中 `dir` 与 `keep_full_log` 是**故意不接**的（理由见 13.4），`capture_artifacts` 依赖尚未实现的产物收集。

---

## 6. `guide.materials[]`

| 字段 | 状态 | 说明 |
|---|---|---|
| `name` | ✅ | 用于日志、报告、`version_pin.source: material:<名>` 的引用解析 |
| `kind` | 📋 | 只在报告里显示 |
| `staging_path` | ✅ | **宿主侧路径，直接作为 compose 的只读挂载源** |
| `sha256` | 📋 | 只写进报告。**运行时不做校验**（下载时校验发生在 `download` 工具里） |
| `size_bytes` | ❌ | 无读取方 |
| `origin.url` | 📋 | 只在报告里显示（审计用） |
| `origin.ref` | ❌ | 无读取方 |
| `origin.tool` | ❌ | 无读取方 |
| `origin.fetched_at` | ❌ | 无读取方 |
| `expose[].target` | ✅ | 决定挂给哪个容器 |
| `expose[].to` | ✅ | **容器内挂载路径**，worker 与探针都用它 |
| `expose[].mode` | ✅ | `ro` / `rw` → 挂载只读与否 |
| `verify[]` | ✅ | 拓扑准备阶段在容器内跑（用容器内路径），失败则整个准备阶段失败 |

---

## 7. `guide.network`

| 字段 | 状态 | 说明 |
|---|---|---|
| `mode` | ❌ | 只会被补成 `task_bridge`；无读取方 |
| `name` | ✅ | 网络逻辑名，实际网络 = `<project>_<name>` |
| `internal_only` | ❌ | 无读取方 |
| `publish[].target` | ✅ | 哪个容器发布端口 |
| `publish[].host_port` | ✅ | `0` → 只写容器端口，由 docker 随机分配 |
| `publish[].container_port` | ✅ | 容器侧端口 |
| `publish[].port` / `protocol` | ❌ | 无读取方（`publish` 用的是 `container_port`） |

---

## 8. `guide.targets[]`

| 字段 | 状态 | 说明 |
|---|---|---|
| `name` | ✅ | **逻辑容器名**，实际容器名 = `<project>-<name>` |
| `role` | ✅ | 写进 worker 系统提示词（`victim` / `attacker` / `service`） |
| `image` | ✅ | 直接用于 compose；本地缺失时按 `image_mirror` 拉取 |
| `command` | ✅ | 空壳常驻命令，默认 `sleep infinity` |
| `workdir` | ✅ | compose `working_dir` + worker 提示词里的默认工作目录 |
| `resources.cpus` | ✅ | compose `cpus` |
| `resources.memory` | ✅ | compose `mem_limit`（`2Gi` → `2g`） |
| `ports[].port` | 🔍 | 只用于校验 `links` 的端口一致性 |
| `ports[].protocol` | ❌ | 无读取方 |
| `env` | ✅ | compose `environment` |
| `depends_on` | ✅ | **本轮接上**：转成 compose `depends_on`（只保证启动顺序，不保证就绪） |
| `ready_probe` | ✅ | 拓扑准备阶段在容器内跑，失败则准备阶段失败 |

---

## 9. `guide.links[]`

| 字段 | 状态 | 说明 |
|---|---|---|
| `from` | ✅ | 用来给 `from` 容器的 worker 提示「同网络有哪些对端」；也参与校验 |
| `to` | ✅ | 同上（显示对端别名）、参与校验 |
| `protocol` | ❌ | 无读取方 |
| `port` | ✅ | 显示在 worker 提示里；也参与校验（端口必须在目标容器 `ports` 里） |
| `alias` | ✅ | 显示给 worker 的访问别名 |

注意：同一网络内容器名本来就能解析，`links` 是**语义约束与提示**，不是网络配置。

---

## 10. `guide.stages[]`

| 字段 | 状态 | 说明 |
|---|---|---|
| `id` | ✅ | 图节点 ID；证据目录、快照标签都用它 |
| `target` | ✅ | 执行容器（逻辑名）或 `@control` |
| `depends` | ✅ | 物化成 DAG 的边 |
| `goal` | ✅ | 写进 worker 派发消息 |
| `version_pin.package` / `version` / `source` | ✅ | 写进 worker 派发消息；`source` 为 `material:<名>` 时校验器会核对物料存在 |
| `version_pin.verify` | ❌ | 无读取方（自校验靠 `probe`） |
| `precondition[]` | ✅ | 派发前跑，全过则整段 `skipped` |
| `action.hint` | ✅ | 写进 worker 派发消息 |
| `action.constraints` | ✅ | 写进 worker 派发消息（作为「必须遵守」） |
| `action.timeout_sec` | ✅（弱） | 只作为「建议在 N 秒内完成」写进消息，**不做强制超时**（强制超时用的是 shell 工具超时） |
| `expected_phase` | ✅ | 写进 worker 消息（告诉它这是 build/runtime/verify）；也参与校验 |
| `probe[]` | ✅ | 内核执行、判定 stage 成败 |
| `probe[].soft` | ✅ | `true` 时失败只告警、不阻塞推进 |
| `artifacts[]` | ❌ | 无读取方（产物收集未实现） |
| `inspect_hints[]` | ❌ | 无读取方（给分析器的只读排查建议，分析器未实现） |
| `max_rounds` | ✅ | **本轮接上**：覆盖运行侧 `tools.runtime.stage_max_rounds` |

### `probe[].expect` 支持的断言

| 断言 | 状态 | 说明 |
|---|---|---|
| `exit_code` | ✅ | 整数；`0` 是合法断言值，不是「未给出」 |
| `stdout_matches` | ✅ | RE2 正则，匹配 stdout |
| `stdout_equals` | ✅ | 精确匹配（忽略末尾换行） |
| `not_triggered` | ✅ | 仅用于差分验证：期望「不触发」= 命令非零退出 |

`file_exists` 已从断言类型里删除——需要判断文件存在就写 `test -f /path` 看 `exit_code`。

---

## 11. `guide.oracle` 与 `guide.cleanup` / `guide.export`

### 11.1 `oracle` —— **整段目前不生效**

验收阶段（verify）还没实现，所以：

| 字段 | 状态 |
|---|---|
| `type` / `ref` / `runner.target` / `runner.cmd` / `expect` | 🔍 仅校验 |
| `fetch.strategy` / `fetch.detail` | ❌ |
| `runner.timeout_sec` | ❌ |
| `negative_check.*` | ❌ |
| `inconclusive_policy` | 🔍 仅校验取值合法性 |

这是刻意的「先留契约、后接实现」，不是遗漏。

### 11.2 `cleanup`

| 字段 | 状态 | 说明 |
|---|---|---|
| `on_success` | ✅ | `remove` 时任务成功后回收容器与快照 |
| `on_failure` | ✅ | **本轮接上**：任务失败时按此字段决定是否回收 |
| `snapshot_after_stage` | ✅ | **本轮接上**：显式写了就覆盖运行侧 `tools.runtime.snapshot_after_stage`（`*bool`，nil = 听配置） |
| `snapshot_keep` | ❌ | 无读取方（快照全留，任务结束统一删） |

### 11.3 `export`

| 字段 | 状态 |
|---|---|
| `targets` | ❌ 导出编译器未实现 |
| `recipe_cache` | ❌ 配方缓存未实现 |

---

## 12. 专门回答：`run_hint` 在项目运行任务里起了什么作用？

### 审计时它是个死字段d

审计发现：`guide.task.inputs.run_hint` 被 planner 认真填写（例如
`runs/e2e-01/plan.json` 里是 `"以 apachectl start 前台守护方式运行，监听 80 端口"`），
但**没有任何消费方读它**：

- 用户原话是通过命令行 `--task` 进入 `planner.Request.RawInput` 的，planner 读的是**运行时输入**，
  不是计划里的 `raw_input` 或 `run_hint`
- worker 的派发消息原本只取 `goal` / `action.hint` / `constraints` / `probe` / `precondition` / `version_pin`
- 报告原本只渲染 `decision_reason` / `assumptions` / 里程碑清单

也就是说，「怎么运行这个项目」这件事，实际是靠 planner 把运行方式**翻译进 `action.hint` 和探针**来传递的，
`run_hint` 只是一份没有下文的备注。

### 现在它接上了（本轮改动）

`run_hint` 被写进两处：

1. **worker 的派发消息**：多一行「项目运行方式（规划期确定的意图）：…」，让 worker 知道
   该用前台还是后台、监听哪个端口、要不要守护进程
2. **summary.md**：多一行「运行方式：…」，让人一眼看到这个环境打算怎么跑

它仍然**不是契约字段**（不驱动任何判定），属于「给智能体和人的意图提示」。
如果将来要做结构化的运行声明（`run: {cmd, ports, health}` 交给验收器用），
那是一次契约变更，应当和验收器一起设计，而不是现在拍板。

---

## 13. 审计结论

### 13.1 已经生效且**建议保留**的

`decision`、`open_questions`、`recon_summary`（大部分）、`materials[].name/staging_path/expose/verify`、
`network.name/publish`、`targets[]` 的多数字段、`links` 的 from/to/port/alias、
`stages[]` 的绝大多数字段（含 `probe`/`precondition`/`max_rounds`）、`cleanup` 的四个字段、
`budget.max_wall_clock_sec` / `max_cmds_per_stage`、`task.inputs.run_hint`。

### 13.2 已在本轮接上的

| 字段 | 接法 |
|---|---|
| `budget.max_wall_clock_sec` | execute 阶段用它设 context 超时 |
| `budget.max_cmds_per_stage` | worker 的 `shell` 工具按 stage 计数，超限拒绝执行 |
| `stages[].max_rounds` | 覆盖运行侧默认的重试轮次 |
| `targets[].depends_on` | 转成 compose `depends_on`（启动顺序） |
| `cleanup.on_failure` | 失败时按它决定是否回收 |
| `cleanup.snapshot_after_stage` | 改成 `*bool`，显式值覆盖运行侧配置 |
| `task.inputs.run_hint` | worker 派发消息 + 报告 |
| `task.summary` / `traceability` / `plan_id` / `revision` | 渲染进 summary.md |

### 13.3 建议**接上**（还没做，成本低、有价值）

| 字段 | 建议 |
|---|---|
| `budget.max_llm_calls` | 用 llmlog 的调用计数器实现，超限即停 |
| `base.arch` | 传给 compose 的 `platform`，跨架构镜像才可能 |
| `budget.max_rounds` | 等任务级修复循环实现后再接；在那之前它是纯占位 |

### 13.4 **故意不接**（这是设计选择，不是遗漏）

| 字段 | 为什么不接 |
|---|---|
| `evidence.dir` | 证据目录是**宿主路径**，由运行侧决定（`runs/<task>/evidence`）。让模型指定宿主路径是错的——它不知道本机文件系统 |
| `evidence.keep_full_log` | 目前**恒定保留全量日志**（这是刻意的：没有全量日志就无法归因）。要让它可关，得先把类型改成 `*bool` 并确认默认 true，否则会静默关掉所有日志 |
| `evidence.capture_artifacts` | 依赖 `stages[].artifacts`，而产物收集整体未实现 |
| `task.planning.allow_autofill` | 与命令行 `--allow-autofill` 重复；计划里这份永远滞后 |
| `task.planning.allow_network_egress` | 容器出口策略未实现；即使实现，也应由运行侧配置决定 |

### 13.5 建议**删除**（没有意义或已被别处取代）

| 字段 | 理由 |
|---|---|
| `task.raw_input` | 与运行时输入重复；计划里这份永远不会是最新的 |
| `task.inputs.repo_url` / `commit` / `language` / `component` / `affected_versions` | 没有消费方；物料来源已由 `materials[].origin` 表达 |
| `base.provider` | 后端固定 docker |
| `network.mode` / `internal_only` | 无读取方 |
| `network.publish[].port` / `protocol` | 与 `container_port` 重复 |
| `targets[].ports[].protocol` | 只用于校验且校验没用它 |
| `material.size_bytes` / `origin.ref` / `origin.tool` / `origin.fetched_at` | 纯冗余元数据 |
| `links[].protocol` | 无读取方 |
| `stages[].version_pin.verify` | 自校验统一走 `probe` |

### 13.6 保留但**明确标注「待实现」**

`oracle.*`（验收器）、`budget.max_rounds` / `max_replans` / `max_plan_retries`（修复与重规划循环）、
`stages[].artifacts` / `inspect_hints`（产物收集、分析器排查）、
`cleanup.snapshot_keep`（快照轮换）、`export.*`（导出编译器）、`base.arch`（跨架构）。

这些不删，因为它们是设计的一部分，只是排期在后面。文档里标注清楚，
避免有人以为「写了就会生效」。

---

## 14. 一个必须记住的设计原则

计划里出现的字段分两类，**混在一起就会出问题**：

| 类型 | 例子 | 谁负责 |
|---|---|---|
| **契约（会被消费）** | `probe`、`precondition`、`materials[].expose` | 内核 |
| **备注（给人看的）** | `assumptions`、`traceability`、`run_hint` | 报告渲染器 |

当前的问题是：这两类在结构体里长得一样，而备注类字段既没有统一渲染、也没有「未使用」的标记。
建议后续加一条规则：**新增计划字段时，必须同时说明它由谁消费**；
只给人看的字段，统一放到 `annotations` 之类的子对象里，和契约字段物理隔开。
