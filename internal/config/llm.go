// Package config 负责加载运行侧配置（模型服务商、角色绑定、工具参数）。
//
// 注意：这里加载的**不是**环境构建计划（计划由 internal/contracts 定义）。
// 运行侧配置与计划严格分开，避免「模型换了导致历史计划不可解释」。
package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// File 是 llm-config.yaml 的根结构。
type File struct {
	SchemaVersion string                `yaml:"schema_version"`
	Paths         PathsConfig           `yaml:"paths"`
	Providers     []Provider            `yaml:"providers"`
	Roles         map[string]RoleConfig `yaml:"roles"`
	Agent         AgentConfig           `yaml:"agent"`
	Planner       PlannerConfig         `yaml:"planner"`
	Scheduler     SchedulerConfig       `yaml:"scheduler"`
	Competition   CompetitionConfig     `yaml:"competition"`
	Tools         ToolsConfig           `yaml:"tools"`
	Logging       LoggingConfig         `yaml:"logging"`
}

// PlannerConfig 是规划器的计划层预算。
//
// 步数/墙钟来自 roles.planner.max_steps 与 agent.max_wall_clock_sec；
// 这里只放「计划产物本身的规模」：检查点数量、每条阶段命令预算、验证实验次数。
type PlannerConfig struct {
	MaxStages                int `yaml:"max_stages"`
	MaxSteps                 int `yaml:"max_steps"`
	MaxWallClockSec          int `yaml:"max_wall_clock_sec"`
	MaxValidationExperiments int `yaml:"max_validation_experiments"`
	MaxCmdsPerStage          int `yaml:"max_cmds_per_stage"`
}

// MaxStepsValue 返回规划器步数上限：未填时用 fallback，硬上限 30。
func (p PlannerConfig) MaxStepsValue(fallback int) int {
	v := p.MaxSteps
	if v <= 0 {
		v = fallback
	}
	if v <= 0 || v > 30 {
		return 30
	}
	return v
}

// MaxWallClockValue 返回规划器墙钟上限：未填时用 fallback，硬上限 6 分钟。
func (p PlannerConfig) MaxWallClockValue(fallbackSec int) time.Duration {
	sec := p.MaxWallClockSec
	if sec <= 0 {
		sec = fallbackSec
	}
	if sec <= 0 || sec > 360 {
		sec = 360
	}
	return time.Duration(sec) * time.Second
}

// MaxStagesValue 返回检查点上限（默认 8；硬上限 8，避免计划膨胀）。
func (p PlannerConfig) MaxStagesValue() int {
	if p.MaxStages <= 0 || p.MaxStages > 8 {
		return 8
	}
	return p.MaxStages
}

// MaxValidationExperimentsValue 返回规划期允许的验证性实验次数（默认 2，上限 5）。
func (p PlannerConfig) MaxValidationExperimentsValue() int {
	if p.MaxValidationExperiments <= 0 {
		return 2
	}
	if p.MaxValidationExperiments > 5 {
		return 5
	}
	return p.MaxValidationExperiments
}

// MaxCmdsPerStageValue 返回计划里每个检查点的命令预算（默认 80，上限 200）。
func (p PlannerConfig) MaxCmdsPerStageValue() int {
	if p.MaxCmdsPerStage <= 0 {
		return 80
	}
	if p.MaxCmdsPerStage > 200 {
		return 200
	}
	return p.MaxCmdsPerStage
}

// SchedulerConfig 控制「谁来调度」。
//
// llm 模式用一个长会话智能体贯穿整个任务生命周期：它自己决定什么时候规划、
// 准备、执行、验证、导出，并在最后确认交付物。pipeline 模式保留原来的固定流水线，
// 用于离线调试与没有模型可用时的降级。
type SchedulerConfig struct {
	// Mode: pipeline（默认）| supervised | llm
	Mode string `yaml:"mode"`
	// MaxWallClockSec 是整个调度会话的墙钟预算（秒）。0 表示按计划预算放宽。
	MaxWallClockSec int `yaml:"max_wall_clock_sec"`
	// RequireExportVerify 为 true 时，调度器不允许在没有通过导出验证时宣称成功。
	RequireExportVerify *bool `yaml:"require_export_verify"`
	// SupervisorMaxSteps 是「阶段失败修复会话」的步数上限（默认 8）。
	SupervisorMaxSteps int `yaml:"supervisor_max_steps"`
	// SupervisorWallClockSec 是修复会话的墙钟上限（默认 1800 秒）。
	// 它要覆盖被重跑的阶段本身（execute 可能十几分钟），不能按普通 agent 的 5 分钟算。
	SupervisorWallClockSec int `yaml:"supervisor_wall_clock_sec"`
	// SupervisorMaxSessions 是单个任务最多触发几次失败修复（默认 2）。
	SupervisorMaxSessions int `yaml:"supervisor_max_sessions"`
}

// SchedulerMode 返回调度模式（默认 pipeline）。
//
//   - pipeline：DAG 由代码按拓扑序推进，planner/worker/verifier/exporter 仍然是
//     独立 agent，但没有额外的 LLM 调度会话；
//   - supervised：同样是代码按顺序推进，但某个阶段失败时把该阶段交给一个短会话
//     的 LLM 修复者（可用阶段工具重试/重规划），修好后继续流水线；
//   - llm：完整的 LLM 长会话调度器，保留给需要观察/调试的场景。
func (s SchedulerConfig) SchedulerMode() string {
	switch strings.ToLower(strings.TrimSpace(s.Mode)) {
	case "llm":
		return "llm"
	case "supervised", "supervise":
		return "supervised"
	default:
		return "pipeline"
	}
}

// RequireExportVerified 返回是否要求导出验证通过（默认 true）。
func (s SchedulerConfig) RequireExportVerified() bool {
	if s.RequireExportVerify == nil {
		return true
	}
	return *s.RequireExportVerify
}

// SupervisorStepsValue 返回修复会话的步数上限（默认 8）。
func (s SchedulerConfig) SupervisorStepsValue() int {
	if s.SupervisorMaxSteps <= 0 {
		return 8
	}
	return s.SupervisorMaxSteps
}

// SupervisorWallClock 返回修复会话的墙钟上限（默认 30 分钟）。
func (s SchedulerConfig) SupervisorWallClock() time.Duration {
	if s.SupervisorWallClockSec <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(s.SupervisorWallClockSec) * time.Second
}

// SupervisorSessionsValue 返回单任务最多触发几次失败修复（默认 2）。
func (s SchedulerConfig) SupervisorSessionsValue() int {
	if s.SupervisorMaxSessions <= 0 {
		return 2
	}
	return s.SupervisorMaxSessions
}

// CompetitionConfig 是「比赛交付」相关配置。
type CompetitionConfig struct {
	// Enabled 为 true 时按比赛要求打包 answer.zip（单容器、增量 Dockerfile）。
	// 用指针区分「没写」与「显式关闭」：本仓库面向比赛，没写时默认开启。
	Enabled *bool `yaml:"enabled"`
	// TaskID 可选：交付目录名（例如 task-0103）。留空时用计划里的任务标识。
	TaskID string `yaml:"task_id"`
	// AnswerDir 是打包目录名（默认 answer）。
	AnswerDir string `yaml:"answer_dir"`
	// TaskPrefix 是题解目录名前缀（默认 task-）。
	TaskPrefix string `yaml:"task_prefix"`
	// Zip 为 true 时额外生成 answer.zip（默认 true）。
	Zip *bool `yaml:"zip"`
}

// AnswerDirValue 返回打包目录名。
func (c CompetitionConfig) AnswerDirValue() string {
	if strings.TrimSpace(c.AnswerDir) != "" {
		return c.AnswerDir
	}
	return "answer"
}

// EnabledValue 返回是否启用比赛打包（未配置时默认开启）。
func (c CompetitionConfig) EnabledValue() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// TaskPrefixValue 返回题解目录名前缀。
func (c CompetitionConfig) TaskPrefixValue() string {
	if strings.TrimSpace(c.TaskPrefix) != "" {
		return c.TaskPrefix
	}
	return "task-"
}

// ZipEnabled 返回是否生成 answer.zip（默认 true）。
func (c CompetitionConfig) ZipEnabled() bool {
	if c.Zip == nil {
		return true
	}
	return *c.Zip
}

// PathsConfig 是产物与日志的落盘位置。
//
// 这些路径**由运行侧决定，计划（plan.yaml）不该管**：
// planner 不知道宿主机文件系统长什么样，让它指定日志目录只会产生无效路径。
// 每个任务在 OutputDir 下有一个固定结构的子目录（planner/ workers/ evidence/ llm/）。
type PathsConfig struct {
	// OutputDir 是任务产物根目录；命令行 --out 可覆盖。
	OutputDir string `yaml:"output_dir"`
}

// LoggingConfig 是日志配置。
type LoggingConfig struct {
	LLMCalls LLMCallLogConfig `yaml:"llm_calls"`
	// WorkerCmdLogs 控制 worker 每条命令的完整 stdout/stderr 落盘策略：
	//   full     —— 全部保留（旧行为）
	//   failures —— 只保留失败/超时命令的完整输出（默认，文件数大幅减少）
	//   off      —— 全都不落盘，只保留工具返回的摘要
	WorkerCmdLogs string `yaml:"worker_cmd_logs"`
	// MaxCmdOutputBytes 是单条命令 stdout/stderr 文件的截断上限（默认 1 MiB，显式 0 = 不限制）。
	// 超出时保留头尾并写入截断标记。
	MaxCmdOutputBytes *int64 `yaml:"max_cmd_output_bytes"`
	// PlannerTranscript 为 false 时不写 planner/transcript.json 与 raw.txt。
	PlannerTranscript *bool `yaml:"planner_transcript"`
	// WorkerTranscripts 为 false 时不写 workers/*/transcript.json。
	WorkerTranscripts *bool `yaml:"worker_transcripts"`
	// Evidence 为 false 时不写逐条探针的 stdout/stderr/result.json。
	Evidence *bool `yaml:"evidence"`
	// SchedulerContext 为 false 时不写 scheduler/context.jsonl 与 last_context.json。
	SchedulerContext *bool `yaml:"scheduler_context"`
	// SupervisorArtifacts 为 false 时不写 supervisor/ 下的会话产物。
	SupervisorArtifacts *bool `yaml:"supervisor_artifacts"`
}

// WorkerCmdLogsValue 返回命令日志策略（默认 failures）。
func (c LoggingConfig) WorkerCmdLogsValue() string {
	switch strings.ToLower(strings.TrimSpace(c.WorkerCmdLogs)) {
	case "full":
		return "full"
	case "off", "none":
		return "off"
	default:
		return "failures"
	}
}

// MaxCmdBytesValue 返回单条命令日志上限（默认 1 MiB；显式 0 表示不限制）。
func (c LoggingConfig) MaxCmdBytesValue() int64 {
	if c.MaxCmdOutputBytes == nil {
		return 1 << 20
	}
	return *c.MaxCmdOutputBytes
}

// KeepPlannerTranscript 返回是否保留规划器会话（默认保留）。
func (c LoggingConfig) KeepPlannerTranscript() bool {
	if c.PlannerTranscript == nil {
		return true
	}
	return *c.PlannerTranscript
}

// KeepWorkerTranscripts 返回是否保留 worker 会话（默认保留）。
func (c LoggingConfig) KeepWorkerTranscripts() bool {
	if c.WorkerTranscripts == nil {
		return true
	}
	return *c.WorkerTranscripts
}

// KeepEvidence 返回是否保留逐条探针证据（默认保留）。
func (c LoggingConfig) KeepEvidence() bool {
	if c.Evidence == nil {
		return true
	}
	return *c.Evidence
}

// KeepSchedulerContext 返回是否保留调度器上下文快照（默认保留）。
func (c LoggingConfig) KeepSchedulerContext() bool {
	if c.SchedulerContext == nil {
		return true
	}
	return *c.SchedulerContext
}

// KeepSupervisorArtifacts 返回是否保留修复会话产物（默认保留）。
func (c LoggingConfig) KeepSupervisorArtifacts() bool {
	if c.SupervisorArtifacts == nil {
		return true
	}
	return *c.SupervisorArtifacts
}

// LLMCallLogConfig 是「每次模型调用都落盘」的开关与参数。
//
// Enabled 用指针是为了区分「没写」与「写了 false」：没写时默认开启。
type LLMCallLogConfig struct {
	Enabled *bool `yaml:"enabled"`
	// Dir 为空时落在「产出目录/llm」下，跟随任务。
	Dir string `yaml:"dir"`
	// FullRequest 为 true 时额外保存完整上下文（体积会大很多）。
	FullRequest bool `yaml:"full_request"`
	// MaxLineBytes 是单行上限，超限会裁剪消息体并标注。
	MaxLineBytes int `yaml:"max_line_bytes"`
	// MaxFileMB 是单个日志文件的轮转阈值。
	MaxFileMB int `yaml:"max_file_mb"`
	// Redact 把疑似密钥的字符串掩码，默认开启。
	Redact *bool `yaml:"redact"`
}

// IsEnabled 返回日志是否启用（未配置时默认启用）。
func (c LLMCallLogConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// IsRedact 返回是否脱敏（未配置时默认开启）。
func (c LLMCallLogConfig) IsRedact() bool {
	if c.Redact == nil {
		return true
	}
	return *c.Redact
}

// Provider 描述一个模型服务商。
type Provider struct {
	Name      string       `yaml:"name"`
	Kind      string       `yaml:"kind"`
	BaseURL   string       `yaml:"base_url"`
	APIKey    string       `yaml:"api_key"`
	APIKeyEnv string       `yaml:"api_key_env"`
	Model     string       `yaml:"model"`
	TimeoutS  int          `yaml:"timeout_sec"`
	Caps      Capabilities `yaml:"capabilities"`
	// ContextWindowTokens 是该模型的上下文窗口（token）。
	// 用于推算压缩阈值：不填时按 128k 处理。
	ContextWindowTokens int `yaml:"context_window_tokens"`
}

// Capabilities 是服务商能力声明。
type Capabilities struct {
	WebSearch       WebSearchCap `yaml:"web_search"`
	FunctionCalling bool         `yaml:"function_calling"`
	LongContext     bool         `yaml:"long_context"`
}

// WebSearchCap 描述服务商的检索能力。
//
// 这里只表达一件事：服务商能否在**对话内**自行检索（即服务端工具）。
// 「服务商提供的检索接口」（例如 DeepSeek 的 /v1/tools/search）不在这里表达——
// 那是我们这侧发起的普通 HTTP 调用，由 tools.retrieval.provider 配置。
// 两者的优先级在 scheduler.buildRetrievalBackends 里统一决定：
// 服务端工具 → 检索接口 → 自建后端。
type WebSearchCap struct {
	ServerTool         bool `yaml:"server_tool"`
	MaxResults         int  `yaml:"max_results_per_query"`
	ReturnsPageContent bool `yaml:"returns_page_content"`
}

// RoleConfig 是某个角色（planner/worker/analyzer）的运行配置。
type RoleConfig struct {
	Provider              string `yaml:"provider"`
	Model                 string `yaml:"model"`
	AllowNativeWebSearch  bool   `yaml:"allow_native_web_search"`
	AllowBuiltinWebSearch bool   `yaml:"allow_builtin_web_search"`
	MaxSteps              int    `yaml:"max_steps"`
	MaxContextChars       int    `yaml:"max_context_chars"`
}

// AgentConfig 是智能体基类的默认参数。
type AgentConfig struct {
	MaxSteps          int      `yaml:"max_steps"`
	MaxContextChars   int      `yaml:"max_context_chars"`
	KeepRecentMsgs    int      `yaml:"keep_recent_messages"`
	MaxRetries        *int     `yaml:"max_retries"`
	ToolTimeoutS      int      `yaml:"tool_timeout_sec"`
	ToolOutputMaxChar int      `yaml:"tool_output_max_chars"`
	ParallelToolCalls *bool    `yaml:"parallel_tool_calls"`
	Temperature       *float64 `yaml:"temperature"`
	// MaxWallClockS 是单次会话的墙钟预算（秒），超时后强制收尾。
	MaxWallClockS int `yaml:"max_wall_clock_sec"`
}

// RetriesValue 返回重试次数（未配置时默认 3）。
// 显式写 0 表示不重试，用指针才能区分「没写」与「写了 0」。
func (a AgentConfig) RetriesValue() int {
	if a.MaxRetries == nil {
		return 3
	}
	return *a.MaxRetries
}

// ParallelEnabled 返回是否并行执行同一轮的多个工具调用（未配置时默认开启）。
//
// 用指针是为了尊重显式写的 false：值类型无法区分「没写」与「写了 false」。
func (a AgentConfig) ParallelEnabled() bool {
	if a.ParallelToolCalls == nil {
		return true
	}
	return *a.ParallelToolCalls
}

// TemperatureValue 返回采样温度（未配置时默认 0.2）。
// 同样用指针，才能让显式写 0（确定性输出）生效。
func (a AgentConfig) TemperatureValue() float64 {
	if a.Temperature == nil {
		return 0.2
	}
	return *a.Temperature
}

// ToolsConfig 是工具层参数。
type ToolsConfig struct {
	AllowShellTools bool             `yaml:"allow_shell_tools"`
	Runtime         RuntimeCfg       `yaml:"runtime"`
	Retrieval       RetrievalConfig  `yaml:"retrieval"`
	WebSearch       WebSearchToolCfg `yaml:"web_search"`
	WebFetch        WebFetchCfg      `yaml:"web_fetch"`
	Download        DownloadCfg      `yaml:"download"`
	GitClone        GitCloneCfg      `yaml:"git_clone"`
	Shell           ShellToolCfg     `yaml:"shell"`
	FS              FSCfg            `yaml:"fs"`
}

// RuntimeCfg 是「执行期」参数：容器内 shell、探针、并发与修复轮次。
//
// 与 tools.shell 的区别：tools.shell 是规划期跑在宿主机上的兜底工具；
// 这里的参数是 worker 在容器内执行命令、以及内核跑 stage 探针时用的。
type RuntimeCfg struct {
	// ShellTimeoutSec 是 worker 在容器内一条命令的超时（构建可能很久）。
	ShellTimeoutSec int `yaml:"shell_timeout_sec"`
	// ShellSummaryBytes 是回给 worker 的命令输出摘要上限（完整输出仍会落盘）。
	ShellSummaryBytes int `yaml:"shell_summary_bytes"`
	// ProbeTimeoutSec 是单条 stage 探针的超时。探针应当很快，不该和构建共用超时。
	ProbeTimeoutSec int `yaml:"probe_timeout_sec"`
	// MaxParallelWorkers 是同时执行的容器数上限。
	MaxParallelWorkers int `yaml:"max_parallel_workers"`
	// StageMaxRounds 是单个 stage 允许的修复轮次上限（失败后重试的次数）。
	StageMaxRounds int `yaml:"stage_max_rounds"`
	// MaxReplans 是任务内允许的局部重规划次数上限（0 表示禁止重规划）。
	MaxReplans int `yaml:"max_replans"`
	// SnapshotAfterStage 为 true 时每个 stage 成功后 docker commit 一次。
	SnapshotAfterStage *bool `yaml:"snapshot_after_stage"`
	// SnapshotKeep 是每个容器最多保留的回滚快照数（默认 1）。
	//
	// 每成功一个 stage 就产生一个新快照；超过这个数量时，最旧的快照会被删除。
	// 设为 0 表示不限制（不推荐：大赛环境下长任务会积累几十个镜像）。
	SnapshotKeep int `yaml:"snapshot_keep"`
	// CleanupSnapshotsOnSuccess 为 true 时，任务成功交付后删除全部回滚快照。
	CleanupSnapshotsOnSuccess *bool `yaml:"cleanup_snapshots_on_success"`
	// RollbackOnRetry 为 true 时，某个 stage 重试前先回滚到最近一次成功快照。
	// 这样重试是「从干净状态重来」，而不是在脏环境上叠加。
	RollbackOnRetry *bool `yaml:"rollback_on_retry"`
	// Cleanup 取 keep（默认）或 remove：任务结束后是否回收容器与快照镜像。
	Cleanup string `yaml:"cleanup"`

	// ReadyTimeoutSec 是等待容器就绪的上限（秒）。
	// 就绪是「等出来的」：postgres 首次启动要 initdb，服务 Up 的瞬间还没监听。
	ReadyTimeoutSec int `yaml:"ready_timeout_sec"`
	// ResourceBudgetRatio 是「一轮任务的容器资源总量」占宿主可用量的比例上限。
	//
	// 计划里的 cpus/memory 是 planner 按经验写的，它并不知道跑在哪台机器上；
	// 超配会被内核直接 OOM 掉。这个比例把总量封在宿主的一个安全区间内（默认 0.4）。
	ResourceBudgetRatio float64 `yaml:"resource_budget_ratio"`
	// ImageMirror 是镜像加速器前缀（例如 docker.m.daocloud.io）。
	// 拉取顺序固定为：本地 → 官方 → 加速器；留空则只试本地与官方。
	ImageMirror string `yaml:"image_mirror"`
	// ImagePullTimeoutSec 是**单次镜像拉取**的上限（秒，默认 900）。
	//
	// 为什么必须有：docker pull 在 registry 不通时不会自己超时，而是长时间挂住
	// （实测某次 prepare 卡了 15 分钟以上、一个字节都没下）。没有上限时整个任务
	// 就停在那里，日志只有一行「使用官方 docker 资产启动」，看不出在等什么。
	// 超时后按既有顺序继续试加速器，把「等不到」变成一条明确错误。
	ImagePullTimeoutSec int `yaml:"image_pull_timeout_sec"`
	// VerifyDiagnosis 为 true 时，任务级验收未通过会额外调一次 LLM 写归因说明。
	// 它只影响报告，不改变四态判定。
	VerifyDiagnosis *bool `yaml:"verify_diagnosis"`
}

// RollbackEnabled 返回是否在重试前回滚（未配置时默认开启）。

// ImagePullTimeout 返回单次镜像拉取的上限（默认 900 秒，至少 60 秒）。
func (r RuntimeCfg) ImagePullTimeout() time.Duration {
	sec := r.ImagePullTimeoutSec
	if sec < 60 {
		sec = 900
	}
	return time.Duration(sec) * time.Second
}

// ReadyTimeout 返回等待容器就绪的上限（默认 120 秒，至少 10 秒）。
func (r RuntimeCfg) ReadyTimeout() time.Duration {
	sec := r.ReadyTimeoutSec
	if sec < 10 {
		sec = 120
	}
	return time.Duration(sec) * time.Second
}

// ResourceBudgetRatioValue 返回资源预算比例（默认 0.4，合法范围 0.1~1）。
//
// 计划里的 cpus/memory 是 planner 按经验写的，它并不知道跑在哪台机器上；
// 超配会被内核直接 OOM。这个比例把「一整轮任务」的总量封在宿主的安全区间内。
func (r RuntimeCfg) ResourceBudgetRatioValue() float64 {
	if r.ResourceBudgetRatio >= 0.1 && r.ResourceBudgetRatio <= 1 {
		return r.ResourceBudgetRatio
	}
	return 0.4
}
func (r RuntimeCfg) RollbackEnabled() bool {
	if r.RollbackOnRetry == nil {
		return true
	}
	return *r.RollbackOnRetry
}

// CleanupEnabled 返回任务结束后是否回收容器与快照镜像。
//
// 这是运维决定，不由 planner 写进计划里。
func (r RuntimeCfg) CleanupEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(r.Cleanup), "remove")
}

// VerifyDiagnosisEnabled 返回验收未通过时是否让模型写一段归因说明（默认开启）。
func (r RuntimeCfg) VerifyDiagnosisEnabled() bool {
	if r.VerifyDiagnosis == nil {
		return true
	}
	return *r.VerifyDiagnosis
}

// SnapshotEnabled 返回是否在 stage 成功后拍快照（未配置时默认开启）。
func (r RuntimeCfg) SnapshotEnabled() bool {
	if r.SnapshotAfterStage == nil {
		return true
	}
	return *r.SnapshotAfterStage
}

// SnapshotKeepValue 返回每个容器保留的快照数（默认 1）。
//
// 语义是「滚动保留」：每产生一个新快照，超出 keep 的最旧快照会被删除。
// 1 表示只保留最新一个回滚点——这正好满足「产生第二个备份时清理第一个」。
func (r RuntimeCfg) SnapshotKeepValue() int {
	if r.SnapshotKeep <= 0 {
		return 1
	}
	return r.SnapshotKeep
}

// CleanupSnapshotsOnSuccessEnabled 返回任务成功后是否删除全部快照（默认开启）。
func (r RuntimeCfg) CleanupSnapshotsOnSuccessEnabled() bool {
	if r.CleanupSnapshotsOnSuccess == nil {
		return true
	}
	return *r.CleanupSnapshotsOnSuccess
}

// ShellToolCfg 是兜底 shell 工具的配置。
//
// 它是「专用工具覆盖不到时的兜底」：工作目录被限制在项目根内，
// 破坏性命令会被拦截，子进程拿不到任何 API 密钥。
type ShellToolCfg struct {
	Enabled        bool `yaml:"enabled"`
	TimeoutSec     int  `yaml:"timeout_sec"`
	MaxOutputBytes int  `yaml:"max_output_bytes"`
	// PreferBash 在 Windows 上改用 bash。默认用 PowerShell：
	// 本机 bash 常指向 WSL，工作目录会变成 /mnt/…，与项目根不一致。
	PreferBash bool `yaml:"prefer_bash"`
}

// RetrievalConfig 指向一个模型服务商的检索接口（Search / Fetch）。
//
// 这是「在我们这侧执行的函数工具」：模型通过 function calling 决定何时检索，
// 我们的代码发一次 HTTP 拿到结构化结果再回灌。
// 与「联网工具（服务端工具，由服务商在服务端执行）」是两条不同的路径。
type RetrievalConfig struct {
	// Provider 是 providers 里的名字；为空表示不使用服务商检索接口。
	Provider string `yaml:"provider"`
	// Kind 是检索后端种类：deepseek | responses | auto | none。
	//
	//   deepseek   → /v1/tools/search + /v1/tools/fetch（DeepSeek 官方）
	//   responses  → OpenAI Responses 内置工具（百炼的 web_search / web_extractor）
	//   auto/空    → 按 provider 名与 base_url 推断（历史配置默认落在 deepseek）
	//
	// 换服务商时只改这一行，不用改代码。
	Kind string `yaml:"kind"`
	// Model 是检索时使用的模型名（responses 形状必须给：内置工具绑定在模型上）。
	// 为空时取 provider 的 model。
	Model string `yaml:"model"`
	// SearchCount 是每次检索请求的返回条数。
	SearchCount int `yaml:"search_count"`
	// SearchNeedContent 让服务端在结果里附带网页正文。默认关闭：
	// 正文交给 web_fetch 按需取，避免一次检索把上下文撑爆。
	SearchNeedContent bool `yaml:"search_need_content"`
	// UseForFetch 为 true 时 web_fetch 优先用服务商抓取，失败回退本地抓取。
	UseForFetch *bool `yaml:"use_for_fetch"`
}

// FetchEnabled 返回是否把网页抓取也交给服务商（未配置时默认开启）。
func (c RetrievalConfig) FetchEnabled() bool {
	if c.UseForFetch == nil {
		return true
	}
	return *c.UseForFetch
}

// WebSearchToolCfg 是检索工具的配置。
type WebSearchToolCfg struct {
	// BuiltinBackend: searxng | duckduckgo | none
	BuiltinBackend string `yaml:"builtin_backend"`
	BaseURL        string `yaml:"base_url"`
	MaxResults     int    `yaml:"max_results"`
	TimeoutS       int    `yaml:"timeout_sec"`
}

// WebFetchCfg 是网页抓取参数。
type WebFetchCfg struct {
	MaxBytes      int64  `yaml:"max_bytes"`
	TimeoutS      int    `yaml:"timeout_sec"`
	MaxRedirects  int    `yaml:"max_redirects"`
	UserAgent     string `yaml:"user_agent"`
	DenyPrivate   *bool  `yaml:"deny_private_addresses"`
	MaxTotalBytes int64  `yaml:"max_total_bytes"`
}

// DenyPrivateEnabled 返回是否拒绝内网/回环地址（未配置时默认开启）。
//
// 安全开关默认必须是开：漏配时宁可抓不到内网页面，也不能把内网地址发出去。
func (w WebFetchCfg) DenyPrivateEnabled() bool {
	if w.DenyPrivate == nil {
		return true
	}
	return *w.DenyPrivate
}

// DownloadCfg 是制品下载参数。
type DownloadCfg struct {
	MaxBytes       int64 `yaml:"max_bytes"`
	TimeoutS       int   `yaml:"timeout_sec"`
	SHA256Required bool  `yaml:"sha256_required"`
}

// GitCloneCfg 是仓库克隆参数。
type GitCloneCfg struct {
	Depth     int `yaml:"depth"`
	TimeoutS  int `yaml:"timeout_sec"`
	MaxRepoMB int `yaml:"max_repo_mb"`
}

// FSCfg 是文件系统工具参数。
type FSCfg struct {
	GrepMaxHits  int `yaml:"grep_max_hits"`
	GrepMaxFileM int `yaml:"grep_max_file_mb"`
	ReadMaxBytes int `yaml:"read_max_bytes"`
	ListMaxItems int `yaml:"list_max_items"`
}

// Load 从磁盘读取并校验配置文件。
func Load(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}
	var f File
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	f.applyDefaults()
	if err := f.validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *File) applyDefaults() {
	if f.Agent.MaxSteps <= 0 {
		f.Agent.MaxSteps = 40
	}
	if f.Agent.MaxContextChars <= 0 {
		// 0 表示「按模型上下文窗口自动计算」，见 ContextCharsFor。这里不再给固定值，
		// 否则换到 1M 窗口的模型时仍会按很小的阈值压缩。
		f.Agent.MaxContextChars = 0
	}
	if f.Agent.KeepRecentMsgs <= 0 {
		f.Agent.KeepRecentMsgs = 6
	}
	if f.Agent.ToolTimeoutS <= 0 {
		f.Agent.ToolTimeoutS = 180
	}
	if f.Agent.ToolOutputMaxChar <= 0 {
		f.Agent.ToolOutputMaxChar = 24000
	}
	if f.Tools.Runtime.MaxReplans < 0 {
		f.Tools.Runtime.MaxReplans = 0
	}
	if f.Agent.MaxWallClockS <= 0 {
		f.Agent.MaxWallClockS = 300
	}
	if f.Paths.OutputDir == "" {
		f.Paths.OutputDir = "runs"
	}
	if f.Scheduler.Mode == "" {
		f.Scheduler.Mode = "pipeline"
	}
	if f.Scheduler.MaxWallClockSec <= 0 {
		f.Scheduler.MaxWallClockSec = 7200
	}
	if f.Competition.AnswerDir == "" {
		f.Competition.AnswerDir = "answer"
	}
	if f.Competition.TaskPrefix == "" {
		f.Competition.TaskPrefix = "task-"
	}
	if f.Tools.Runtime.SnapshotKeep <= 0 {
		f.Tools.Runtime.SnapshotKeep = 1
	}
	if f.Logging.LLMCalls.MaxLineBytes <= 0 {
		f.Logging.LLMCalls.MaxLineBytes = 1 << 20
	}
	if f.Logging.LLMCalls.MaxFileMB <= 0 {
		f.Logging.LLMCalls.MaxFileMB = 64
	}
	if f.Tools.WebFetch.MaxBytes <= 0 {
		f.Tools.WebFetch.MaxBytes = 4 << 20
	}
	if f.Tools.WebFetch.TimeoutS <= 0 {
		f.Tools.WebFetch.TimeoutS = 30
	}
	if f.Tools.WebFetch.MaxRedirects <= 0 {
		f.Tools.WebFetch.MaxRedirects = 5
	}
	if f.Tools.WebFetch.UserAgent == "" {
		f.Tools.WebFetch.UserAgent = "envgear/0.1 (+recon)"
	}
	if f.Tools.WebSearch.MaxResults <= 0 {
		f.Tools.WebSearch.MaxResults = 8
	}
	if f.Tools.Retrieval.SearchCount <= 0 {
		f.Tools.Retrieval.SearchCount = f.Tools.WebSearch.MaxResults
	}
	if f.Tools.Shell.TimeoutSec <= 0 {
		f.Tools.Shell.TimeoutSec = 120
	}
	if f.Tools.Shell.MaxOutputBytes <= 0 {
		f.Tools.Shell.MaxOutputBytes = 64 << 10
	}
	if f.Tools.WebSearch.TimeoutS <= 0 {
		f.Tools.WebSearch.TimeoutS = 25
	}
	if f.Tools.WebSearch.BuiltinBackend == "" {
		f.Tools.WebSearch.BuiltinBackend = "duckduckgo"
	}
	if f.Tools.Download.MaxBytes <= 0 {
		f.Tools.Download.MaxBytes = 512 << 20
	}
	if f.Tools.Download.TimeoutS <= 0 {
		f.Tools.Download.TimeoutS = 300
	}
	if f.Tools.GitClone.Depth <= 0 {
		f.Tools.GitClone.Depth = 1
	}
	if f.Tools.GitClone.TimeoutS <= 0 {
		f.Tools.GitClone.TimeoutS = 180
	}
	if f.Tools.GitClone.MaxRepoMB <= 0 {
		f.Tools.GitClone.MaxRepoMB = 512
	}
	if f.Tools.Runtime.ShellTimeoutSec <= 0 {
		f.Tools.Runtime.ShellTimeoutSec = 600
	}
	if f.Tools.Runtime.ShellSummaryBytes <= 0 {
		f.Tools.Runtime.ShellSummaryBytes = 4000
	}
	if f.Tools.Runtime.ProbeTimeoutSec <= 0 {
		f.Tools.Runtime.ProbeTimeoutSec = 60
	}
	if f.Tools.Runtime.MaxParallelWorkers <= 0 {
		f.Tools.Runtime.MaxParallelWorkers = 4
	}
	if f.Tools.Runtime.StageMaxRounds <= 0 {
		f.Tools.Runtime.StageMaxRounds = 2
	}
	if f.Tools.FS.GrepMaxHits <= 0 {
		f.Tools.FS.GrepMaxHits = 80
	}
	if f.Tools.FS.GrepMaxFileM <= 0 {
		f.Tools.FS.GrepMaxFileM = 2
	}
	if f.Tools.FS.ReadMaxBytes <= 0 {
		f.Tools.FS.ReadMaxBytes = 96 << 10
	}
	if f.Tools.FS.ListMaxItems <= 0 {
		f.Tools.FS.ListMaxItems = 400
	}
	if f.Tools.GitClone.Depth <= 0 {
		f.Tools.GitClone.Depth = 1
	}
}

func (f *File) validate() error {
	if len(f.Providers) == 0 {
		return fmt.Errorf("配置里没有任何 provider")
	}
	seen := map[string]bool{}
	for i := range f.Providers {
		p := &f.Providers[i]
		if p.Name == "" {
			return fmt.Errorf("第 %d 个 provider 缺少 name", i+1)
		}
		if seen[p.Name] {
			return fmt.Errorf("provider 名称重复: %s", p.Name)
		}
		seen[p.Name] = true
		if p.BaseURL == "" {
			return fmt.Errorf("provider %s 缺少 base_url", p.Name)
		}
		if p.Model == "" {
			return fmt.Errorf("provider %s 缺少 model", p.Name)
		}
		if p.Kind == "" {
			p.Kind = "openai_compatible"
		}
		if p.Kind != "openai_compatible" {
			return fmt.Errorf("provider %s 的 kind=%s 暂不支持", p.Name, p.Kind)
		}
		if p.TimeoutS <= 0 {
			p.TimeoutS = 180
		}
	}
	for role, rc := range f.Roles {
		if rc.Provider == "" {
			return fmt.Errorf("角色 %s 没有绑定 provider", role)
		}
		if f.providerIndex(rc.Provider) < 0 {
			return fmt.Errorf("角色 %s 绑定了不存在的 provider: %s", role, rc.Provider)
		}
	}
	if rp := f.Tools.Retrieval.Provider; rp != "" && f.providerIndex(rp) < 0 {
		return fmt.Errorf("tools.retrieval.provider 指向不存在的 provider: %s", rp)
	}
	return nil
}

func (f *File) providerIndex(name string) int {
	for i := range f.Providers {
		if f.Providers[i].Name == name {
			return i
		}
	}
	return -1
}

// Provider 按名字取服务商。
func (f *File) Provider(name string) (*Provider, bool) {
	if i := f.providerIndex(name); i >= 0 {
		return &f.Providers[i], true
	}
	return nil, false
}

// APIKey 解析最终使用的密钥：显式配置优先，其次是环境变量。
func (p *Provider) ResolveAPIKey() (string, error) {
	if strings.TrimSpace(p.APIKey) != "" {
		return strings.TrimSpace(p.APIKey), nil
	}
	if p.APIKeyEnv == "" {
		return "", fmt.Errorf("provider %s 既没有 api_key 也没有 api_key_env", p.Name)
	}
	v := strings.TrimSpace(os.Getenv(p.APIKeyEnv))
	if v == "" {
		return "", fmt.Errorf("环境变量 %s 为空，无法获取 provider %s 的密钥", p.APIKeyEnv, p.Name)
	}
	return v, nil
}

// Resolved 是解析后的角色运行配置。
type Resolved struct {
	Provider   Provider
	APIKey     string
	Model      string
	MaxSteps   int
	NativeWeb  bool
	BuiltinWeb bool
	// MaxContextChars 是角色级覆盖（>0 时生效），否则用 ContextCharsFor 的结果。
	MaxContextChars int
}

// Resolve 解析某个角色实际要用的服务商与参数。
func (f *File) Resolve(role string, overrideProvider, overrideModel, overrideKey string) (*Resolved, error) {
	rc, ok := f.Roles[role]
	if !ok {
		return nil, fmt.Errorf("配置里没有角色 %q 的绑定", role)
	}
	name := rc.Provider
	if overrideProvider != "" {
		name = overrideProvider
	}
	p, ok := f.Provider(name)
	if !ok {
		return nil, fmt.Errorf("找不到 provider %s", name)
	}
	key := overrideKey
	if key == "" {
		var err error
		key, err = p.ResolveAPIKey()
		if err != nil {
			return nil, err
		}
	}
	model := p.Model
	if rc.Model != "" {
		model = rc.Model
	}
	if overrideModel != "" {
		model = overrideModel
	}
	steps := rc.MaxSteps
	if steps <= 0 {
		steps = f.Agent.MaxSteps
	}
	native := rc.AllowNativeWebSearch && p.Caps.WebSearch.ServerTool
	return &Resolved{
		Provider:        *p,
		APIKey:          key,
		Model:           model,
		MaxSteps:        steps,
		NativeWeb:       native,
		BuiltinWeb:      rc.AllowBuiltinWebSearch,
		MaxContextChars: rc.MaxContextChars,
	}, nil
}

// Summary 返回一行人类可读的配置摘要，用于启动日志。
func (r *Resolved) Summary() string {
	return fmt.Sprintf("provider=%s model=%s native_web_search=%v builtin_web_search=%v max_steps=%d",
		r.Provider.Name, r.Model, r.NativeWeb, r.BuiltinWeb, r.MaxSteps)
}

// ContextCharsFor 计算与某个服务商对应的上下文压缩阈值（字符数）。
//
// 优先级：
//  1. agent.max_context_chars 显式配置（>0 时直接采用，用于手工压测）；
//  2. 按 provider 声明的上下文窗口换算：约 3 字符/token，只用窗口的 70%，
//     把余量留给工具输出与本次回复。
//
// 之所以不写死一个数：128k 窗口和 1M 窗口用同一个阈值是错的——
// 前者会在快满时才压缩，后者会在只用了百分之几时就白压一次。
func (f *File) ContextCharsFor(p Provider) int {
	if f.Agent.MaxContextChars > 0 {
		return f.Agent.MaxContextChars
	}
	window := p.ContextWindowTokens
	if window <= 0 {
		window = 128000
	}
	chars := int(float64(window) * 3 * 0.7)
	if chars < 60000 {
		chars = 60000
	}
	return chars
}
