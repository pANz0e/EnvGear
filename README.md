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
planner → prepare → execute → verify → export → verify-export
   ↓         ↓         ↓         ↓        ↓           ↓
 计划     起容器+挂料   DAG 派发  任务级验收  Dockerfile  导出产物能起来
                                  （四态）   + compose   且验收仍通过
```

所有阶段都由 `scheduler` 统一串联：它们只实现 `PipelinePhase` 接口，
互不调用，也不各自决定何时运行。

### prepare：拓扑准备

1. 跑镜像准备：本地 → 官方 → 加速器（失败时把两次失败原因都报出来）
2. 生成 compose 文件（网络、容器、端口发布）并 `compose up -d`；随后把物料**复制进容器**
3. 校验容器在跑 + 跑 `ready_check`
4. 校验每份物料已就位（`mounts[].check`，在容器内用容器内路径执行）

容器名会带任务前缀（`<project>-<service>`），避免两个任务重名。

### execute：DAG 派发

- 计划里的 `stages` 物化成 **DAG**：补反向边、算稳定拓扑序、维护节点状态
- **一个容器一个 worker 长会话，同容器串行；跨容器并行**（受 `max_parallel_workers` 约束）
- 节点就绪 = 直接前驱全部 `passed`/`skipped`（不做传递闭包）
- 前置检查全过 → 整段 `skipped`，下游照常推进
- worker 干完 → **内核跑探针**（`sh -lc`，绝对路径）→ 全过才算 `passed`，并 `docker commit` 一个快照
- 探针失败 → 回滚到最近成功快照 → **换冷重启的 worker**（只带机械事实摘要）→ 重试
- 同一失败签名连续 3 次 → 停止盲试，直接进入局部重规划
- 重试耗尽 → **局部重规划**（失败 stage + 下游子图），受 `max_replans` 约束

### worker：容器内执行

- 工具只有三个：`shell`（容器内执行）、`read_log`、`grep_log`
- 命令**完整输出落盘**到 `workers/<容器>/cmds/cmd-NNN/`，回给模型的只有「退出码 + 头尾摘要 + 全文路径」
- 长日志不占上下文：模型用 `grep_log` 定位、`read_log` 看指定行区间
- **长会话**：`agent.Run` 支持传入历史，worker 跨 stage 复用同一份对话
- 没有联网/物料工具——需要的东西规划期已复制进容器，worker 不该重下源码

### verify：任务级验收（四态）

stage 探针全过只说明**环境可能可用**；只有这里通过才说明**任务达成**。

| 状态 | 判据 | 含义 |
|---|---|---|
| `pass` | 断言满足 | 任务达成 |
| `fail` | 命令跑通了但断言不满足 | 环境不达标 |
| `invalid` | 退出码 126/127（程序不存在）或验收命令为空 | 验收标准本身有问题 |
| `inconclusive` | 超时 / 容器不在 / 执行器故障 | 无法判定（会重跑一次） |
| `skipped` | 环境都没建成 | 没资格跑验收 |

`fail` / `invalid` / `inconclusive` 都会让任务失败并写清原因。
判定**纯代码**，保证可复现；模型只被允许在非通过时补一段归因说明，**不改变四态**。

### export：翻译成 Dockerfile，并由验证器确认它能起来

翻译只做机械映射，全程不调模型：

| 输入 | 输出 |
|---|---|
| 成功的构建命令 | 一条命令一个 `RUN`（见下） |
| 独立的 `export A=1` | `ENV A=1` |
| 引用过的物料 | `COPY materials/<x> <to>`（物料复制进构建上下文，产物自包含） |
| 最后一条后台启动命令 | `CMD`（剥掉 setsid/nohup、去掉重定向与 `&`） |
| `ready_check` | `HEALTHCHECK` |

三条必须记住的翻译规则：

1. **一条命令一个 RUN，不用 `&&` 合并**。原环境里 worker 每条命令都是独立的 `sh -lc`，
   shell 状态不跨命令保留；合并成一条 RUN 会让状态意外延续，反而不是忠实复现。
2. **多行命令要补分隔符再续行**。Dockerfile 只能靠反斜杠续行，而续行会把所有行拼成
   一行交给 shell——原先的换行分隔就丢了（`set +e` 换行 `run() {...}` 会直接语法错误）。
   所以渲染时在需要的地方补 `;`。
2. **按 worker 标注的意图取舍**。每条 container 内命令都带 `kind`（`build` / `probe`）：
   `probe` 一律不进镜像，`build` 一定进。只有旧配方没有 `kind` 时才退回字面启发式。
   这比「猜这条 `ps`/`echo`/`tail` 是不是构建步骤」可靠得多——medusa 的配方里
   131 条 build 阶段命令只有 11 条真正在搭环境，其余全是探测。
3. **补建隐含目录**。配方只记录成功命令，而一条失败命令可能已经产生有用副作用
   （实测：`mkdir -p /work && javac ...` 首次失败未记录，随后单独 javac 成功被记录，
   于是 `/work` 的创建丢了）。所以从 `cd X` 与重定向目标反推目录，统一补一条 `mkdir -p`。

导出后由**验证器**校验：构建 → 启动 → 在**导出环境里再跑一遍任务级验收**。
构建失败时会做有界修复（最多 4 轮）：定位失败的 RUN → 剔除 → 重建（大多数情况是
worker 当时的诊断命令，在构建期无法复现）。修复用尽或启动/验收失败则任务停下并报告，
**不会**留下一个「看起来生成了但跑不起来」的产物。


## 关键设计

### 工具层的安全边界

规划期工具**只读外部世界、只写物料暂存区**，没有工具能修改容器或改系统配置。
即使规划器被网页内容注入，最坏结果也只是「产出一份烂计划」，会被计划校验器拦下。

唯一的例外是兜底 `shell`（见下文），它带有破坏性命令拦截与密钥剥离，并且只约束工作目录，
不是沙箱——真正的隔离靠执行阶段的容器。

联网工具不做域名白名单，只做地址空间过滤：拒绝回环 / 私有网段 / 链路本地地址（含云元数据端点）
与非 HTTP/HTTPS 协议。用量由预算控制（工具调用次数、检索次数、抓取字节数），而不是清单。

### 物料：复制进容器，不进卷

物料（`guide.mounts[]`）在容器启动后被 `docker cp` 进去，**不用 compose 卷**。

理由：卷是宿主机目录，不在容器层里——回滚到快照时卷里的改动不会跟着回滚、
快照拍不到、导出时又得单独把宿主目录塞进构建上下文。三者口径不一致，
就会出现「看起来回滚了、实际没有」的环境。复制进去之后，物料是容器文件系统的一部分，
快照 / 回滚 / 导出看到的是同一份东西。

复制进去的物料是**可写的副本**：worker 可以直接在里面 `npm install` / `make` / 改配置。
宿主上的 `local_path` 永远不受影响；副本被改坏也不怕——重试会回滚到快照，
容器重建会重新复制一份。

### 资源预算：谁也超不过宿主

计划里的 `cpus` / `memory` 是**规划器按经验写的**，它不知道跑在哪台机器上。
实测 medusa 那轮要了 6 CPU / 10Gi，而 Docker VM 只有 12 CPU / 7.4Gi——
内存直接超配，容器被 OOM 杀掉，后续探针全部报 `No such container`。

所以准备阶段会：

1. 用 `docker info` 读宿主可用量（`NCPU` / `MemTotal`，即容器真正能用的量）；
2. 取 `resource_budget_ratio`（默认 **0.4**）算出预算；
3. 超出就**按比例压缩**所有容器（保留相对大小），并把「要了多少 / 给了多少」写进日志。

### 物料与「两个路径」

规划器在规划期把物料取到宿主机暂存区，并把实测 `sha256` 写进计划。执行智能体**只认容器内路径**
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

- **验收没做差分验证**（`negative_on_image` 只被校验与记录，没有真的起修复版容器对比）。
- **验收失败不会触发重规划**：`verify` 判 `fail` 就结束任务，交由人决策；
  只有 worker 侧的重试耗尽才会触发局部重规划。
- 规划期会把网络失败并入规划失败；补偿是规划无副作用，可整体重试。
- 服务端原生检索的调用次数由服务商掌控，我们无法精确计数，只能靠整体步数预算间接约束。
- DuckDuckGo 自带检索是 best-effort，生产环境建议配 SearXNG。
- **导出验证对「诊断命令极多」的项目可能不收敛**：配方里只保留成功命令，而探索型 worker
  会产生大量诊断（实测 medusa 的 app 容器有 143 条）。我们已经做了两件事来压制它
  （纯观测命令过滤、runtime 阶段命令不进镜像），但对于大型 monorepo，构建期仍可能有
  若干条命令无法复现，靠「剔除 + 重建」的有界修复（`maxExportRepairs`）逐个磨，
  轮次用尽后按设计**停止任务**并报告失败原因，不会留下跑不起来的产物。
  真要收敛，下一步应当做的是「按 stage 归并 + 只重放可复现子集」，而不是继续加轮次。
- 导出时物料会**整份复制进构建上下文**（自包含的代价）。大仓库（含 node_modules）
  会让 `export/` 目录达到数百 MB 量级，且 Windows 上可能触及路径长度上限。
