# EnvGear

**给一句自然语言任务，交付一个真实可运行、可复现的环境。**

EnvGear 是一个面向「环境构建 / 漏洞复现」的多智能体系统。它会把用户的任务描述拆成可机器验证的计划，启动 Docker 拓扑，派出执行智能体在容器内一步步搭环境，用探针和任务级验收确认环境真的可用，最后导出 Dockerfile 或官方部署文件，并附上一份使用说明。

典型用途：

- 复现某个 CVE，并留下可重复触发的证据与靶场
- 把一个开源项目从源码跑起来，验证入口和仓库测试
- 为后续的 agent / 评测任务准备一个可重建的运行环境

---

## 支持的两种任务

| 任务类型 | 目标 | 验收重点 |
|---|---|---|
| `cve_repro` | 在真实组件上复现某个 CVE | 用 PoC 触发并取得具体证据，修复版应不触发 |
| `project_run` | 把项目跑起来 | 访问用户可见入口，并尽量执行仓库自带测试 |

任务描述里可以直接给出源码或 PoC 的本地路径，规划器会解析路径、确认存在，再把它们作为物料写进计划。

---

## 工作流程

```text
自然语言任务
    │
    ▼
[planner]        侦察、检索、取物料，产出计划（guide/v2）
    │
    ▼
[prepare]        起容器 / 准备官方部署资产，复制物料，等待就绪
    │
    ▼
[execute]        使用轻量级DAG将任务拆分为连续阶段 → worker 容器内执行 → 探针判定
    │
    ▼
[verify]         任务级验收（llm给出的测试脚本或者仓库自带的测试脚本）
    │
    ▼
[export]         构建配方 → Dockerfile / 官方 compose
    │
    ▼
[verify-export]  用导出物重建、启动，并再跑一遍任务验收
    │
    ▼
runs/<任务ID>/    环境 + 部署产物 + 证据 + 报告 + USAGE.md
```

| 阶段 | 职责 |
|---|---|
| `planner` | 用文件系统、联网、物料工具做侦察；产出带容器、物料、网络、里程碑、验收与使用说明的计划 |
| `prepare` | 按计划创建 compose 拓扑并启动；或按官方 compose 启动；准备镜像、复制物料、检查就绪与端口映射 |
| `execute` | 把计划物化成 DAG；按容器派发 worker；每个里程碑由内核实跑探针判定，成功后提交快照 |
| `verify` | 执行任务级验收；结果分为 `pass` / `fail` / `invalid` / `inconclusive` / `skipped` |
| `export` | 从构建配方生成 Dockerfile 与 compose；官方模式则原样交付官方 docker 资产 |
| `verify-export` | 重新构建并启动导出物，再跑一次任务级验收，证明「翻译出来的环境同样可用」 |

所有阶段都实现同一个 `PipelinePhase` 接口，由 `internal/scheduler` 串联；阶段之间只通过 `RunState` 共享状态，互不直接调用。

---

## 两条部署路径

| 模式 | 适用场景 | 行为 | 产物 |
|---|---|---|---|
| `official` | 项目自带 compose / Dockerfile，或官方文档给了模板 | 跳过 `execute`，直接准备官方资产并验收 | 官方 compose / Dockerfile / env 示例，加上用于固定容器名的 override |
| `synthesized` | 没有官方资产 | worker 在容器内逐里程碑搭建环境 | 从构建配方翻译出的 Dockerfile + compose |

模式由计划里的 `guide.deploy.mode` 决定。`official` 模式下 `stages` 为空，内核不会派发 worker。

---

## 关键设计

**计划是契约。**
计划使用 `guide/v2` schema，把「给人看的备注」和「内核消费的契约」分层。每个里程碑必须有机器可判定的探针与幂等前置检查；计划本身不能写具体命令（探针除外）。校验器只对破坏不变量的问题硬拒绝，规模与风格问题只给警告。

**DAG + 探针 + 快照。**
阶段性任务被拆分成有向无环图，前置全部满足才会派发。worker 完成后由内核在容器内执行探针；全部通过才算完成，并 `docker commit` 一个快照。失败时回滚到最近成功快照，换一个冷启动的 worker 重试；同一失败签名连续出现 3 次会停止盲试，触发受预算约束的局部重规划。

**一个容器一个长会话 worker。**
同一容器内的里程碑串行执行，跨容器并行。worker 只保留三个工具：容器内 `shell`、`read_log`、`grep_log`。`shell` 必须标注 `kind=build`（改变环境）或 `kind=probe`（只观测），这是导出时决定哪些命令进入镜像的依据。完整命令输出落盘，回给模型的只有退出码、头尾摘要和日志路径。

**物料复制进容器，而不是挂卷。**
物料在容器启动后通过 `docker cp` 复制进去，成为容器文件系统的一部分。这样快照、回滚、导出看到的状态一致；宿主上的原始文件不受影响，副本被改坏也可以通过回滚或重建恢复。同时还能解决在window跟linux上文件格式的冲突

**资源预算与常驻进程探测。**
准备阶段读取宿主 Docker 的 CPU / 内存，按比例封顶计划里的资源配额。合成模式下容器需要一个不会退出的前台进程：内核会探测镜像里可用的 `sleep` / `tail`，并同时覆盖 entrypoint 与 command，避免镜像入口或 PATH 导致容器启动即退出；探测不到时退回继承镜像自带入口。

**导出：事实由调度器给，翻译由模型做。**
内核负责挑出 `kind=build` 且构建期可重放的命令、源码物料映射、依赖目录和「构建期办不到」的命令；模型负责合并 `RUN`、提取 `WORKDIR`、挑选 `CMD`、处理日志重定向与后台服务。内核只校验结构（`FROM`、`COPY` 源、禁止复制依赖目录等）。构建失败时，把失败日志和上一版 Dockerfile 交给模型修正，最多 3 轮。

**验收与使用说明。**
任务级验收是纯代码判定：先做 L1 冒烟（访问入口 / 断言页面特征 / 触发 PoC），计划给出 `deploy.test_cmd` 时再执行 L2 仓库测试。非通过时模型只能补充归因说明，不能改变判定。环境通过后，内核按任务类型渲染 `USAGE.md`：planner 用容器内视角写路径与 PoC 语义，内核回填实际宿主端口。

**模型调用可回放。**
每次模型调用都会写入 `runs/<任务ID>/llm/calls-*.jsonl`，记录请求增量、完整响应、用量、延迟与错误分类；开启 `full_request` 时会保存完整上下文。日志在 `llm.Client` 层用装饰器截获，智能体代码无感知。

---

## 快速开始

### 前置条件

- Docker Engine / Docker Desktop，且 `docker compose` 可用

### 1. 配置密钥

密钥只通过环境变量或命令行传入，不写入配置文件。也可通过`api_key`硬编码写进`llm.yaml`

```bash
# Linux / macOS
export DEEPSEEK_API_KEY="sk-..."
# 需要代理时
export HTTPS_PROXY="http://127.0.0.1:7897"
```

```powershell
# Windows PowerShell
$env:DEEPSEEK_API_KEY = "sk-..."
$env:HTTPS_PROXY = "http://127.0.0.1:7897"
```

### 2. 环境自检

不调用模型，不消耗额度：

```bash
go run ./cmd/envgear doctor
```

### 3. 跑完整任务工作流

```bash
go run ./cmd/envgear run \
  --task "复现 CVE-2021-41773，Apache httpd 2.4.49，最后要能读到 /etc/passwd"
```

任务描述也可以从文件读取：

```bash
go run ./cmd/envgear run --task-file task.txt --id my-task
```

### 4. 中断后继续

```bash
go run ./cmd/envgear resume --run runs/my-task
```

已通过的里程碑会自动跳过；失败的回退为待办并重试。进度保存在 `state.json`，每次阶段切换和里程碑变化都会落盘。

### 5. 只重跑导出相关阶段

```bash
go run ./cmd/envgear reexport --run runs/my-task --phases export,verify-export
```

### 常用选项

| 选项 | 说明 |
|---|---|
| `--task` / `--task-file` | 任务描述或描述文件 |
| `--id` / `--out` | 任务标识与产出根目录 |
| `--config` / `--prompts` | 运行配置与提示词目录 |
| `--provider` / `--model` / `--api-key` | 临时覆盖服务商、模型或密钥 |
| `--allow-autofill` | 缺失信息时是否允许自动假设（默认 `true`） |
| `--plan` | 直接加载已有计划，跳过规划阶段 |
| `--cleanup` | 任务结束后回收容器与快照镜像 |
| `--max-wall-clock` | 覆盖计划里的任务墙钟（秒） |
| `--skip-checks` / `--require-runtime` | 跳过自检 / 把容器运行时缺失视为硬失败 |
| `--log-level` | `debug` / `info` / `warn` / `error` |

`envgear plan` 是 `envgear run` 的同义名。完整参数见 `envgear --help`。

---

## 配置

运行配置文件在 `configs/llm.yaml`，主要包括：

- `providers`：OpenAI 兼容服务商，预置 DeepSeek、智谱 GLM、阿里云百炼
- `roles`：`planner` / `worker` / `analyzer` 使用哪个 provider、是否允许原生联网、步数上限
- `agent`：步数、上下文压缩阈值、重试、工具超时、温度、单会话墙钟
- `tools.runtime`：镜像加速、探针/就绪超时、资源预算比例、并行 worker 数、重规划次数、快照与回滚开关
- `tools.retrieval` / `tools.web_search` / `tools.web_fetch`：检索后端与抓取限制
- `logging.llm_calls`：模型调用日志开关、脱敏、轮转与完整上下文选项

该文件不会内嵌进二进制，运行时必须存在，或用 `--config` 指向其他路径。系统提示词默认内嵌；当 `--prompts` 指向的目录存在时，同名文件会覆盖内嵌版本，便于调试提示词而不重新编译。

字段含义与默认值见 [`docs/llm-config.md`](docs/llm-config.md)。

---

## 产物目录

```text
runs/<任务ID>/
├── plan.json / plan.yaml      计划：机器读 / 人读
├── plans/                     重规划前的历史计划版本
├── input.json                 任务输入
├── summary.md                 摘要报告：容器、物料、里程碑、探针、假设、警告
├── USAGE.md                   环境使用说明
├── state.json                 进度与快照信息，resume 依赖它
├── recipe.jsonl               构建配方：成功且当前有效的命令
├── docker-compose.yaml        合成模式的运行期拓扑
├── deploy/                    官方模式的容器名 override
├── run.log                    运行日志
├── workspace/src              源码物料
├── workspace/poc              PoC 物料
├── planner/                   规划会话、工具调用、原始回答
├── workers/<容器>/            执行会话、命令输出、stage 记录
├── evidence/                  探针与验收的 stdout / stderr / result
├── llm/calls-*.jsonl          模型调用记录
└── export/                    导出物：Dockerfile、compose、README
```

官方部署模式下，`export/` 下是 `official/`，内容为官方 compose / Dockerfile / env 文件。

---

## 项目结构

```text
EnvGear/
├── cmd/envgear/           命令行入口：run / plan / resume / reexport / doctor
├── configs/llm.yaml        运行侧配置
├── prompts/                系统提示词（内嵌进二进制，可由磁盘目录覆盖）
├── docs/                   设计文档：配置、计划字段、检索、调用日志、智能体基类
├── internal/
│   ├── agent/              智能体基类：对话循环、上下文压缩、重试、后台与子智能体
│   ├── config/             配置加载与角色解析
│   ├── container/          容器控制面：compose、镜像、快照、回滚、端口、常驻进程
│   ├── contracts/          计划结构、校验、规范化与 StageGraph
│   ├── exec/               容器内 / 宿主机命令执行与断言求值
│   ├── llm/                OpenAI 兼容模型客户端
│   ├── llmlog/             模型调用日志装饰器与 JSONL 记录器
│   ├── planner/            规划器
│   ├── preflight/          环境自检
│   ├── prompts/            提示词加载器
│   ├── scheduler/          流水线编排、六个阶段、导出翻译、使用说明渲染
│   ├── tools/              规划期工具：文件系统、联网、物料、后台执行
│   └── worker/             容器内执行智能体
└── testdata/               调试用样例项目
```

---

## 构建与测试

```bash
# 构建
go build -o envgear ./cmd/envgear

# 发布构建（去符号、去绝对路径）
go build -trimpath -ldflags "-s -w" -o envgear ./cmd/envgear

# 单元测试（默认不需要 Docker）
go test ./internal/...
```

项目没有 cgo，可以交叉编译；但它是一个**宿主机侧驱动器**，会调用本机 Docker，并在 `@control` 阶段执行宿主机命令，因此二进制应在对应操作系统上运行。

有一个会真实起容器、打快照并回滚的用例，默认跳过：

```bash
ENVGEAR_DOCKER_TEST=1 go test ./internal/container/ -run Live -v
```

---

## 文档

- [`docs/llm-config.md`](docs/llm-config.md) — 运行配置的字段、默认值与生效范围
- [`docs/plan-fields.md`](docs/plan-fields.md) — `guide/v2` 计划字段说明
- [`docs/retrieval.md`](docs/retrieval.md) — 联网检索的两条路径与选型
- [`docs/llm-call-log.md`](docs/llm-call-log.md) — 模型调用日志格式
- [`docs/agent-api.md`](docs/agent-api.md) — 智能体基类与工具契约

