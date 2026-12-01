# 计划（plan.yaml / plan.json）字段说明 —— schema v2

本文档描述**当前**计划格式。v2 相对 v1 做了一次大修剪：
删掉所有「声明了但没人读」的字段，把「给人看的备注」和「系统要读的契约」分到不同层级，
并把漏洞复现与项目运行两类任务拆成互斥子块。

- 契约版本：`guide/v2`（`guide.version` 字段）
- **v1 的计划无法读入**：字段被重命名与合并，校验器会直接拒绝。

状态标记：
✅ 生效（有代码读取并影响行为）｜📋 仅记录/报告 ｜🔍 仅校验

---

## 1. 顶层：计划元信息（Plan）

这一层是「计划的信封 + 给人看的备注」，**系统不据此改行为**（除了 `decision`）。

| 字段 | 类型 | 必填 | 状态 | 说明 |
|---|---|---|---|---|
| `plan_id` | string | 否 | 📋 | 计划标识，落盘与报告用 |
| `task_id` | string | 是 | 📋 | 归属任务。**compose 项目名取自运行的 taskId，不是它**（用 `--plan` 复跑时才看得出区别） |
| `revision` | int | 否（默认 1） | 📋 | 计划版本号，报告里显示「第 N 版」 |
| `decision` | string | 是 | ✅ | `proceed` / `need_info` / `need_confirmation`。`need_info` 会让 prepare 与 execute 直接跳过 |
| `decision_reason` | string | 否 | 📋 | 写进 summary.md |
| `confidence` | number | 否 | 📋 | 写进 summary.md |
| `assumptions[]` | array | 否 | 📋 | 每条 `{what, why, if_wrong}`，写进报告的「假设」一节 |
| `open_questions[]` | array | 否 | ✅ | `decision == need_info` 时打印到 stderr，任务停住等人 |
| `design_notes[]` | array | 否 | 📋 | 每条 `{stage, why}`，写进报告的「设计理由」一节 |
| `recon` | object | 否 | 📋 | 侦察统计，由**系统按实测覆盖**，不采信模型自报 |

`recon` 子字段：`tool_calls` / `materials_fetched` / `search_backend` / `search_queries` /
`urls_fetched` / `blocked_addresses`。全部由 planner 运行时统计后写回。

---

## 2. `guide`（系统消费的契约）

```yaml
guide:
  version: guide/v2
  task: {...}
  containers: [...]
  mounts: [...]
  network: {...}
  stages: [...]
  acceptance: {...}
  budget: {...}
```

### 2.1 `guide.task` —— 两类任务互斥

| 字段 | 状态 | 说明 |
|---|---|---|
| `id` | ✅ | 任务标识（空则回填 `plan.task_id`） |
| `kind` | ✅🔍 | `cve_repro` / `project_run`。决定填哪个互斥块，填错硬拒 |
| `summary` | 📋 | 一句话摘要 |
| `frozen_paths[]` | ✅🔍 | 题目规定不能改的绝对路径（比赛常见 `/app`）。导出时拒绝写入这些路径的 Dockerfile 指令 |
| `submission` | 📋 | 交付形态；`incremental_dockerfile` 表示比赛要求的增量 Dockerfile |
| `cve` | ✅ | **仅 `kind: cve_repro`**，与 `project` 互斥 |
| `project` | ✅ | **仅 `kind: project_run`**，与 `cve` 互斥 |

**`cve` 子块**（缺任何必填项都不可复现）：

| 字段 | 必填 | 说明 |
|---|---|---|
| `id` | 是 | CVE 编号 |
| `component` | 是 | 受影响组件 |
| `vulnerable_version` | 是 | **必须钉死的脆弱版本** |
| `patch_version` | 否 | 修复版本，用于「修复版必须不触发」的差分验证 |
| `trigger_precondition` | 是 | 复现该漏洞必须满足的环境前提（它决定 stage 要配什么） |
| `poc_source` | 否（建议） | `inline` 或物料名 |

**`project` 子块**：

| 字段 | 必填 | 说明 |
|---|---|---|
| `name` | 是 | 项目名 |
| `language` | 否（建议） | 语言，便于选基础镜像 |
| `build_system` | 否 | 构建系统（composer / go mod / npm / maven …） |
| `run_hint` | 是 | **怎么启动它**。写进每一轮 worker 派发消息，worker 靠它决定前台/后台与端口 |
| `health_target` | 否 | 判定「跑起来了」的目标，例如 `GET / 期望 200` |

### 2.2 `guide.containers[]`

| 字段 | 状态 | 说明 |
|---|---|---|
| `name` | ✅ | **逻辑容器名**；实际容器名 = `<project>-<name>` |
| `image` | ✅ | 基础镜像，必须固定 tag（`latest` 会告警） |
| `role` | ✅ | 写进 worker 系统提示词（victim / attacker / service …） |
| `workdir` | ✅ | compose 工作目录 + worker 默认工作目录，默认 `/root` |
| `ports` | ✅🔍 | 容器内**要监听**的端口；也用于校验 `network.links` 的端口一致性 |
| `env` | ✅ | compose `environment` |
| `resources` | ✅ | `{cpus, memory}`；默认 `1` / `1Gi` |
| `ready_check` | ✅ | 容器就绪检查，**只能写纯净镜像上必然成立的条件** |
| `start_after` | ✅ | 仅导出 compose 时的启动顺序（`depends_on`）；执行阶段不影响派发 |

### 2.3 `guide.mounts[]` —— 物料 = 复制进某容器的某份东西

v1 的 `materials` + `expose` 合并成一条。同一份物料挂给多个容器就写多条。

| 字段 | 状态 | 说明 |
|---|---|---|
| `name` | ✅ | 物料名；`stage.pin.from: material:<名>` 会引用它 |
| `container` | ✅ | 挂给哪个容器（必须存在） |
| `local_path` | ✅ | 宿主机绝对路径。用户源码用 `--source` 的原值；规划期取得的用工具返回的路径 |
| `to` | ✅ | 容器内目标路径，必须绝对路径；容器启动后物料内容会被复制到这里 |
| `readonly` | ❌ | 保留字段，**不影响容器内权限**。物料是副本，默认可写 |
| `sha256` | 📋 | 外部取得的物料应给实测值（缺失只告警） |
| `origin` | ✅ | `user`（用户提供）或 `fetched`（规划期取得）。空则按有无 sha256 推断 |
| `external` | ✅ | 运行时由外部提供（例如判分器只读挂载的官方 PoC）。**不 COPY 进镜像**，导出验证时只读挂载 |
| `check` | ✅ | 挂载后在容器内执行的校验（用容器内路径），失败则准备阶段失败 |

> 关于「用户提供源码」：`origin: "user"` + `local_path` 指向用户目录。
> 物料是容器内的副本：可以直接就地 `composer install` / `npm install`。宿主机上的 `local_path` 不受影响。

### 2.4 `guide.network`

| 字段 | 状态 | 说明 |
|---|---|---|
| `name` | ✅ | 网络逻辑名，实际网络 = `<project>_<name>` |
| `publish[]` | ✅ | `{container, host_port, container_port}`；`host_port: 0` 表示自动分配 |
| `links[]` | ✅🔍 | `{from, to, port, alias}`。用于校验端口一致性 + 给 worker 的访问提示；**不是网络配置**（同网络本来就能互访） |

### 2.5 `guide.stages[]`

| 字段 | 状态 | 说明 |
|---|---|---|
| `id` | ✅ | 图节点 ID；证据目录、快照标签都用它 |
| `container` | ✅ | 执行容器，或 `@control`（控制面在宿主机执行） |
| `after` | ✅ | 前置 stage id 列表（DAG 的边）；成环会硬拒 |
| `goal` | ✅ | 要达成的可观测状态，写进 worker 派发消息 |
| `pin` | ✅🔍 | `{package, version, from}`；`from: material:<名>` 会校验物料存在 |
| `pre_check` | ✅ | **必须存在**（可为空数组）。全过则整段 `skipped`；缺失会硬拒（否则重试不安全） |
| `hint` | ✅ | 给执行者的操作指南；**可以写具体命令、路径、预期现象**，不是只能写空泛方向 |
| `must_not` | ✅ | 禁止事项，写进 worker 派发消息 |
| `phase` | ✅ | `build` / `runtime` / `verify`。**决定导出时命令落到 Dockerfile 的哪一段** |
| `check` | ✅ | 探针，至少一条，全部通过才算达成 |
| `retries` | ✅ | 该 stage 失败后的重试轮次；未写则用配置 `stage_max_rounds` |

### 2.6 `guide.acceptance` —— 任务级验收（扁平）

| 字段 | 状态 | 说明 |
|---|---|---|
| `kind` | 🔍 | `poc`（CVE） / `script` / `health`（项目） |
| `run_in` | ✅ | 在哪个容器里跑 |
| `cmd` | ✅ | 验收命令 |
| `expect` | ✅ | 断言，**必须具体**；只写 `exit_code: 0` 会告警 |
| `negative_on_image` | ✅ | 可选：同一命令在该镜像（修复版）上必须不触发 |

> 验收器尚未实现，所以这些字段目前只被校验。它落地后由它消费。

### 2.7 `guide.budget`

| 字段 | 状态 | 说明 |
|---|---|---|
| `max_wall_clock_sec` | ✅ | 整任务墙钟上限，execute 用它设 context 超时 |
| `max_cmds_per_stage` | ✅ | 单 stage 允许的命令条数；worker 的 shell 按此计数，超限拒绝 |

---

## 3. `expect` 支持的断言

| 断言 | 说明 |
|---|---|
| `exit_code` | 整数。`0` 是合法断言值，不是「未给出」 |
| `stdout_matches` | RE2 正则，匹配 stdout |
| `stdout_equals` | 精确匹配（忽略末尾换行） |
| `not_triggered` | 仅差分验证：期望「不触发」= 命令非零退出 |

**没有 `file_exists`**。要判断文件存在就写 `test -f /path`，看 `exit_code`。

---

## 4. 运行侧决定、计划不该管的

以下内容从 v1 的计划里**移出**，改由配置或命令行决定：

| 内容 | 现在的来源 |
|---|---|
| 证据/日志目录 | `paths.output_dir`（配置）+ 固定子目录结构 |
| 是否保留容器与快照 | `tools.runtime.cleanup: keep\|remove`，或 `--cleanup` |
| 是否每 stage 快照 | `tools.runtime.snapshot_after_stage` |
| 是否重试前回滚 | `tools.runtime.rollback_on_retry` |
| 镜像加速器 | `tools.runtime.image_mirror` |
| 是否允许自主假设 | 命令行 `--allow-autofill` |
| 命令超时 / 探针超时 / 并行度 | `tools.runtime.*` |

理由：这些是**运维与运行环境**的决定。planner 不知道宿主机文件系统长什么样、
也不知道这次是调试还是生产，让它写只会产生无效值。

---

## 5. 产物目录结构（由运行侧固定）

```
<paths.output_dir>/<task-id>/
  plan.json  plan.yaml  summary.md  run.log  input.json
  recipe.jsonl              构建配方：只含成功且当前有效的命令
  docker-compose.yaml       执行用的 compose
  planner/                  规划器会话（transcript.json / tool_calls.jsonl / raw.txt）
  workers/<容器>/            每个 worker 的会话、命令输出（cmds/）、每 stage 自评
  evidence/<stage>/          探针证据（pre_check / attempt-NN / probe-NN）
  materials/                 物料暂存区
  llm/                       模型调用日志
```

**planner 与 worker 的日志严格分目录**，不要混在一起看。

---

## 6. 与 v1 的差异速查

| v1 | v2 |
|---|---|
| `guide.targets[]` | `guide.containers[]` |
| `guide.materials[].expose[]` | 合并成 `guide.mounts[]`（一条 = 物料+容器+路径） |
| `guide.links[]` | `guide.network.links[]` |
| `stages[].depends` | `stages[].after` |
| `stages[].probe` | `stages[].check` |
| `stages[].precondition` | `stages[].pre_check` |
| `stages[].expected_phase` | `stages[].phase` |
| `stages[].action.hint/constraints` | 提平为 `stages[].hint` / `stages[].must_not` |
| `stages[].version_pin` | `stages[].pin` |
| `stages[].max_rounds` | `stages[].retries` |
| `guide.oracle`（嵌套四层） | `guide.acceptance`（扁平 6 字段） |
| `task.inputs.*`（7 字段） | `task.cve` 与 `task.project` 两个互斥块 |
| `guide.base` / `evidence` / `cleanup` / `export` / `network.mode` | **删除**（改由运行侧配置） |
| `plan.traceability` | `plan.design_notes` |
| `plan.recon_summary` | `plan.recon` |
| `stages[].artifacts` / `inspect_hints` | **删除**（未实现且无消费方） |

---

## 7. 记录「worker 用到了哪些物料」的方式（供导出用）

构建配方 `recipe.jsonl` 每条记录带 `uses_mounts`，它是**命令文本里出现过的物料容器内路径**。
例如命令是 `tar xf /src/think-8.1.3.tar.gz -C /build`，`uses_mounts` 就是 `["/src"]`。

导出 Dockerfile 时据此决定「哪些物料要 COPY、COPY 到哪」：物料声明的 `to` 就是 COPY 的目标目录。
**命令里没出现过任何物料路径的物料不会被 COPY**——这正是「怎么确定物料真的被 worker 用了」
的机械答案：看命令文本，不靠猜。

已知局限：路径拼接（`cd /src && tar xf think.tar.gz`）、通过脚本间接引用、解包后的二次引用
都不会被这条规则捕获。真正做导出编译器时还需要补两条规则：
「从 `cd` 推导当前目录」和「跟踪解包产物的路径」。
