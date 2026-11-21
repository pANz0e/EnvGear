// Package config 负责加载运行侧配置（模型服务商、角色绑定、工具参数）。
//
// 注意：这里加载的**不是**环境构建计划（计划由 internal/contracts 定义）。
// 运行侧配置与计划严格分开，避免「模型换了导致历史计划不可解释」。
package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// File 是 llm-config.yaml 的根结构。
type File struct {
	SchemaVersion string                `yaml:"schema_version"`
	Providers     []Provider            `yaml:"providers"`
	Roles         map[string]RoleConfig `yaml:"roles"`
	Agent         AgentConfig           `yaml:"agent"`
	Tools         ToolsConfig           `yaml:"tools"`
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
}

// Capabilities 是服务商能力声明。
type Capabilities struct {
	WebSearch       WebSearchCap `yaml:"web_search"`
	FunctionCalling bool         `yaml:"function_calling"`
	LongContext     bool         `yaml:"long_context"`
}

// WebSearchCap 描述服务商的检索能力。
type WebSearchCap struct {
	Available          bool   `yaml:"available"`
	Mode               string `yaml:"mode"` // server_tool | search_endpoint | none
	MaxResults         int    `yaml:"max_results_per_query"`
	ReturnsPageContent bool   `yaml:"returns_page_content"`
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
	MaxSteps          int     `yaml:"max_steps"`
	MaxContextChars   int     `yaml:"max_context_chars"`
	KeepRecentMsgs    int     `yaml:"keep_recent_messages"`
	MaxRetries        int     `yaml:"max_retries"`
	ToolTimeoutS      int     `yaml:"tool_timeout_sec"`
	ToolOutputMaxChar int     `yaml:"tool_output_max_chars"`
	ParallelToolCalls bool    `yaml:"parallel_tool_calls"`
	Temperature       float64 `yaml:"temperature"`
	// MaxWallClockS 是单次会话的墙钟预算（秒），超时后强制收尾。
	MaxWallClockS int `yaml:"max_wall_clock_sec"`
}

// ToolsConfig 是工具层参数。
type ToolsConfig struct {
	AllowShellTools bool             `yaml:"allow_shell_tools"`
	WebSearch       WebSearchToolCfg `yaml:"web_search"`
	WebFetch        WebFetchCfg      `yaml:"web_fetch"`
	Download        DownloadCfg      `yaml:"download"`
	GitClone        GitCloneCfg      `yaml:"git_clone"`
	FS              FSCfg            `yaml:"fs"`
}

// WebSearchToolCfg 是检索工具的配置。
type WebSearchToolCfg struct {
	Preferred CaptureMode `yaml:"preferred"`
	// BuiltinBackend: searxng | duckduckgo | none
	BuiltinBackend string `yaml:"builtin_backend"`
	BaseURL        string `yaml:"base_url"`
	APIKeyEnv      string `yaml:"api_key_env"`
	MaxResults     int    `yaml:"max_results"`
	TimeoutS       int    `yaml:"timeout_sec"`
}

// CaptureMode 是检索后端偏好。
type CaptureMode string

const (
	ModeNative  CaptureMode = "native"
	ModeBuiltin CaptureMode = "builtin"
)

// WebFetchCfg 是网页抓取参数。
type WebFetchCfg struct {
	MaxBytes      int64  `yaml:"max_bytes"`
	TimeoutS      int    `yaml:"timeout_sec"`
	MaxRedirects  int    `yaml:"max_redirects"`
	UserAgent     string `yaml:"user_agent"`
	DenyPrivate   bool   `yaml:"deny_private_addresses"`
	MaxTotalBytes int64  `yaml:"max_total_bytes"`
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
		f.Agent.MaxContextChars = 240000 // 约 60k tokens
	}
	if f.Agent.KeepRecentMsgs <= 0 {
		f.Agent.KeepRecentMsgs = 6
	}
	if f.Agent.MaxRetries < 0 {
		f.Agent.MaxRetries = 0
	}
	if f.Agent.MaxRetries == 0 {
		f.Agent.MaxRetries = 3
	}
	if f.Agent.ToolTimeoutS <= 0 {
		f.Agent.ToolTimeoutS = 180
	}
	if f.Agent.ToolOutputMaxChar <= 0 {
		f.Agent.ToolOutputMaxChar = 24000
	}
	if f.Agent.MaxWallClockS <= 0 {
		f.Agent.MaxWallClockS = 300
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
	if f.Agent.ParallelToolCalls == false {
		f.Agent.ParallelToolCalls = true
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
	native := rc.AllowNativeWebSearch && p.Caps.WebSearch.Available && p.Caps.WebSearch.Mode == "server_tool"
	return &Resolved{
		Provider:   *p,
		APIKey:     key,
		Model:      model,
		MaxSteps:   steps,
		NativeWeb:  native,
		BuiltinWeb: rc.AllowBuiltinWebSearch,
	}, nil
}

// Summary 返回一行人类可读的配置摘要，用于启动日志。
func (r *Resolved) Summary() string {
	return fmt.Sprintf("provider=%s model=%s native_web_search=%v builtin_web_search=%v max_steps=%d",
		r.Provider.Name, r.Model, r.NativeWeb, r.BuiltinWeb, r.MaxSteps)
}
