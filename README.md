# EnvGear

面向「环境构建 / 漏洞复现」的多智能体系统：给一句自然语言任务，它规划、起容器、派执行智能体把环境搭出来、
验收、最后交付「能复现的 Dockerfile（单容器）或 Dockerfile + compose（多容器）+ 一份怎么用的说明书」。

系统有三层智能体：

| 智能体 | 职责 |
|---|---|
| `scheduler` | **长会话调度器**。上下文贯穿整个任务生命周期，决定何时规划/准备/执行/验收/导出，并决定最终是否交付 |
| `planner` | 探索镜像、instruction、PoC 与源码，产出**执行指南**（不是长篇报告） |
| `worker` | 在容器内按 DAG 逐个检查点执行；同一个容器一个长会话 |

支持两类任务：

| 任务类型 | 目标 | 验收重点 |
|---|---|---|
| `cve_repro` | 在真实组件上复现某个 CVE | 用官方 PoC 触发并拿到**具体证据**（不是「返回 200」） |
| `project_run` | 把一个项目跑起来 | 打到**用户可见入口**（首页/接口），并尽量跑一遍仓库自带测试 |

## 快速开始

```powershell
cd EnvGear

# 1. 配好密钥（不要写进配置文件）
$env:DEEPSEEK_API_KEY = "sk-..."

# 2. 需要代理时
$env:HTTPS_PROXY = "http://127.0.0.1:7897"

# 3. 环境自检（不调用模型，不花钱）
go run ./cmd/envgear doctor

# 4. 一条命令跑完：调度 → 规划 → 起环境 → 执行 → 验收 → 导出 → 导出验证 → 打包
go run ./cmd/envgear run --task "复现 CVE-2021-41773，Apache httpd 2.4.49，最后要能读到 /etc/passwd"

# 5. 任务描述也可以从文件读
go run ./cmd/envgear run --task-file task.txt --id task-0103

# 6. 中途 Ctrl+C / kill 之后，从断点继续（已通过的检查点会自动跳过）
go run ./cmd/envgear resume --run runs/task-0103

# 7. 只想重跑导出相关阶段（调试翻译）
go run ./cmd/envgear reexport --run runs/task-0103 --phases export,verify-export

# 8. 需要 LLM 调度器观察/调试时（默认是确定性 DAG）
go run ./cmd/envgear run --task-file task.txt --scheduler llm
```

源码 / PoC 的位置**不需要额外参数**：直接写在任务描述里（「源码在 `D:\proj\foo`」「PoC 我放在 `E:\poc.jar`」），
规划器会自己解析路径、确认存在，再写进计划。

## 比赛交付（answer.zip）

本工作区的 `configs/llm.yaml` 默认已启用：

```yaml
competition:
  enabled: true
  task_id: ""            # 留空则从任务描述里的 task-XXXX 提取
  answer_dir: "answer"
  zip: true
```

只有「CVE 复现 + 单容器」任务会打包；项目运行或多容器任务会跳过并写一条日志，
不会因此让任务失败。最终验证通过后会生成：

```
runs/<id>/
├── export/
│   ├── Dockerfile        # 单容器：没有 compose
│   └── assets/...        # 修复用的额外文件
├── answer/
│   └── task-XXXX/
│       ├── environment/Dockerfile
│       ├── environment/assets/...
│       ├── trace/...     # 调度器/规划器/执行者会话、模型调用、证据
│       └── notes.md
└── answer.zip            # 根目录直接平铺 task-XXXX/
```

单容器任务**不会生成 docker-compose**；多容器任务才会导出 compose。

## 构建与交叉编译

### 版本要求

`go.mod` 声明 `go 1.21`，依赖只有 `gopkg.in/yaml.v3`，没有 cgo、没有 build tag。

| 工具链 | 结果 |
|---|---|
| **< 1.21** | **直接拒绝**：`go.mod` 的 `go` 指令是硬门槛，1.20 及更早会报 `go.mod file requires go >= 1.21`，连编译都不会开始 |
| **1.21** | 基线版本（本仓库实测 `go1.21.5`） |
| **≥ 1.22** | 可以编译，但**语言语义由 `go` 指令决定，不是工具链**。Go 1.22 改了 `for` 循环变量作用域，只要 `go.mod` 还写 `go 1.21`，用 1.23 编译仍按旧语义。想启用新语义必须显式升 `go` 指令——那会连带改变依赖的兼容性与 `go.sum` |
| 代码实际用到的新特性 | 泛型（`sortedKeys[V any]`）、`strings.Cut`（均为 1.18+），所以语言特性下限是 1.18，但被 `go` 指令抬到了 1.21 |

另外两条与版本相关的坑：

- **`GOTOOLCHAIN`（1.21 起）**：若 `go.mod` 里出现 `toolchain` 指令，`go` 会尝试**自动下载**对应工具链。
  离线/受限网络下这会失败——固定本机工具链请设 `GOTOOLCHAIN=local`。本仓库没有 `toolchain` 指令。
- **别用不同版本混跑 `go mod tidy`**：不同 Go 版本 tidy 出的 `go.sum` 可能不同（是否写 `toolchain` 行等）。
  固定一个工具链重跑并提交，避免互相覆盖。

### 离线构建

只有一个依赖。离线环境先把模块抓下来：

```bash
go mod download          # 或 go mod vendor 后用 -mod=vendor
```

### Windows

```powershell
# 最简
go build -o envgear.exe ./cmd/envgear

# 发布用：去掉绝对路径、剥离符号表（实测 8.2 MB）
go build -trimpath -ldflags "-s -w" -o envgear.exe ./cmd/envgear

# 校验
.\envgear.exe doctor
```

### Linux

```bash
# 最简（无 cgo，静态链接）
CGO_ENABLED=0 go build -o envgear ./cmd/envgear

# 发布用
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o envgear ./cmd/envgear

# 校验
./envgear doctor
```

### 交叉编译

没有 cgo，交叉编译不需要额外工具链（实测 Windows 上编出 linux/amd64 二进制，8 MB）：

```powershell
# 在 Windows 上编 Linux 产物
$env:CGO_ENABLED = "0"
$env:GOOS        = "linux"
$env:GOARCH      = "amd64"
go build -trimpath -ldflags "-s -w" -o envgear ./cmd/envgear
```

```bash
# 在 Linux 上编 Windows 产物
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o envgear.exe ./cmd/envgear
```

> **交叉编译只解决「能编译」，不解决「能跑」**。这个程序是**宿主机侧的驱动器**：
> 它调用本机 `docker`，`@control` 阶段的命令在本机执行，兜底 `shell` 在 Windows 上用 PowerShell、
> 在 Linux 上用 `sh`（`runtime.GOOS` 决定）。所以 linux 二进制只能在 linux 上跑，反之亦然。
> 另外 `syscall.SIGTERM` 在 Windows 上能编译但不会被投递，Windows 下只有 Ctrl+C（`os.Interrupt`）生效。

### 产物里包含什么

| 内容 | 是否内嵌进二进制 | 说明 |
|---|---|---|
| 系统提示词（`prompts/*.md`、`shared/*.md`） | ✅ 是 | 部署时**不需要**带 `prompts/`；放了会覆盖内嵌版本 |
| `USAGE.md` 的两份模板 | ✅ 是 | 编译期 `go:embed` |
| `configs/llm.yaml` | ❌ 否 | **运行时必须存在**，或用 `--config` 指向别处 |
| `docker` CLI + daemon | — | 运行期必需（`doctor` 会检查） |

### 测试

默认不需要 docker：

```bash
go test ./internal/...
```

另有一个**真的起容器、打快照、回滚**的用例，默认跳过（它验证的是 `compose + docker commit +
force-recreate` 这套组合，只读代码无法确认）。需要时显式打开：

```powershell
$env:ENVGEAR_DOCKER_TEST = "1"
go test ./internal/container/ -run Live -v
```

它用 `python:3.11-slim` 起容器，结束会自行清理；镜像走加速器时设 `ENVGEAR_IMAGE_MIRROR`。

## 产出物

```
runs/<任务标识>/
├── plan.json / plan.yaml     计划（机器读 / 人读）
├── summary.md                摘要报告：环境、检查点状态、验收、交付
├── USAGE.md                  怎么用这个环境（见「使用说明」）
├── state.json                进度快照：每个检查点的状态与快照 tag，resume 靠它
├── recipe.jsonl              构建配方：成功且当前有效的全部命令（含 probe）
├── docker-compose.yaml       运行期拓扑（官方模式下是 deploy/ 里的 override）
├── input.json                任务输入
├── scheduler/                调度会话：system.md、transcript、context、tool_calls、decision
├── planner/                  规划期会话：transcript.json、tool_calls.jsonl、raw.txt
├── workers/<容器>/           执行期会话：transcript.json、tool_calls.jsonl、stage-*.md、cmds/（默认只留失败命令）
├── evidence/                 探针证据：每个检查点、每份物料、验收的 stdout/stderr/result
├── workspace/{src,poc}/      工作目录：源码与 PoC（物料来源）
├── llm/calls-*.jsonl         每次模型调用的请求与响应（调度器/规划器/执行者/导出）
├── export/                   导出产物：单容器 Dockerfile + assets；多容器另加 compose
├── answer/task-XXXX/         比赛交付包（environment/ + trace/ + notes.md）
└── answer.zip                比赛要求的压缩包（根目录平铺 task-XXXX/）
```

## 规划器参数与预算

规划器的「能力上限」分三层，都会在系统提示词里以具体数字出现
（`{{.MaxSteps}}`、`{{.MaxWallClockSec}}`、`{{.MaxStages}}`、`{{.MaxCmdsPerStage}}` 等），
模型不需要猜自己能做多少事。

| 配置 | 默认/硬上限 | 作用 |
|---|---|---|
| `planner.max_steps` | 30（硬上限 30；未填用 `roles.planner.max_steps`） | 规划器一次会话的工具调用步数 |
| `planner.max_wall_clock_sec` | 360（硬上限 360；未填用 `agent.max_wall_clock_sec`） | 规划器墙钟；到点后强制输出计划 JSON |
| `planner.max_stages` | 8（硬上限 8） | 计划里的检查点数量 |
| `planner.max_validation_experiments` | 2（上限 5） | 规划期允许的验证性实验次数（跑 PoC / 试构建） |
| `planner.max_cmds_per_stage` | 80（上限 200） | 计划里每个检查点的命令预算；执行侧还有 60 条下限 |
| `agent.max_retries` | 3 | 单次模型调用的可重试错误次数 |
| `agent.tool_timeout_sec` | 180 | 规划期单条工具调用的默认超时 |
| `agent.tool_output_max_chars` | 24000 | 回给模型的工具输出上限（完整输出仍落盘） |
| `agent.max_context_chars` / `keep_recent_messages` | 0（自动）/ 6 | 上下文压缩阈值与保留消息数 |
| `agent.parallel_tool_calls` / `temperature` | true / 0.2 | 并行工具调用与采样温度 |
| `tools.shell.timeout_sec` | 120 | 规划器宿主机 shell 的单条超时 |
| `tools.web_search.max_results` 等 | 见配置 | 检索/抓取/下载预算 |

`planner.*` 只影响「计划产物」，不改模型本身的能力；步数与墙钟仍由 `roles`/`agent` 控制。
提示词里的预算段还包含 `MaxStageRounds`、`MaxReplans`、`MaxParallelWorkers`，
让规划器在切检查点时就把重试与并行成本算进去。

## 调度架构

**默认是确定性的 DAG 流水线**，不是 LLM 调度器：

```
planner → prepare → execute → verify → export → verify-export
   ↓         ↓         ↓         ↓        ↓           ↓
  计划     起容器+放料  DAG 派发  任务级验收  翻译/交付   导出物能起来
                                 （四态+测试）  Dockerfile  且验收仍通过
```

- 每个阶段只实现 `PipelinePhase`，由 `Scheduler` 按顺序调用，互不直接调用；
- `execute` 内部用 `StageGraph` 管理 DAG：直接前驱全部满足才派发，同容器串行、跨容器并行；
- 多容器的启动依赖由 `start_after` / DAG 推导，导出时写进 compose；
- 检查点失败时先重试（最多 2 轮），仍失败才做一次局部重规划，避免长尾。

**`supervised` 是推荐的「代码 + LLM 混合」模式**（`--scheduler supervised` 或
`scheduler.mode: supervised`）：

- 正常路径仍然由代码按顺序推进，不额外调用 LLM；
- 某个阶段失败时，启动一个**短会话修复者**，它只拿到失败阶段、错误、当前状态摘要；
- 修复者可以直接调用 `run_prepare` / `run_execute` / `run_verify` / `run_export` /
  `run_verify_export` / `run_planner`（可选 `shell` 做宿主机只读诊断/清理），
  修好失败阶段后调用 `finish_supervision(repaired)`，流水线从下一阶段继续；
- 只有失败阶段在本次会话里真正成功跑过，才允许声明 repaired；
- 预算：`supervisor_max_steps`（默认 8）、`supervisor_wall_clock_sec`（默认 1800，
  因为可能要重跑 execute）、`supervisor_max_sessions`（默认 2）。

**LLM 调度器是可选项**（`scheduler.mode: llm` 或 `--scheduler llm`），保留给需要
“人在环上”观察/调试的场景：它用一个长会话智能体调用同样六个阶段工具，并决定
何时重试/重规划/结束。默认不启用，原因是实测中它会重复调用 `run_export`/`run_prepare`、
被只读工具权限拒绝，并且显著拉长任务时长。

启用 LLM 调度器时，它的每次请求、工具调用、完整上下文都会落盘：

```
runs/<id>/scheduler/
├── system.md          调度器系统提示词
├── transcript.json    完整会话
├── context.jsonl      每次请求前的完整上下文（一行一次）
├── tool_calls.jsonl   每次阶段调用的参数/结果/耗时
├── decision.json      最终结论（success/failed + 依据）
└── usage.json         token 统计
```

### 阶段的职责

| 阶段 | 做什么 |
|---|---|
| planner | 探索镜像/instruction/PoC/源码，产出检查点与验收标准 |
| prepare | 起空壳容器、复制物料、等就绪 |
| execute | 一个容器一个 worker 长会话，按 DAG 派发检查点；成功后拍快照 |
| verify | 纯代码四态判定任务是否达成；失败时可选 LLM 归因（不改变判定） |
| export | 把**全部**成功命令 + 检查点结论 + 验收证据交给模型翻译成 Dockerfile |
| verify-export | 单容器：`docker build` + `docker run` + 在容器里跑验收；多容器：compose build/up + 验收 |

### 两条部署路径

| 模式 | 何时走 | 流程 | 产物 |
|---|---|---|---|
| `official` | 项目自带 docker 资产（compose / Dockerfile），或官方文档给了模板 | planner 只声明资产位置；**跳过 execute**，由验证器直接验收 | 官方文件 + `compose.envgear.yml`（钉死容器名，便于探针寻址） |
| `synthesized` | 没有官方资产 | 完整走 worker 把环境搭出来 | 单容器：Dockerfile + assets；多容器：Dockerfile + compose |

判定写在计划的 `guide.deploy.mode`；`official` 时 `stages` 为空，不派发 worker。

### 空壳容器的启动方式（真实故障修复）

合成模式的容器以「空壳」启动，worker 用 `docker exec` 在里面干活。这里必须显式覆盖
**ENTRYPOINT**，不能只覆盖 CMD：

```yaml
entrypoint: ["/bin/sh", "-c"]
command: ["sleep infinity"]
```

只写 `command: ["sleep","infinity"]` 时，镜像自带的 `ENTRYPOINT ["sh"]` 会把它变成
`sh sleep infinity`，容器立刻退出，prepare 复制物料时报 `container is not running`。
`prepare` 现在会在 `compose up` 后主动检查容器是否真的在跑，并带出 `docker logs` 末尾。

### 快照：滚动保留 + 成功后清理

- 每个检查点成功后 `docker commit` 一个快照；
- `snapshot_keep` 默认 1：产生第二个快照时清理第一个；
- `cleanup_snapshots_on_success` 默认 true：任务成功交付后删除全部回滚快照；
- 两个开关都在 `tools.runtime` 下。

### prepare：拓扑准备

**合成模式**：

1. 资源预算：`docker info` 读宿主可用量，按 `resource_budget_ratio`（默认 0.4）封顶后按比例压缩容器配额
2. 镜像准备：本地 → 官方源 → 加速器
3. 生成 compose（网络、容器、端口发布）并 `compose up -d`；容器以 `sleep infinity` 常驻，
   生命周期与命令解耦，worker 全部用 `docker exec` 在里面干活
4. **把物料复制进容器**（`docker cp`，不用卷），跑 `ready_check` 与 `mounts[].check`
5. 记下**实际端口映射**（容器端口 → 宿主端口），供 `USAGE.md` 回填

**官方模式**：

1. 定位官方 compose，缺 `.env` 时从 `.env.example` 生成
2. 按 `.env` 展开 compose 里的镜像变量，逐个把镜像备齐（本地 → 官方源 → 加速器）
3. 生成 `compose.envgear.yml` 把 `container_name` 钉成我们的命名（否则探针无法寻址）
4. `docker compose -f 官方 -f override up -d --build`，按 `deploy.services[].ready_cmd` 等就绪
   （镜像自带 `HEALTHCHECK` 时优先用它的健康状态）
5. 同样记下实际端口映射

### execute：DAG 派发

- 计划里的 `stages` 物化成 **DAG**：补反向边、算稳定拓扑序、维护节点状态
- **一个容器一个 worker 长会话，同容器串行；跨容器并行**（受 `max_parallel_workers` 约束）
- 节点就绪 = 直接前驱全部 `passed`/`skipped`；前置检查全过 → 整段 `skipped`
- worker 干完 → **系统跑探针**（`sh -lc`，绝对路径）→ 全过才算 `passed`，并 `docker commit` 一个快照
- 探针失败 → 回滚到最近成功快照 → **换冷重启的 worker**（只带机械事实摘要，区分「确定的/不确定的」）→ 重试
- 同一失败签名连续 3 次 → 停止盲试，直接进入局部重规划
- 重试耗尽 → **局部重规划**（失败 stage + 全部下游子图），受 `max_replans` 约束；
  重规划 agent 是冷启动的，所以我们把「上一版为什么这么切」「已建立的状态」「范围内 stage 的现有定义」一起喂给它

### worker：容器内执行

- 工具只有三个：`shell`（容器内执行）、`read_log`、`grep_log`
- `shell` 的 `kind` 参数**必填**：`build`（改变环境）或 `probe`（只观测）。这是导出时决定
  「哪些命令进镜像」的唯一依据——medusa 那轮的配方里 131 条 build 阶段命令只有 11 条真在搭环境
- 命令完整输出落盘到 `workers/<容器>/cmds/cmd-NNN/`，回给模型的只有「退出码 + 头尾摘要 + 全文路径」
- 长日志不占上下文：模型用 `grep_log` 定位、`read_log` 看指定行区间
- 没有联网/物料工具——需要的东西规划期已复制进容器，不该重下源码

### verify：任务级验收

stage 探针全过只说明「环境可能可用」；这里通过才说明「任务达成」。判定**纯代码**，保证可复现。

| 状态 | 判据 | 含义 |
|---|---|---|
| `pass` | 断言满足 | 任务达成 |
| `fail` | 命令跑通了但断言不满足 | 环境不达标 |
| `invalid` | 退出码 126/127 或验收命令为空 | 验收标准本身有问题 |
| `inconclusive` | 超时 / 容器不在 / 执行器故障 | 无法判定（会重跑一次） |
| `skipped` | 环境都没建成 | 没资格跑验收 |

两级验收：

1. **L1 冒烟**：打到用户可见入口（首页 / `admin` / `app` / 接口），web 项目优先断言 HTML 特征
2. **L2 仓库自带测试**（可选）：计划给了 `deploy.test_cmd` 时在容器内执行，退出码必须为 0。
   实测 weave 就是靠 `go test ./pkg/...` 通过的这一关

非通过时模型只被允许补一段**归因说明**，不改变四态。

### export：翻译成 Dockerfile

**合成模式**：翻译交给模型做，调度器只负责「事实」与「校验」。

| 谁 | 做什么 |
|---|---|
| 调度器 | 把 worker 执行过的**全部成功命令**（含 probe）+ dockerfile 标注 + 检查点结论 + 任务级验收证据 + 冻结路径 + 物料映射交给模型 |
| worker | 用 `dockerfile=include/exclude/unsure` 标注每条命令是否应进入最终镜像（只是提示） |
| 模型 | 决定哪些命令建立了最终状态（尤其是 rm/ln/chmod/sed -i 这类清理/修复动作）、合并 RUN、抽 WORKDIR、挑 CMD |
| 调度器 | 校验结构：第一条 FROM 是基础镜像、不许 COPY 依赖目录、COPY 源必须是声明物料、外部物料不许 COPY、不许写冻结路径、有运行命令就必须有 CMD |

**不再按 kind 预筛命令**。旧版只把 `kind=build` 交给模型，结果一次真实修复
（`rm -rf /tmp/task-0101-poc`，worker 标了 build 但夹在 echo/ls 自检里）被模型当成
「自检」删掉，导出的镜像完全没有修复。现在 probe 也一并给出，由模型结合
「缺少它还会不会通过验收」判断。

**worker 的 `dockerfile` 标注是提示，不是过滤器**：标了 `exclude` 但内容看起来会改状态
（不是纯观测）的命令，会单独列在「必须复核」段里，防止一次误标丢掉真正的修复。
`unsure`（默认）和旧配方都按「交给模型判断」处理。

单容器产物**不生成 compose**：`export/Dockerfile` + `export/assets/`。
多容器才生成 `compose.yaml`。

构建失败时，把**失败日志 + 上一版 Dockerfile** 交还给模型重写（最多 3 轮）；
导出镜像能启动但验收不通过时，也会把验收实测输出交还模型修正（同样有界）。

**官方模式**：不做任何翻译，把官方 compose / Dockerfile / env 示例连同我们的 override 一起交付，
`verify-export` 直接跳过（产物本身就是官方文件，已经在真实环境里跑过）。

### verify-export

用导出的产物**重新构建并启动**，然后**在导出环境里再跑一遍任务级验收**——
这才是「翻译正确」的证明，而不是「镜像构建成功」。

- **单容器**：`docker build`（比赛模式下带 `--network=none`）→ `docker run` →
  `docker exec` 跑验收；外部物料（官方 PoC）以只读方式挂载，验证 Dockerfile 不依赖它们。
- **多容器**：`docker compose up --build` → 在导出容器里跑验收。
- 构建失败、启动失败、验收失败都会把现象交还翻译模型重写 Dockerfile，有界重试。

### 使用说明（USAGE.md）

环境验证通过后，系统按任务类型选一份模板渲染 `USAGE.md`：

- CVE：被测组件与版本、靶场在哪、**触发命令**（HTTP / CLI）、**修复版对照**（必须不触发）、期望证据
- 项目：入口列表（宿主地址）、怎么进容器、已验证的验收、停止与清理命令

**分工**：路径与 PoC 语义由 planner 写进 `guide.usage`（它自己在规划期实测过）；
宿主端口由系统回填（端口在 `compose up` 时才分配，规划期不可能知道）。
planner 一律用**容器内视角**写（`/poc/x.php`、端口 8000），系统负责换成 `127.0.0.1:<宿主端口>`。

### 断点续跑

每个阶段进入/完成、每个检查点通过/失败都会写一次 `state.json`，所以 Ctrl+C、`kill -9`、机器休眠之后现场都在：

```bash
envgear resume --run runs/<id>
```

恢复时**只恢复真正通过/跳过的检查点**（失败的回退成待办，续跑会重试它们），
然后从 `prepare` 重跑剩余阶段——已通过的自动跳过，重跑幂等。
没有 `state.json` 时会明确警告「无法判断进度，会重跑全部检查点」，不假装有进度。

## 关键设计

### 物料：复制进容器，不进卷

物料（`guide.mounts[]`）在容器启动后由 `docker cp` 复制进去，**不用 compose 卷**。

理由：卷是宿主机目录，不在容器层里——回滚到快照时卷里的改动不会跟着回滚、快照拍不到、
导出时又得单独把宿主目录塞进构建上下文。三者口径不一致，就会出现「看起来回滚了、实际没有」的环境。

复制进去的是**可写副本**：worker 可以直接在里面 `npm install` / `make` / 改配置。
宿主上的 `local_path` 永远不受影响；副本被改坏也不怕——重试会回滚到快照，容器重建会重新复制一份。

### 资源预算：谁也超不过宿主

计划里的 `cpus` / `memory` 是规划器按经验写的，它不知道跑在哪台机器上。实测有一轮要了 6 CPU / 10Gi，
而 Docker VM 只有 12 CPU / 7.4Gi —— 内存超配、容器被 OOM 杀掉、后续探针全部报 `No such container`。
所以准备阶段会读 `docker info` 的 `NCPU` / `MemTotal`，按比例封顶后再按比例压缩，并把
「要了多少 / 给了多少」写进日志。

### 工具层的安全边界

规划期工具**只读外部世界、只写工作目录**，没有工具能修改容器或改系统配置。
即使规划器被网页内容注入，最坏结果也只是「产出一份烂计划」，会被计划校验器拦下。

唯一有副作用的兜底 `shell` 带破坏性片段拦截与密钥剥离，并限制在工作目录内——
但它不是沙箱（拦不住命令内部写的绝对路径）。真正的隔离由执行阶段的容器承担。

联网工具不做域名白名单，只做地址空间过滤：拒绝回环 / 私有网段 / 链路本地地址（含云元数据端点）
与非 HTTP/HTTPS 协议。用量由预算控制（工具调用次数、检索次数、抓取字节数）。

### 检索：服务商优先，自建兜底

`web_search` 是一个壳，按可用性自动选后端：

1. **服务商检索接口**（`tools.retrieval.provider`，例如 DeepSeek 的 `/v1/tools/search`、`/v1/tools/fetch`）：
   由**我们的代码**执行，可控、可计数、可审计；`web_fetch` 优先用它拿 Markdown；
2. **自建后端**（`web_search.builtin_backend`）+ 本地 HTTP 抓取；
3. **服务端原生检索**（能力开关 `allow_native_web_search`）：模型在服务商侧检索，我们看不到过程。

**planner 默认关掉原生检索**：开着的时候检索发生在服务商侧、结果并进同一次 completion，
`tool_calls` 里看不到「到底查了什么、读了哪一页」。实测有一轮 61 次工具调用里 `web_fetch` 只有 1 次，
官方部署文档一页都没读——原生检索只给了摘要却没落到抓取。关掉后模型必须显式调用
`web_search` → `web_fetch`，全程可审计。

### 工具装配：一个 Profile 决定要哪些工具组

`tools.Assemble(profile, opts)` 按声明装配，而不是为每个智能体复制一份代码：

```go
type Profile struct {
    Name       string
    FS         bool // fs_list / fs_read / fs_grep / fs_find
    Web        bool // web_search / web_fetch
    Material   bool // download / unpack / git_clone
    Shell      bool // shell（兜底）
    Background bool // background_run / background_poll
    SubAgent   bool // spawn_subagent
}
```

规划器用 `tools.ReconProfile`：文件系统 4 个、联网 2 个、物料 3 个（`git_clone` 取决本机是否装了 git）、
兜底 `shell`、后台 2 个、子智能体 1 个——只读外部世界 + 把物料取到工作目录。
worker 不走这套装配：它的工具面刻意只保留容器内三个（见「worker」一节），避免它跑去做规划期的活。

### 上下文压缩阈值：按模型窗口算，不写死

`agent.max_context_chars: 0`（默认）表示按 provider 的 `context_window_tokens` 自动推算：

```
阈值字符数 = 窗口 token × 3 字符/token × 70%
```

128k 窗口 → 约 268,800 字符；1M 窗口 → 约 2,100,000 字符。不写死是因为同一个阈值对 128k 会在快满时才压缩、
对 1M 会在只用了百分之几时白压一次。

### 计划的硬约束

每个检查点必须有机器可判定的 `check` 与幂等 `pre_check`，执行容器的镜像必须固定 tag。
`hint` 不再是「只给方向」——它**可以写具体命令、路径、预期现象**，因为执行者需要的是
能直接上手的指南。校验器「偏向放手」：只有破坏这些不变量才硬拒绝，规模与风格问题只警告。

检查点数量硬上限 8（提示词建议 3~6）。一个检查点应当是一次可验证的状态跃迁，
不是一条命令；互相独立的只读检查要合并到同一个检查点的多条 `check`。

`usage` 块的校验偏向「保证描述的东西真实存在」：容器名必须在 `containers` 里、`access[].port` 必须是
该容器声明过的端口、`poc.harness` 若写 `material:x` 则 `x` 必须已声明、`poc.negative` 非空则必须有
`cve.patch_version`。`project_run` 缺 `access`、`cve_repro` 缺 `poc` 都会被拒——否则用户拿到的说明书是空的。

## 目录结构

```
EnvGear/
├── cmd/envgear/          命令行入口（run / resume / reexport / doctor）
├── configs/llm.yaml       运行侧配置：服务商、角色绑定、工具参数、资源预算
├── prompts/               系统提示词（可被磁盘覆盖）
│   ├── scheduler.system.md  长会话调度器
│   ├── planner.system.md    planner.repair.md  planner.replan.md
│   ├── worker.system.md     verify.diagnose.md export.dockerfile.md
│   └── shared/{subagent,compaction}.system.md
├── internal/
│   ├── agent/             智能体基类：对话循环、压缩、重试、后台、子智能体、长会话历史、请求观察
│   ├── config/            配置加载与角色解析（scheduler/planner/worker）
│   ├── container/         控制面：compose 编排、单容器 build/run、镜像加速、快照、回滚、端口映射
│   ├── contracts/         计划结构 + 物化 + 校验 + StageGraph（DAG 状态机）
│   ├── exec/              执行原语：容器内/宿主机跑命令 + 断言求值
│   ├── llm/               模型客户端（OpenAI 兼容协议）
│   ├── llmlog/            模型调用日志（Client 装饰器 + JSONL 记录器）
│   ├── planner/           规划器
│   ├── preflight/         环境自检
│   ├── prompts/           提示词加载器（内嵌 + 磁盘覆盖）
│   ├── scheduler/         调度器（LLM Orchestrator + 固定流水线）+ 六个阶段 + 导出 + 比赛打包
│   │   ├── orchestrator.go  长会话调度器与阶段工具
│   │   ├── answer.go        answer.zip 打包
│   │   └── templates/       USAGE.md 的两份渲染模板（CVE / 项目部署）
│   ├── tools/             规划期工具层：文件系统、联网、物料获取、后台执行
│   └── worker/            执行智能体：容器内 shell + 读落盘日志
└── testdata/              调试用样例项目
```

## 模型调用日志

每次调用都会往 `runs/<任务标识>/llm/calls-*.jsonl` 追加一行，记录**本次新增的消息全文 +
完整上下文的结构摘要 + 完整响应（含未建模字段，如 `reasoning_content`）+ 用量 + 延迟 + 错误分类**。
`full_request: true` 时额外存完整上下文，可离线回放。

它是在 `llm.Client` 这一层用装饰器截获的，智能体代码完全不感知：

```go
client := llmlog.Wrap(llm.NewOpenAI(opts), recorder, "planner")
```

`agent` 字段会区分 `scheduler` / `planner` / `worker/<容器>` / `export/dockerfile`。
`resume` / `reexport` 也会重新挂上记录器，因此断点续跑后的调用同样会落盘。
调度器的完整上下文另外保存在 `scheduler/context.jsonl`（每次请求一行）。

开关与参数在 `configs/llm.yaml` 的 `logging` 下，默认开启、默认脱敏。
细节见 [`docs/llm-call-log.md`](docs/llm-call-log.md)。

### 日志裁剪（文件数与体积）

产物目录里最容易膨胀的是「每条 worker 命令两个日志文件」和「每条探针三个证据文件」。
`logging` 提供显式开关：

| 配置 | 默认 | 作用 |
|---|---|---|
| `worker_cmd_logs` | `failures` | `full` 全保留；`failures` 只保留失败/超时命令；`off` 完全不落盘 |
| `max_cmd_output_bytes` | 1 MiB | 单条命令 stdout/stderr 上限，超出保留头尾并写截断标记 |
| `planner_transcript` | true | `planner/transcript.json` + `raw.txt` |
| `worker_transcripts` | true | `workers/*/transcript.json` |
| `evidence` | true | 逐条探针的 `stdout.log` / `stderr.log` / `result.json` |
| `scheduler_context` | true | `scheduler/context.jsonl` + `last_context.json`（仅 llm 模式） |
| `supervisor_artifacts` | true | `supervisor/` 下的修复会话产物 |
| `llm_calls.enabled` | true | 每次模型调用的 JSONL 记录 |

默认 `worker_cmd_logs: failures` 是相对旧行为的主动裁剪：成功命令仍有
`tool_calls.jsonl` 里的参数/摘要/退出码，只有完整 stdout/stderr 不再常驻。
比赛需要完整 Trace 时把它改回 `full`，或只把 `evidence` 打开。

## 配置说明

`configs/llm.yaml` 已预置三家 OpenAI 兼容服务商：DeepSeek、智谱 GLM、阿里云百炼。
密钥只通过环境变量（`api_key_env`）或命令行 `--api-key` 提供，不落盘。

**每个字段的含义、可选值、默认值与「是否真的生效」见 [`docs/llm-config.md`](docs/llm-config.md)。**
计划字段见 [`docs/plan-fields.md`](docs/plan-fields.md)，检索选型见 [`docs/retrieval.md`](docs/retrieval.md)。

```powershell
$env:GLM_API_KEY = "..."
go run ./cmd/envgear run --task "..." --provider glm
```

## 已知边界

- **验收没做自动差分验证**：计划的 `usage.poc.negative` 会给用户一条「修复版必须不触发」的对照命令，
  `acceptance.negative_on_image` 也会被校验与记录，但验收阶段不会自动起修复版容器去比对。
- **验收失败的处理取决于调度模式**：`pipeline` 模式下 `verify` 判 `fail` 就结束任务；
  `llm` 模式下调度器会看到失败事实，自行决定重试执行、重规划或放弃。
- **合成模式的容器是「空壳」**（PID 1 是 `sleep infinity`，服务由 worker 启动，见「prepare」）。
  机器重启后 `docker start` 只会把空壳拉起来，业务进程不会自动恢复；
  但导出的 Dockerfile 会把启动命令写进 `CMD`，交付物不受影响。
- **`USAGE.md` 依赖 planner 写 `usage` 块**：老计划没有该块时不生成说明书（只写一条日志），
  但仍然会写 `summary.md`；CVE 任务缺 `usage` 会在计划校验时给警告。
- **导出翻译依赖模型**：模型不可用时导出直接失败（不再有「系统自己拼文本」的兜底路径），
  这是刻意的——两套翻译器会让产物不可预测。
- **导出验证是「构建 + 启动 + 验收」三联**：单容器用 `docker build/run/exec`，
  多容器用 compose；构建失败、启动失败、验收失败都会交还模型重写 Dockerfile，有界重试。
  用尽后按设计**停止任务**并报告失败原因，不会留下跑不起来的产物。
- **导出时物料会整份复制进构建上下文**（自包含的代价）。大仓库（含 `node_modules`）会让
  `export/` 达到数百 MB，且 Windows 上可能触及路径长度上限。
- **比赛交付只支持单容器**：多容器任务会拒绝生成 `answer.zip`；
  官方 PoC 必须标记 `external: true`，否则会被当成要 COPY 的 assets。
- **镜像声明的 `VOLUME` 路径（例如 `/tmp`）不在 `docker commit` 快照里**：回滚到快照会丢失
  该路径下的改动。导出的 Dockerfile 用 `RUN` 固定这些改动，所以交付物不受影响；
  但执行期如果在「删除污染目录」之后发生回滚，相关检查点可能需要重跑。
- **planner 有探索硬上限**：默认 30 步、6 分钟；到点后用一个**没有工具**的修复会话把已有分析整理成计划 JSON。
  这是为了避免模型在规划期反复构建/反汇编，把墙钟耗尽后输出不完整计划。
- **worker 会收到 planner 的已确认事实与本容器成功命令历史**，冷重启时也会带上；
  检查点是验收标准而不是执行脚本，worker 可以选择自己的实现方式。
- **`--cleanup` 会回收任务相关的全部资源**：运行期/导出容器、快照镜像、导出镜像、
  名字包含任务标识的临时探索镜像、运行期与导出网络。`answer/` 与日志保留。
- **exec 输出直接写文件，不走 stdio 管道**；超时/取消时杀整个进程组，避免孙子进程
  占着管道让上层永远等 EOF。
- **导出校验允许 COPY 物料目录的子路径**（例如 `COPY assets/src/seed.sql`），
  并能正确跳过 RUN heredoc/续行里的伪指令。
- 规划期会把网络失败并入规划失败；补偿是规划无副作用，可整体重试。
- DuckDuckGo 自带检索是 best-effort，生产环境建议配 SearXNG。
