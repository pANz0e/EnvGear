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
| `planner_raw.txt` | 模型最后一次原始输出 |
| `run.log` | 运行日志 |

## 目录结构

```
EnvGear/
├── cmd/envgear/          命令行入口（plan / doctor）
├── configs/llm.yaml       运行侧配置：服务商、角色绑定、工具参数
├── prompts/               系统提示词（整体维护，按需加载，可被磁盘覆盖）
│   ├── planner.system.md
│   ├── planner.repair.md
│   └── shared/{subagent,compaction}.system.md
├── internal/
│   ├── agent/             智能体基类：对话循环、压缩、重试、后台、子智能体
│   ├── config/            配置加载与角色解析
│   ├── contracts/         计划数据结构 + 缺省值物化 + 校验
│   ├── llm/               模型客户端（OpenAI 兼容协议）
│   ├── planner/           规划器
│   ├── preflight/         环境自检
│   ├── prompts/           提示词加载器（内嵌 + 磁盘覆盖）
│   ├── scheduler/         调度器与流水线阶段
│   └── tools/             工具层：文件系统、联网、物料获取、后台执行
└── testdata/              调试用样例项目
```

## 关键设计

### 工具层的安全边界

规划期工具**只读外部世界、只写物料暂存区**，没有任何工具能执行命令、写容器、改系统配置。
即使规划器被网页内容注入，最坏结果也只是「产出一份烂计划」，会被计划校验器拦下。

联网工具不做域名白名单，只做地址空间过滤：拒绝回环 / 私有网段 / 链路本地地址（含云元数据端点）
与非 HTTP/HTTPS 协议。用量由预算控制（工具调用次数、检索次数、抓取字节数），而不是清单。

### 物料与「两个路径」

规划器在规划期把物料取到宿主机暂存区，并把实测 `sha256` 写进计划。执行智能体**只认容器内挂载路径**
（例如 `/src`），永远看不到 URL 与宿主机路径。因此：

- 容器内不出现下载动作，不会因容器网络策略失败；
- 多容器共用同一份物料，不重复下载；
- 换物料来源时（tar.gz 换成 deb），只要挂载点不变，计划的 stage 正文可以一字不改。

### 检索工具：原生优先，自带兜底

`web_search` 是一个壳，下面挂两种后端：

- **原生检索**：服务商在服务端执行（智谱 GLM 的 `web_search` 服务端工具即属此类），
  由配置里的 `capabilities.web_search` 声明；
- **自带检索**：SearXNG 或 DuckDuckGo，当原生不可用或未声明时使用。

配置声明可用则优先原生，失败则降级自带，两者都不可用则工具返回明确错误供模型改策略。
降级会记录进计划的 `recon_summary`，不静默。

### 计划的硬约束

计划里不能出现具体命令（只给方向），每个里程碑必须有机器可判定的探针与幂等前置检查，
执行容器的镜像必须固定 tag。校验器「偏向放手」：只有破坏这些不变量才硬拒绝，
规模与风格问题只警告。

## 配置说明

`configs/llm.yaml` 里已经预置三家 OpenAI 兼容服务商：DeepSeek、智谱 GLM、阿里云百炼。
密钥只通过环境变量读取（`api_key_env`），或命令行 `--api-key` 临时覆盖。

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
