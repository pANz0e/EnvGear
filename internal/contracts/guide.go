// Package contracts 定义智能体之间传递的数据结构。
//
// 本包只有数据结构与纯函数校验，不依赖任何其他包，也不调用大模型。
// 采用「内存格式」：字段是值而非指针，缺省值由 Normalize 补齐，
// 因此这里的结构体既可以作为反序列化目标，也可以作为运行期对象。
package contracts

import "strings"

// SchemaVersion 是计划中间表示的版本号。
const SchemaVersion = "guide/v1"

// Plan 是规划器的完整输出（计划包）。
type Plan struct {
	PlanID         string       `json:"plan_id" yaml:"plan_id"`
	TaskID         string       `json:"task_id" yaml:"task_id"`
	Revision       int          `json:"revision" yaml:"revision"`
	Decision       string       `json:"decision" yaml:"decision"`
	DecisionReason string       `json:"decision_reason" yaml:"decision_reason"`
	Confidence     float64      `json:"confidence" yaml:"confidence"`
	Assumptions    []Assumption `json:"assumptions" yaml:"assumptions"`
	OpenQuestions  []string     `json:"open_questions" yaml:"open_questions"`
	Traceability   []Trace      `json:"traceability" yaml:"traceability"`
	ReconSummary   ReconSummary `json:"recon_summary" yaml:"recon_summary"`
	Guide          Guide        `json:"guide" yaml:"guide"`
}

// Assumption 是一条显式记录下来的假设。
type Assumption struct {
	ID        string `json:"id" yaml:"id"`
	Statement string `json:"statement" yaml:"statement"`
	Basis     string `json:"basis" yaml:"basis"`
	IfWrong   string `json:"if_wrong" yaml:"if_wrong"`
}

// Trace 是某个 stage 的设计理由。
type Trace struct {
	Stage string `json:"stage" yaml:"stage"`
	Why   string `json:"why" yaml:"why"`
}

// ReconSummary 是规划期侦察的统计，用于解释「计划建立在多少外部信息上」。
type ReconSummary struct {
	ToolCalls        int      `json:"tool_calls" yaml:"tool_calls"`
	MaterialsFetched int      `json:"materials_fetched" yaml:"materials_fetched"`
	SearchBackend    string   `json:"search_backend" yaml:"search_backend"`
	SearchQueries    int      `json:"search_queries" yaml:"search_queries"`
	URLsFetched      int      `json:"urls_fetched" yaml:"urls_fetched"`
	BlockedAddresses []string `json:"blocked_addresses" yaml:"blocked_addresses"`
	Degraded         bool     `json:"degraded" yaml:"degraded"`
}

// Guide 是环境构建计划中间表示。
type Guide struct {
	SchemaVersion string     `json:"schema_version" yaml:"schema_version"`
	Task          Task       `json:"task" yaml:"task"`
	Base          Base       `json:"base" yaml:"base"`
	Budget        Budget     `json:"budget" yaml:"budget"`
	Evidence      Evidence   `json:"evidence" yaml:"evidence"`
	Materials     []Material `json:"materials" yaml:"materials"`
	Network       Network    `json:"network" yaml:"network"`
	Targets       []Target   `json:"targets" yaml:"targets"`
	Links         []Link     `json:"links" yaml:"links"`
	Stages        []Stage    `json:"stages" yaml:"stages"`
	Oracle        Oracle     `json:"oracle" yaml:"oracle"`
	Cleanup       Cleanup    `json:"cleanup" yaml:"cleanup"`
	Export        Export     `json:"export" yaml:"export"`
}

// Task 描述这次任务是什么。
type Task struct {
	TaskID   string   `json:"task_id" yaml:"task_id"`
	Kind     string   `json:"kind" yaml:"kind"`
	Summary  string   `json:"summary" yaml:"summary"`
	RawInput string   `json:"raw_input" yaml:"raw_input"`
	Inputs   Inputs   `json:"inputs" yaml:"inputs"`
	Planning Planning `json:"planning" yaml:"planning"`
}

// Inputs 是结构化输入。
type Inputs struct {
	CVEID            string `json:"cve_id" yaml:"cve_id"`
	Component        string `json:"component" yaml:"component"`
	AffectedVersions string `json:"affected_versions" yaml:"affected_versions"`
	RepoURL          string `json:"repo_url" yaml:"repo_url"`
	Commit           string `json:"commit" yaml:"commit"`
	Language         string `json:"language" yaml:"language"`
	RunHint          string `json:"run_hint" yaml:"run_hint"`
}

// Planning 是规划自由度与约束。
type Planning struct {
	AllowAutofill      bool `json:"allow_autofill" yaml:"allow_autofill"`
	MaxStageCount      int  `json:"max_stage_count" yaml:"max_stage_count"`
	AllowNetworkEgress bool `json:"allow_network_egress" yaml:"allow_network_egress"`
}

// Base 是运行基座。
type Base struct {
	Provider      string        `json:"provider" yaml:"provider"`
	Arch          string        `json:"arch" yaml:"arch"`
	NetworkPolicy NetworkPolicy `json:"network_policy" yaml:"network_policy"`
}

// NetworkPolicy 是全局网络策略。
type NetworkPolicy struct {
	Egress string `json:"egress" yaml:"egress"`
}

// Budget 是收敛预算。
type Budget struct {
	MaxRounds       int `json:"max_rounds" yaml:"max_rounds"`
	MaxWallClockSec int `json:"max_wall_clock_sec" yaml:"max_wall_clock_sec"`
	MaxCmdsPerStage int `json:"max_cmds_per_stage" yaml:"max_cmds_per_stage"`
	MaxLLMCalls     int `json:"max_llm_calls" yaml:"max_llm_calls"`
	MaxReplans      int `json:"max_replans" yaml:"max_replans"`
	MaxPlanRetries  int `json:"max_plan_retries" yaml:"max_plan_retries"`
}

// Evidence 是证据采集策略。
type Evidence struct {
	StdoutTailLines  int    `json:"stdout_tail_lines" yaml:"stdout_tail_lines"`
	KeepFullLog      bool   `json:"keep_full_log" yaml:"keep_full_log"`
	CaptureArtifacts bool   `json:"capture_artifacts" yaml:"capture_artifacts"`
	Dir              string `json:"dir" yaml:"dir"`
}

// Material 是规划期取得的物料。
//
// 两个路径必须分清：
//   - StagingPath：宿主机暂存区位置，只有控制面读
//   - Expose[].To：容器内挂载路径，执行智能体与探针只认这个
type Material struct {
	Name        string   `json:"name" yaml:"name"`
	Kind        string   `json:"kind" yaml:"kind"`
	StagingPath string   `json:"staging_path" yaml:"staging_path"`
	SHA256      string   `json:"sha256" yaml:"sha256"`
	SizeBytes   int64    `json:"size_bytes" yaml:"size_bytes"`
	Origin      Origin   `json:"origin" yaml:"origin"`
	Expose      []Expose `json:"expose" yaml:"expose"`
	Verify      []Probe  `json:"verify" yaml:"verify"`
}

// Origin 是物料来源，仅供审计与溯源。
type Origin struct {
	URL       string `json:"url" yaml:"url"`
	Ref       string `json:"ref" yaml:"ref"`
	Tool      string `json:"tool" yaml:"tool"`
	FetchedAt string `json:"fetched_at" yaml:"fetched_at"`
}

// Expose 是把物料挂给某个容器。
type Expose struct {
	Target string `json:"target" yaml:"target"`
	To     string `json:"to" yaml:"to"`
	Mode   string `json:"mode" yaml:"mode"`
}

// Network 是拓扑声明。
type Network struct {
	Mode         string `json:"mode" yaml:"mode"`
	Name         string `json:"name" yaml:"name"`
	InternalOnly bool   `json:"internal_only" yaml:"internal_only"`
	Publish      []Port `json:"publish" yaml:"publish"`
}

// Port 是一个端口声明。
type Port struct {
	Target        string `json:"target" yaml:"target"`
	HostPort      int    `json:"host_port" yaml:"host_port"`
	ContainerPort int    `json:"container_port" yaml:"container_port"`
	Port          int    `json:"port,omitempty" yaml:"port,omitempty"`
	Protocol      string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
}

// Target 是一个容器。
type Target struct {
	Name       string            `json:"name" yaml:"name"`
	Role       string            `json:"role" yaml:"role"`
	Image      string            `json:"image" yaml:"image"`
	Command    []string          `json:"command" yaml:"command"`
	Workdir    string            `json:"workdir" yaml:"workdir"`
	Resources  Resources         `json:"resources" yaml:"resources"`
	Ports      []Port            `json:"ports" yaml:"ports"`
	Env        map[string]string `json:"env" yaml:"env"`
	DependsOn  []string          `json:"depends_on" yaml:"depends_on"`
	ReadyProbe Probe             `json:"ready_probe" yaml:"ready_probe"`
}

// Resources 是资源配额。
type Resources struct {
	CPUs   int    `json:"cpus" yaml:"cpus"`
	Memory string `json:"memory" yaml:"memory"`
}

// Link 是容器间通信的语义声明。
type Link struct {
	From     string `json:"from" yaml:"from"`
	To       string `json:"to" yaml:"to"`
	Protocol string `json:"protocol" yaml:"protocol"`
	Port     int    `json:"port" yaml:"port"`
	Alias    string `json:"alias" yaml:"alias"`
}

// Stage 是一个可验证里程碑。
type Stage struct {
	ID            string     `json:"id" yaml:"id"`
	Target        string     `json:"target" yaml:"target"`
	Depends       []string   `json:"depends" yaml:"depends"`
	Goal          string     `json:"goal" yaml:"goal"`
	VersionPin    VersionPin `json:"version_pin" yaml:"version_pin"`
	Precondition  []Probe    `json:"precondition" yaml:"precondition"`
	Action        Action     `json:"action" yaml:"action"`
	ExpectedPhase string     `json:"expected_phase" yaml:"expected_phase"`
	Probe         []Probe    `json:"probe" yaml:"probe"`
	Artifacts     []string   `json:"artifacts" yaml:"artifacts"`
	InspectHints  []string   `json:"inspect_hints" yaml:"inspect_hints"`
	MaxRounds     int        `json:"max_rounds" yaml:"max_rounds"`
}

// VersionPin 把版本钉死。
type VersionPin struct {
	Package string `json:"package" yaml:"package"`
	Version string `json:"version" yaml:"version"`
	// Source 取值约定："material:<物料名>" 或 "apt:..." / "pypi" / "npm" / "go"
	Source string `json:"source" yaml:"source"`
	Verify Probe  `json:"verify" yaml:"verify"`
}

// Action 是给执行智能体的方向说明（不是命令）。
type Action struct {
	Hint        string   `json:"hint" yaml:"hint"`
	Constraints []string `json:"constraints" yaml:"constraints"`
	TimeoutSec  int      `json:"timeout_sec" yaml:"timeout_sec"`
}

// Probe 是一条机器可判定的检查。
type Probe struct {
	Cmd    string `json:"cmd" yaml:"cmd"`
	Expect Expect `json:"expect" yaml:"expect"`
	Soft   bool   `json:"soft" yaml:"soft"`
}

// Expect 是断言。用指针区分「没写」与「写了 0」。
//
// 只保留三种能直接从「一次执行的观测」求值的断言：
// exit_code、stdout_matches、stdout_equals。
// 「文件是否存在」这类需要额外探测的条件请直接写成 cmd: test -f /path，
// 不要为断言类型引入第二套执行机制。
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

// Oracle 是任务级验收。
type Oracle struct {
	Type               string        `json:"type" yaml:"type"`
	Ref                string        `json:"ref" yaml:"ref"`
	Fetch              OracleFetch   `json:"fetch" yaml:"fetch"`
	Runner             OracleRunner  `json:"runner" yaml:"runner"`
	Expect             Expect        `json:"expect" yaml:"expect"`
	NegativeCheck      NegativeCheck `json:"negative_check" yaml:"negative_check"`
	InconclusivePolicy string        `json:"inconclusive_policy" yaml:"inconclusive_policy"`
}

// OracleFetch 说明验收物料从哪里来。
type OracleFetch struct {
	Strategy string `json:"strategy" yaml:"strategy"`
	Detail   string `json:"detail" yaml:"detail"`
}

// OracleRunner 说明在哪里执行验收。
type OracleRunner struct {
	Target     string `json:"target" yaml:"target"`
	Cmd        string `json:"cmd" yaml:"cmd"`
	TimeoutSec int    `json:"timeout_sec" yaml:"timeout_sec"`
}

// NegativeCheck 是差分验证开关（本版本不启用）。
type NegativeCheck struct {
	Enabled            bool   `json:"enabled" yaml:"enabled"`
	TargetImage        string `json:"target_image" yaml:"target_image"`
	ExpectNotTriggered bool   `json:"expect_not_triggered" yaml:"expect_not_triggered"`
}

// Cleanup 是回收策略。
//
// SnapshotAfterStage 用指针：nil 表示「计划没意见，按运行侧配置走」，
// 显式 true/false 才覆盖配置。值类型无法区分这两者。
type Cleanup struct {
	OnSuccess          string `json:"on_success" yaml:"on_success"`
	OnFailure          string `json:"on_failure" yaml:"on_failure"`
	SnapshotAfterStage *bool  `json:"snapshot_after_stage,omitempty" yaml:"snapshot_after_stage,omitempty"`
	SnapshotKeep       int    `json:"snapshot_keep" yaml:"snapshot_keep"`
}

// Export 是交付物导出。
type Export struct {
	Targets     []string `json:"targets" yaml:"targets"`
	RecipeCache bool     `json:"recipe_cache" yaml:"recipe_cache"`
}

// SourceMaterial 从 version_pin.source 里取出物料名（若非 material 形式返回空串）。
func SourceMaterial(source string) string {
	const prefix = "material:"
	if strings.HasPrefix(source, prefix) {
		return strings.TrimSpace(strings.TrimPrefix(source, prefix))
	}
	return ""
}
