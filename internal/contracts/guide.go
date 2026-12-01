// Package contracts 定义智能体之间传递的数据结构。
//
// 本包只有数据结构与纯函数校验，不依赖任何其他包，也不调用大模型。
//
// schema v2 的取舍：**宁可少一个字段，也不要留一个没人读的字段**。
// 相对 v1 删掉了 base / evidence / cleanup / export / links(独立段) / oracle(嵌套) 等一大堆，
// 并把「给人看的备注」与「内核要读的契约」分开（备注在 Plan 上层，契约在 Guide 里）。
package contracts

import "strings"

// SchemaVersion 是计划中间表示的版本号。
//
// v2 与 v1 不兼容：字段被重命名与合并，v1 的计划无法直接读入。
const SchemaVersion = "guide/v2"

// Plan 是规划器的完整输出（计划包）。
//
// 上层字段是「计划元信息 + 给人看的备注」，Guide 是内核真正消费的契约。
// 这两类刻意放在不同层级，避免再出现「声明了但没人读」的暧昧字段。
type Plan struct {
	PlanID         string       `json:"plan_id" yaml:"plan_id"`
	TaskID         string       `json:"task_id" yaml:"task_id"`
	Revision       int          `json:"revision" yaml:"revision"`
	Decision       string       `json:"decision" yaml:"decision"`
	DecisionReason string       `json:"decision_reason" yaml:"decision_reason"`
	Confidence     float64      `json:"confidence" yaml:"confidence"`
	Assumptions    []Assumption `json:"assumptions" yaml:"assumptions"`
	OpenQuestions  []string     `json:"open_questions" yaml:"open_questions"`
	DesignNotes    []DesignNote `json:"design_notes" yaml:"design_notes"`
	Recon          ReconSummary `json:"recon" yaml:"recon"`
	Guide          Guide        `json:"guide" yaml:"guide"`
}

// Assumption 是一条显式记录下来的假设。
type Assumption struct {
	What    string `json:"what" yaml:"what"`
	Why     string `json:"why" yaml:"why"`
	IfWrong string `json:"if_wrong" yaml:"if_wrong"`
}

// DesignNote 解释了某个 stage 为什么这么切分。
type DesignNote struct {
	Stage string `json:"stage" yaml:"stage"`
	Why   string `json:"why" yaml:"why"`
}

// ReconSummary 是规划期侦察的统计，由系统按实际观测覆盖，不由模型自报。
type ReconSummary struct {
	ToolCalls        int      `json:"tool_calls" yaml:"tool_calls"`
	MaterialsFetched int      `json:"materials_fetched" yaml:"materials_fetched"`
	SearchBackend    string   `json:"search_backend" yaml:"search_backend"`
	SearchQueries    int      `json:"search_queries" yaml:"search_queries"`
	URLsFetched      int      `json:"urls_fetched" yaml:"urls_fetched"`
	BlockedAddresses []string `json:"blocked_addresses" yaml:"blocked_addresses"`
}

// Guide 是内核消费的环境构建契约。
type Guide struct {
	Version    string      `json:"version" yaml:"version"`
	Task       Task        `json:"task" yaml:"task"`
	Deploy     Deploy      `json:"deploy" yaml:"deploy"`
	Containers []Container `json:"containers" yaml:"containers"`
	Mounts     []Mount     `json:"mounts" yaml:"mounts"`
	Network    Network     `json:"network" yaml:"network"`
	Stages     []Stage     `json:"stages" yaml:"stages"`
	Acceptance Acceptance  `json:"acceptance" yaml:"acceptance"`
	Usage      Usage       `json:"usage" yaml:"usage"`
	Budget     Budget      `json:"budget" yaml:"budget"`
}

// Usage 说明「环境建好之后人怎么用」。
//
// 它是**给用户看的**，和 acceptance（给机器判定的检查）严格分开：
// acceptance 可能在容器内跑、用容器内地址；usage 是宿主机上的操作手册——
// 里面的路径一律用**容器内视角**写（`/`、`/poc/x.php`、容器内端口），
// 宿主端口由内核在渲染时回填（规划期不可能知道随机分配的端口）。
//
// 两类任务的重点不同，所以用同一结构下的不同子块表达：
//   - cve_repro：`poc`（怎么触发 + 修复版怎么对照）
//   - project_run：`access`（用户能打开的入口列表）
type Usage struct {
	// Entry 是主入口，两类任务都要给。
	Entry UsageEntry `json:"entry"`
	// Access 是项目部署任务的可见入口（首页 / API / 管理台…）。
	Access []UsageAccess `json:"access,omitempty" yaml:"access,omitempty"`
	// POC 是漏洞复现任务的触发方式与修复版对照。
	POC *UsagePOC `json:"poc,omitempty" yaml:"poc,omitempty"`
	// Notes 是给用户的补充说明（坑、注意事项、常用命令）。
	Notes []string `json:"notes,omitempty" yaml:"notes,omitempty"`
}

// UsageEntry 是主入口。
type UsageEntry struct {
	// Container 是逻辑容器名。
	Container string `json:"container"`
	// Path 是容器内的访问路径或工作目录（如 `/`、`/admin`、`/poc`）。
	Path string `json:"path,omitempty" yaml:"path,omitempty"`
	// Desc 一句话说明从这个入口能看到什么。
	Desc string `json:"desc,omitempty" yaml:"desc,omitempty"`
	// Cmd 是容器起来之后**默认执行**的命令（容器内视角，如
	// `/usr/local/bin/php -S 0.0.0.0:8000 -t /poc`）。
	//
	// 它存在的理由：导出的镜像必须能自己把服务跑起来。如果计划里没有 runtime
	// 阶段的命令，内核就没有任何「启动命令」可翻译成 CMD，导出的容器会启动即退出
	// ——CVE 复现就残了。有了这个字段，纯物料环境也能产出能常驻的镜像。
	Cmd string `json:"cmd,omitempty" yaml:"cmd,omitempty"`
}

// UsageAccess 是一个可访问的服务入口（项目部署任务）。
type UsageAccess struct {
	Container string `json:"container"`
	// Port 是**容器内**端口；宿主端口由内核回填。
	Port int    `json:"port"`
	Path string `json:"path,omitempty" yaml:"path,omitempty"`
	Desc string `json:"desc,omitempty" yaml:"desc,omitempty"`
}

// UsagePOC 是漏洞复现任务的利用方式。
type UsagePOC struct {
	// Harness 说明靶场从哪来：`material:<物料名>` 或 `inline`。
	Harness string `json:"harness,omitempty" yaml:"harness,omitempty"`
	// TriggerHTTP 形如 `GET /cve.php?poc=...`（路径用容器内视角）。
	TriggerHTTP string `json:"trigger_http,omitempty" yaml:"trigger_http,omitempty"`
	// TriggerCLI 是容器内命令行触发方式。
	TriggerCLI string `json:"trigger_cli,omitempty" yaml:"trigger_cli,omitempty"`
	// Expect 是触发成功的证据特征（如 `uid=0(root)`）。
	Expect string `json:"expect,omitempty" yaml:"expect,omitempty"`
	// Negative 是「修复版必须不触发」的对照。
	Negative *UsageNegative `json:"negative,omitempty" yaml:"negative,omitempty"`
}

// UsageNegative 是修复版对照命令。
type UsageNegative struct {
	Cmd    string `json:"cmd"`
	Expect string `json:"expect,omitempty" yaml:"expect,omitempty"`
}

// IsEmpty 判断 usage 是否什么都没写。
func (u Usage) IsEmpty() bool {
	return strings.TrimSpace(u.Entry.Container) == "" &&
		len(u.Access) == 0 && u.POC == nil && len(u.Notes) == 0
}

// 部署模式。
const (
	// DeployOfficial 表示直接使用项目自带的 docker 资产（compose / Dockerfile），
	// 内核只负责把它们拉起来、做冒烟与测试验收，**不派发 worker**。
	DeployOfficial = "official"
	// DeploySynth 表示由规划器设计容器拓扑，worker 一个个里程碑把环境搭出来。
	DeploySynth = "synthesized"
)

// Deploy 描述「怎么把项目部署起来」。
//
// official 模式的产出就是官方文件本身，可信度远高于我们翻译出来的 Dockerfile；
// 因此它是一条独立路径：跳过 worker，直接进验证器。
type Deploy struct {
	// Mode 取 official 或 synthesized（空视为 synthesized）。
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
	// ComposeFile 是官方 compose 文件在**工作目录内的相对路径**。
	ComposeFile string `json:"compose_file,omitempty" yaml:"compose_file,omitempty"`
	// EnvFile 是官方 compose 依赖的 env 文件（如 .env.example 复制成 .env）。
	EnvFile string `json:"env_file,omitempty" yaml:"env_file,omitempty"`
	// Services 把 compose 服务映射到我们的逻辑容器名与就绪探针。
	Services []DeployService `json:"services,omitempty" yaml:"services,omitempty"`
	// TestCmd 是仓库自带的测试命令（L2 验收）。空表示没有可用测试。
	TestCmd string `json:"test_cmd,omitempty" yaml:"test_cmd,omitempty"`
	// TestRunIn 是跑测试的容器逻辑名。
	TestRunIn string `json:"test_run_in,omitempty" yaml:"test_run_in,omitempty"`
	// TestTimeoutSec 是测试命令的超时，默认 900。
	TestTimeoutSec int `json:"test_timeout_sec,omitempty" yaml:"test_timeout_sec,omitempty"`
}

// DeployService 是官方 compose 服务与逻辑容器名的映射。
type DeployService struct {
	// Service 是 compose 文件里的服务名。
	Service string `json:"service" yaml:"service"`
	// As 是我们的逻辑容器名（acceptance.run_in 与探针都用它）。
	As string `json:"as" yaml:"as"`
	// Port 是该服务的容器内端口，仅用于日志与提示。
	Port int `json:"port,omitempty" yaml:"port,omitempty"`
	// Ready 是容器内可执行的就绪探针；为空时只看容器在跑。
	Ready string `json:"ready_cmd,omitempty" yaml:"ready_cmd,omitempty"`
}

// IsOfficial 判断是否走官方部署资产路径。
func (d Deploy) IsOfficial() bool {
	return strings.EqualFold(strings.TrimSpace(d.Mode), DeployOfficial)
}

// Task 描述这次任务是什么。两类任务用互斥子块，字段不会互相污染。
type Task struct {
	ID      string `json:"id" yaml:"id"`
	Kind    string `json:"kind" yaml:"kind"` // cve_repro | project_run
	Summary string `json:"summary" yaml:"summary"`
	// FrozenPaths 是题目规定不能改动的路径（比赛环境通常写 /app）。
	// 导出时会被交给翻译模型，并在硬校验里拒绝明显写入这些路径的指令。
	FrozenPaths []string `json:"frozen_paths,omitempty" yaml:"frozen_paths,omitempty"`
	// Submission 说明交付物的形态。空值表示普通交付；
	// incremental_dockerfile 表示比赛要求的「从基础镜像开始的增量 Dockerfile」。
	Submission string `json:"submission,omitempty" yaml:"submission,omitempty"`
	// CVE 仅 kind=cve_repro 时出现；project_run 时必须为空。
	CVE *CVETask `json:"cve,omitempty" yaml:"cve,omitempty"`
	// Project 仅 kind=project_run 时出现；cve_repro 时必须为空。
	Project *ProjectTask `json:"project,omitempty" yaml:"project,omitempty"`
}

// CVETask 是漏洞复现任务专属信息。缺任何一项都不可复现。
type CVETask struct {
	ID        string `json:"id" yaml:"id"` // CVE 编号
	Component string `json:"component" yaml:"component"`
	// VulnerableVersion 是必须钉死的脆弱版本。
	VulnerableVersion string `json:"vulnerable_version" yaml:"vulnerable_version"`
	// PatchVersion 可选，用于「修复版本上必须不触发」的差分验证。
	PatchVersion string `json:"patch_version,omitempty" yaml:"patch_version,omitempty"`
	// TriggerPrecondition 是复现该漏洞必须满足的环境前提，例如
	// 「mod_cgi 已加载且根目录 Require all granted」。它决定了 stage 要配什么。
	TriggerPrecondition string `json:"trigger_precondition" yaml:"trigger_precondition"`
	// POCSource 说明利用代码从哪来：inline（写在 acceptance.cmd 里）或物料名。
	POCSource string `json:"poc_source" yaml:"poc_source"`
}

// ProjectTask 是项目运行任务专属信息。
type ProjectTask struct {
	Name         string `json:"name" yaml:"name"`
	Language     string `json:"language" yaml:"language"`
	BuildSystem  string `json:"build_system" yaml:"build_system"`
	RunHint      string `json:"run_hint" yaml:"run_hint"`
	HealthTarget string `json:"health_target" yaml:"health_target"`
}

// Container 是一个要运行的容器。
type Container struct {
	Name      string            `json:"name" yaml:"name"`
	Image     string            `json:"image" yaml:"image"`
	Role      string            `json:"role" yaml:"role"`
	Workdir   string            `json:"workdir,omitempty" yaml:"workdir,omitempty"`
	Ports     []int             `json:"ports,omitempty" yaml:"ports,omitempty"`
	Env       map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	Resources Resources         `json:"resources,omitempty" yaml:"resources,omitempty"`
	// ReadyCheck 作用于**纯净镜像**，只能写官方镜像上必然成立的条件。
	ReadyCheck *Probe `json:"ready_check,omitempty" yaml:"ready_check,omitempty"`
	// StartAfter 仅用于导出 compose 时的启动顺序提示，执行阶段不影响派发。
	StartAfter []string `json:"start_after,omitempty" yaml:"start_after,omitempty"`
}

// Resources 是资源配额。
type Resources struct {
	CPUs   int    `json:"cpus,omitempty" yaml:"cpus,omitempty"`
	Memory string `json:"memory,omitempty" yaml:"memory,omitempty"`
}

// Mount 是一份挂给某个容器的物料。
//
// v1 里 materials + expose 是两个概念，v2 合并成一个「物料-挂载」条目：
// 一条声明同时说清「哪份物料、挂给谁、挂到哪」。
// 同一份物料要挂给多个容器，就写多条。
type Mount struct {
	Name      string `json:"name" yaml:"name"`
	Container string `json:"container" yaml:"container"`
	LocalPath string `json:"local_path" yaml:"local_path"`
	To        string `json:"to" yaml:"to"`
	// Readonly 用指针：nil 视为 true（默认保护物料不被就地修改），显式 false 才可写。
	Readonly *bool  `json:"readonly,omitempty" yaml:"readonly,omitempty"`
	SHA256   string `json:"sha256,omitempty" yaml:"sha256,omitempty"`
	// Origin 说明物料来源：user（用户提供的源码/文件）或 fetched（规划期从外部取得）。
	Origin string `json:"origin" yaml:"origin"`
	// External 表示这份物料在判分/运行时由外部提供（例如比赛官方 PoC 以只读方式
	// 挂载到 /poc），**不要 COPY 进镜像**。运行时仍会被复制进容器。
	External bool    `json:"external,omitempty" yaml:"external,omitempty"`
	Check    []Probe `json:"check,omitempty" yaml:"check,omitempty"`
}

// IsReadonly 返回该物料声明的只读标记（未配置时视为 true）。\n//\n// 注意：这个标记**不再用来改容器内权限**——物料是副本，宿主机原目录不会被动到。
func (m Mount) IsReadonly() bool {
	if m.Readonly == nil {
		return true
	}
	return *m.Readonly
}

// Network 是容器拓扑与互通声明。
type Network struct {
	Name    string    `json:"name" yaml:"name"`
	Publish []Publish `json:"publish,omitempty" yaml:"publish,omitempty"`
	Links   []Link    `json:"links,omitempty" yaml:"links,omitempty"`
}

// Publish 把容器端口映射到宿主机；HostPort 为 0 表示自动分配。
type Publish struct {
	Container     string `json:"container" yaml:"container"`
	HostPort      int    `json:"host_port" yaml:"host_port"`
	ContainerPort int    `json:"container_port" yaml:"container_port"`
}

// Link 声明容器间通信（端口一致性校验 + 给 worker 的访问提示）。
type Link struct {
	From  string `json:"from" yaml:"from"`
	To    string `json:"to" yaml:"to"`
	Port  int    `json:"port" yaml:"port"`
	Alias string `json:"alias,omitempty" yaml:"alias,omitempty"`
}

// Stage 是一个可验证的里程碑。
type Stage struct {
	ID        string   `json:"id" yaml:"id"`
	Container string   `json:"container" yaml:"container"` // 容器名，或 @control
	After     []string `json:"after" yaml:"after"`         // 前置 stage id
	Goal      string   `json:"goal" yaml:"goal"`
	// Pin 可选：需要钉版本时给出。
	Pin *VersionPin `json:"pin,omitempty" yaml:"pin,omitempty"`
	// PreCheck 是幂等前置检查；全部满足则整段跳过。
	PreCheck []Probe  `json:"pre_check" yaml:"pre_check"`
	Hint     string   `json:"hint" yaml:"hint"`
	MustNot  []string `json:"must_not,omitempty" yaml:"must_not,omitempty"`
	// Phase 取 build / runtime / verify，决定导出时落到 Dockerfile 的哪一段。
	Phase string `json:"phase" yaml:"phase"`
	// Check 是探针；必须全部通过（soft 除外）才算这个里程碑达成。
	Check []Probe `json:"check" yaml:"check"`
	// Retries 是该里程碑失败后允许的重试轮次。
	Retries int `json:"retries,omitempty" yaml:"retries,omitempty"`
}

// VersionPin 把版本钉死。
type VersionPin struct {
	Package string `json:"package" yaml:"package"`
	Version string `json:"version" yaml:"version"`
	// From 取值约定："material:<物料名>" 或 "apt:<仓库>" / "pypi" / "npm" / "go"。
	From string `json:"from" yaml:"from"`
}

// Acceptance 是任务级验收：跑一次，判定「任务目标是否达成」。
//
// kind 决定语义，字段是扁平的，避免 v1 那种嵌套三层还带一堆未启用开关。
type Acceptance struct {
	Kind   string `json:"kind" yaml:"kind"` // poc | script | health
	RunIn  string `json:"run_in" yaml:"run_in"`
	Cmd    string `json:"cmd" yaml:"cmd"`
	Expect Expect `json:"expect" yaml:"expect"`
	// NegativeOnImage 可选：同一命令在这个镜像（修复版）上必须不触发。
	NegativeOnImage string `json:"negative_on_image,omitempty" yaml:"negative_on_image,omitempty"`
}

// Budget 是任务级预算。
type Budget struct {
	MaxWallClockSec int `json:"max_wall_clock_sec,omitempty" yaml:"max_wall_clock_sec,omitempty"`
	MaxCmdsPerStage int `json:"max_cmds_per_stage,omitempty" yaml:"max_cmds_per_stage,omitempty"`
}

// Probe 是一条机器可判定的检查。
type Probe struct {
	Cmd    string `json:"cmd" yaml:"cmd"`
	Expect Expect `json:"expect" yaml:"expect"`
	Soft   bool   `json:"soft,omitempty" yaml:"soft,omitempty"`
}

// Expect 是断言。用指针区分「没写」与「写了 0」。
//
// 只保留能直接从一次执行观测求值的断言；需要额外探测的条件
// （如文件是否存在）请写成 `test -f /path` 再看 exit_code。
type Expect struct {
	ExitCode      *int   `json:"exit_code,omitempty" yaml:"exit_code,omitempty"`
	StdoutMatches string `json:"stdout_matches,omitempty" yaml:"stdout_matches,omitempty"`
	StdoutEquals  string `json:"stdout_equals,omitempty" yaml:"stdout_equals,omitempty"`
	NotTriggered  *bool  `json:"not_triggered,omitempty" yaml:"not_triggered,omitempty"`
}

// IsEmpty 判断断言是否为空。
func (e Expect) IsEmpty() bool {
	return e.ExitCode == nil && e.StdoutMatches == "" && e.StdoutEquals == "" &&
		e.NotTriggered == nil
}

// MaterialFrom 从 pin.from 里取出物料名（若非 material 形式返回空串）。
func MaterialFrom(from string) string {
	const prefix = "material:"
	if strings.HasPrefix(from, prefix) {
		return strings.TrimSpace(strings.TrimPrefix(from, prefix))
	}
	return ""
}
