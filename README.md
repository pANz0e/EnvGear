# EnvGear

面向「环境构建 / 漏洞复现」的多智能体系统。本仓库当前包含三部分：

1. **智能体基类**（`internal/agent`）——一套可复用的对话-工具循环，含上下文压缩、错误恢复、后台慢操作、子智能体。
2. **规划器**（`internal/planner`）——把自然语言任务变成可机器执行的环境构建计划。
3. **调度器**（`internal/scheduler`）——系统入口：先做环境自检，再按阶段（Stage）驱动流水线。目前只挂了规划阶段。

执行阶段（worker 派发 / 分析器 / 验收器）尚未实现，但接口已经留好：任何新能力实现 `scheduler.Stage` 即可挂进流水线，不需要改调度器本体。

## 快速开始

```powershell
cd EnvGear

# 1. 配好密钥（不要写进配置文件）
$env:DEEPSEEK_API_KEY = "sk-..."

# 2. 需要代理时
$env:HTTPS_PROXY = "http://127.0.0.1:7897"

# 3. 环境自检（不调用模型，不花钱）
go run ./cmd/envgear doctor

# 4. 跑一次规划
go run ./cmd/envgear plan --task "复现 CVE-2021-41773，Apache httpd 2.4.49，最后要能读到 /etc/passwd"

# 5. 已有源码时直接让规划器读
go run ./cmd/envgear plan --task "把这个项目跑起来" --source .\testdata\sample-service
```

产出落在 `runs/<任务标识>/`：

| 文件 | 内容 |
|---|---|
| `plan.json` | 机器可读的完整计划 |
| `plan.yaml` | 同一份计划的人类可读形式 |
| `summary.md` | 摘要报告：容器、物料、里程碑、探针、假设、警告 |
| `transcript.json` | 完整对话转录（含每次工具调用） |
| `tool_calls.jsonl` | 工具调用流水，便于排查 |
| `llm/calls-*.jsonl` | **每次模型调用的请求与响应**（默认开启，见下） |
| `llm/tools.json` | 本次会话的工具清单（只写一次） |
| `planner_raw.txt` | 模型最后一次原始输出 |
| `run.log` | 运行日志 |

### 模型调用日志

每次调用大模型都会往 `runs/<任务标识>/llm/calls-*.jsonl` 追加一行，记录
**本次新增的消息全文 + 完整上下文的结构摘要 + 完整响应（含未建模字段）+ 用量 + 延迟 + 错误分类**。
`full_request: true` 时额外存完整上下文，可直接离线回放。

它是在 `llm.Client` 这一层用装饰器截获的，智能体代码完全不感知：

```go
client := llmlog.Wrap(llm.NewOpenAI(opts), recorder, "planner")
```

开关与参数在 `configs/llm.yaml` 的 `logging.llm_calls` 下，默认开启、默认脱敏。
细节见 [`docs/llm-call-log.md`](docs/llm-call-log.md)。

## 目录结构

```
EnvGear/
├── cmd/envgear/          命令行入口（plan / doctor）
├── configs/llm.yaml       运行侧配置：服务商、角色绑定、工具参数
├── prompts/               系统提示词（整体维护，按需加载，可被磁盘覆盖）
│   ├── planner.system.md
│   ├── planner.repair.md
│   ├── worker.system.md
│   └── shared/{subagent,compaction}.system.md
├── internal/
│   ├── agent/             智能体基类：对话循环、压缩、重试、后台、子智能体、长会话历史
│   ├── config/            配置加载与角色解析
│   ├── container/         控制面：compose 编排、镜像加速、快照（docker commit）、回滚、回收
│   ├── contracts/         计划数据结构 + 物化 + 校验 + StageGraph（DAG 状态机）
│   ├── exec/              执行原语：容器内/宿主机跑命令 + 断言求值
│   ├── llm/               模型客户端（OpenAI 兼容协议）
│   ├── llmlog/            模型调用日志（Client 装饰器 + JSONL 记录器）
│   ├── planner/           规划器
│   ├── preflight/         环境自检
│   ├── prompts/           提示词加载器（内嵌 + 磁盘覆盖）
│   ├── scheduler/         调度器 + 流水线阶段（planner / prepare / execute）
│   ├── tools/             规划期工具层：文件系统、联网、物料获取、后台执行
│   └── worker/            执行智能体：容器内 shell + 读落盘日志
└── testdata/              调试用样例项目
```

## 流水线

```
planner  →  prepare  →  execute  →  （verify 待实现）
   ↓          ↓            ↓
 产物计划   起容器+挂物料   DAG 派发 + 容器探针
```

### prepare：拓扑准备

1. 本地缺镜像时按 `tools.runtime.image_mirror` 从加速器拉取，再打回标准名
2. 生成 compose 文件（网络、容器、物料只读挂载、端口发布）并 `compose up -d`
3. 校验容器在跑 + 跑 `ready_probe`
4. 校验每份物料的挂载（`materials[].verify`，在容器内用容器内路径执行）

容器名会带任务前缀（`<project>-<service>`），避免两个任务重名。

### execute：DAG 派发

- 计划里的 `stages` 物化成 **DAG**：补反向边、算稳定拓扑序、维护节点状态
- **一个容器一个 worker 长会话，同容器串行；跨容器并行**（受 `max_parallel_workers` 约束）
- 节点就绪 = 直接前驱全部 `passed`/`skipped`（不做传递闭包）
- 前置检查全过 → 整段 `skipped`，下游照常推进
- worker 干完 → **内核跑探针**（`sh -lc`，绝对路径）→ 全过才算 `passed`，并 `docker commit` 一个快照
- 探针失败 → 把**实测失败原因**附给同一个会话重试，最多 `stage_max_rounds` 轮 → 仍失败则 `blocked` 并沿依赖链传播

### worker：容器内执行

- 工具只有三个：`shell`（容器内执行）、`read_log`、`grep_log`
- 命令**完整输出落盘**到 `runs/<task>/stages/<container>/cmd-NNN/`，回给模型的只有「退出码 + 头尾摘要 + 全文路径」
- 长日志不占上下文：模型用 `grep_log` 定位、`read_log` 看指定行区间
- **长会话**：`agent.Run` 支持传入历史，worker 跨 stage 复用同一份对话，所以它记得前面装过什么、踩过什么坑
- 没有联网/物料工具——需要的东西规划期已挂载进来，worker 不该重下源码


## 关键设计

### 工具层的安全边界

规划期工具**只读外部世界、只写物料暂存区**，没有工具能修改容器或改系统配置。
即使规划器被网页内容注入，最坏结果也只是「产出一份烂计划」，会被计划校验器拦下。

唯一的例外是兜底 `shell`（见下文），它带有破坏性命令拦截与密钥剥离，并且只约束工作目录，
不是沙箱——真正的隔离靠执行阶段的容器。

联网工具不做域名白名单，只做地址空间过滤：拒绝回环 / 私有网段 / 链路本地地址（含云元数据端点）
与非 HTTP/HTTPS 协议。用量由预算控制（工具调用次数、检索次数、抓取字节数），而不是清单。

### 物料与「两个路径」

规划器在规划期把物料取到宿主机暂存区，并把实测 `sha256` 写进计划。执行智能体**只认容器内挂载路径**
（例如 `/src`），永远看不到 URL 与宿主机路径。因此：

- 容器内不出现下载动作，不会因容器网络策略失败；
- 多容器共用同一份物料，不重复下载；
- 换物料来源时（tar.gz 换成 deb），只要挂载点不变，计划的 stage 正文可以一字不改。

### 工具装配：一个 Profile 决定要哪些工具组

`tools.Assemble(profile, opts)` 按声明装配，而不是为每个智能体复制一份代码：

```go
type Profile struct {
    Name       string
    FS         bool // fs_list / fs_read / fs_grep
    Web        bool // web_search / web_fetch
    Material   bool // download / unpack / git_clone
    Shell      bool // shell（兜底）
    Background bool // background_run / background_poll
    SubAgent   bool // spawn_subagent
}
```

规划器用 `tools.ReconProfile`（12 个工具）：只读外部世界 + 把物料取到暂存区。
将来的 worker 会用执行 profile（容器内 exec、写文件），analyzer 用只读排查 profile。

### 兜底 shell

`shell` 是给所有智能体的最后手段，用于专用工具覆盖不到的边角检查：

- 工作目录限制在项目根内（`SafePath`）
- 明显破坏性的片段直接拒绝（`rm -rf /`、`mkfs`、`dd of=/dev/…`、`shutdown`、`format c:` 等）
- 子进程环境里剥离所有 `API_KEY` / `TOKEN` / `SECRET` 类变量，避免被脚本 echo 进日志
- 有超时与输出上限；超时提示改用 `background_run`
- Windows 默认用 PowerShell（bash 常指向 WSL，路径会错位成 `/mnt/…`），description 里会告诉模型当前语法

**能力边界要清楚**：它只约束「工作目录」与「命令片段」，**约束不了命令内部写的绝对路径**。
真正的隔离要靠后续的容器，不要把它当沙箱用。

### 上下文压缩阈值：按模型窗口算，不写死

`agent.max_context_chars: 0`（默认）表示按 provider 的 `context_window_tokens` 自动推算：

```
阈值字符数 = 窗口 token × 3 字符/token × 70%
```

128k 窗口 → 约 268,800 字符；1M 窗口 → 约 2,100,000 字符。
不写死一个数是因为：128k 与 1M 用同一个阈值，前者会在快满时才压缩，后者会在只用了百分之几时就白压一次。
需要手工压测时再填具体数字覆盖。

### 检索工具：服务商优先，自建兜底

`web_search` 是一个壳，下面挂三种后端，按可用性自动选择：

1. **服务端工具**（`capabilities.web_search.server_tool: true`，目前只有智谱 GLM 形状）：模型在服务端检索，我们看不到过程；
2. **服务商检索接口**（`tools.retrieval.provider`，例如 DeepSeek 的 `/v1/tools/search`、`/v1/tools/fetch`）：
   由**我们的代码**执行的函数工具，可控、可计数、可审计，`web_fetch` 优先用它拿 Markdown；
3. **自建后端**（`web_search.builtin_backend`）+ 本地 HTTP 抓取。

选型理由与两条官方路径的区别见 [`docs/retrieval.md`](docs/retrieval.md)。
注意 DeepSeek 的模型内检索叫 `deepseek_web_search`，与 GLM 的 `web_search` 形状不兼容，
所以 DeepSeek 必须保持 `server_tool: false`，改用 `tools.retrieval`。

服务商抓取失败时会自动回退本地抓取，并在输出里写明回退原因；检索不可用只影响单个工具，不会让规划失败。

### 计划的硬约束

计划里不能出现具体命令（只给方向），每个里程碑必须有机器可判定的探针与幂等前置检查，
执行容器的镜像必须固定 tag。校验器「偏向放手」：只有破坏这些不变量才硬拒绝，
规模与风格问题只警告。

## 配置说明

`configs/llm.yaml` 里已经预置三家 OpenAI 兼容服务商：DeepSeek、智谱 GLM、阿里云百炼。
密钥只通过环境变量读取（`api_key_env`），或命令行 `--api-key` 临时覆盖。

**每个字段的含义、可选值、默认值与「是否真的生效」，见 [`docs/llm-config.md`](docs/llm-config.md)。**

切换模型示例：

```powershell
$env:GLM_API_KEY = "..."
go run ./cmd/envgear plan --task "..." --provider glm
```

## 已知边界

- 目前只实现到「规划」，不建容器、不执行部署。
- 规划期会把网络失败并入规划失败；补偿是规划无副作用，可整体重试（`budget.max_plan_retries`）。
- 服务端原生检索的调用次数由服务商掌控，我们无法精确计数，只能靠整体步数预算间接约束。
- DuckDuckGo 自带检索是 best-effort，生产环境建议配 SearXNG。
