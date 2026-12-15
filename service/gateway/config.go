package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"HyperBot/service/engine/config"

	"github.com/google/uuid"
)

const (
	DefaultConfigFolder = ".hyperbot"
	DefaultConfigFile   = "gateway.json"
	DefaultSkillsFolder = "skills"
	DefaultLogFile      = "hyperbot.log"
	DefaultOutputFolder = "output"
	DefaultAgentID      = "main"
	DefaultModelPreset  = "default"
	PlaceholderAPIKey   = "your-api-key"
)

// GatewayConfig 描述 gateway.json 的完整配置模型。
type GatewayConfig struct {
	User          UserConfig              `json:"user"`
	Observability config.Observability    `json:"observability"`
	Models        map[string]config.Model `json:"models"`
	Agents        AgentsConfig            `json:"agents"`
	Channels      map[string]any          `json:"channels,omitempty"`
	Bindings      []BindingConfig         `json:"bindings,omitempty"`
}

// UserConfig 描述网关默认用户标识。
type UserConfig struct {
	UserID string `json:"userid"`
}

// AgentsConfig 描述多 Agent 注册表与默认入口 Agent。
type AgentsConfig struct {
	Default string                 `json:"default"`
	Items   map[string]AgentConfig `json:"items"`
}

// AgentConfig 描述单个具名 Agent 的独立运行配置。
type AgentConfig struct {
	Name          string            `json:"name,omitempty"`
	Admin         *bool             `json:"admin,omitempty"`
	Model         string            `json:"model,omitempty"`
	ModelOverride *config.Model     `json:"model_override,omitempty"`
	Workspace     string            `json:"workspace,omitempty"`
	DataDir       string            `json:"data_dir,omitempty"`
	SkillsDir     string            `json:"skills_dir,omitempty"`
	Prompt        string            `json:"prompt,omitempty"`
	PromptFile    string            `json:"prompt_file,omitempty"`
	HttpMcp       []config.HttpMCP  `json:"http_mcp,omitempty"`
	StdinMcp      []config.StdinMCP `json:"stdin_mcp,omitempty"`
}

// IsAgentAdmin 解析 Agent 是否具备内建自我管理引导权限：显式配置优先，未配置时仅默认主 Agent 为 true。
func IsAgentAdmin(agentID string, ag AgentConfig) bool {
	if ag.Admin != nil {
		return *ag.Admin
	}
	return agentID == DefaultAgentID
}

// BindingConfig 描述渠道入站消息到目标 Agent 的路由规则。
type BindingConfig struct {
	Channel string `json:"channel,omitempty"`
	Account string `json:"account,omitempty"`
	ChatID  string `json:"chat_id,omitempty"`
	PeerID  string `json:"peer_id,omitempty"`
	Agent   string `json:"agent"`
	Default bool   `json:"default,omitempty"`
}

// StoreOptions 描述宿主向 ConfigStore 注入的路径基准。
type StoreOptions struct {
	ConfigPath string
	ConfigDir  string
	WorkDir    string
	OutputDir  string
	LogFile    string
}

// DefaultGatewayConfig 返回用于首次初始化或表单预填的内存默认网关配置。
func DefaultGatewayConfig(defaultUserID string) *GatewayConfig {
	maxView := config.DefaultMaxViewImages
	return &GatewayConfig{
		User: UserConfig{UserID: strings.TrimSpace(defaultUserID)},
		Observability: config.Observability{
			Service:  "langfuse",
			Host:     "",
			Public:   "",
			Secret:   "",
			Insecure: false,
			Enabled:  false,
		},
		Models: map[string]config.Model{
			DefaultModelPreset: {
				Model:           "deepseek-reasoner",
				BaseURL:         "https://api.deepseek.com",
				APIKey:          PlaceholderAPIKey,
				APIType:         config.APITypeOpenAI,
				AuthHeader:      "",
				Stream:          true,
				ContextWindow:   1000000,
				MaxTokens:       config.DefaultMaxTokens,
				ReasoningEffort: "max",
				Vision:          false,
				MaxViewImages:   &maxView,
				HttpTimeout:     3600,
			},
		},
		Agents: AgentsConfig{
			Default: DefaultAgentID,
			Items: map[string]AgentConfig{
				DefaultAgentID: {
					Name:  "HyperBot",
					Model: DefaultModelPreset,
				},
			},
		},
		Channels: map[string]any{},
		Bindings: []BindingConfig{
			{Default: true, Agent: DefaultAgentID},
		},
	}
}

// LoadGatewayConfigRaw 读取并归一化 gateway.json 但不做完整校验，供启动检查区分语法错误与未配模型/Agent。
func LoadGatewayConfigRaw(path string) (*GatewayConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read gateway config: %w", err)
	}
	var cfg GatewayConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse gateway config: %w", err)
	}
	cfg.Normalize()
	return &cfg, nil
}

// LoadGatewayConfig 从磁盘加载、规范化并校验 gateway.json。
func LoadGatewayConfig(path string) (*GatewayConfig, error) {
	cfg, err := LoadGatewayConfigRaw(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid gateway config: %w", err)
	}
	return cfg, nil
}

// ValidateAPIType 校验模型协议类型是否为受支持的值。
func ValidateAPIType(apiType string) error {
	switch strings.ToLower(strings.TrimSpace(apiType)) {
	case config.APITypeOpenAI, config.APITypeAnthropic:
		return nil
	default:
		return fmt.Errorf("apitype must be %s or %s, got %q", config.APITypeOpenAI, config.APITypeAnthropic, apiType)
	}
}

// NormalizeModel 规范化模型配置空白、大小写与默认值。
func NormalizeModel(m *config.Model) {
	if m == nil {
		return
	}
	m.Model = strings.TrimSpace(m.Model)
	m.BaseURL = strings.TrimSpace(m.BaseURL)
	m.APIKey = strings.TrimSpace(m.APIKey)
	m.AuthHeader = strings.TrimSpace(m.AuthHeader)
	m.ReasoningEffort = strings.TrimSpace(m.ReasoningEffort)
	if m.APIType != "" {
		m.APIType = strings.ToLower(strings.TrimSpace(m.APIType))
	}
	if m.MaxTokens == 0 {
		m.MaxTokens = config.DefaultMaxTokens
	}
	if m.MaxViewImages == nil {
		limit := config.DefaultMaxViewImages
		m.MaxViewImages = &limit
	}
}

// ValidateModel 校验运行期必需的模型配置字段。
func ValidateModel(m config.Model) error {
	if strings.TrimSpace(m.Model) == "" {
		return fmt.Errorf("model.model is required")
	}
	if err := ValidateAPIType(m.APIType); err != nil {
		return err
	}
	if m.MaxTokens < 0 {
		return fmt.Errorf("model.maxtokens must be >= 0, got %d", m.MaxTokens)
	}
	if m.ContextWindow < 0 {
		return fmt.Errorf("model.contextwindow must be >= 0, got %d", m.ContextWindow)
	}
	if m.MaxViewImages != nil && *m.MaxViewImages < 0 {
		return fmt.Errorf("model.max_view_images must be >= 0, got %d", *m.MaxViewImages)
	}
	return nil
}

// Normalize 规范化网关配置中的所有字段并补齐模型默认值。
func (c *GatewayConfig) Normalize() {
	if c == nil {
		return
	}
	c.User.UserID = strings.TrimSpace(c.User.UserID)
	c.Observability.Service = strings.TrimSpace(c.Observability.Service)
	c.Observability.Host = strings.TrimSpace(c.Observability.Host)
	c.Observability.Public = strings.TrimSpace(c.Observability.Public)
	c.Observability.Secret = strings.TrimSpace(c.Observability.Secret)

	for name, m := range c.Models {
		NormalizeModel(&m)
		c.Models[name] = m
	}

	c.Agents.Default = strings.TrimSpace(c.Agents.Default)
	for id, ag := range c.Agents.Items {
		ag.Name = strings.TrimSpace(ag.Name)
		ag.Model = strings.TrimSpace(ag.Model)
		ag.Workspace = strings.TrimSpace(ag.Workspace)
		ag.DataDir = strings.TrimSpace(ag.DataDir)
		ag.SkillsDir = strings.TrimSpace(ag.SkillsDir)
		ag.Prompt = strings.TrimSpace(ag.Prompt)
		ag.PromptFile = strings.TrimSpace(ag.PromptFile)
		if ag.ModelOverride != nil {
			NormalizeModel(ag.ModelOverride)
		}
		for i := range ag.HttpMcp {
			ag.HttpMcp[i].Name = strings.TrimSpace(ag.HttpMcp[i].Name)
			ag.HttpMcp[i].Endpoint = strings.TrimSpace(ag.HttpMcp[i].Endpoint)
			ag.HttpMcp[i].Description = strings.TrimSpace(ag.HttpMcp[i].Description)
			t := strings.ToLower(strings.TrimSpace(string(ag.HttpMcp[i].Type)))
			if t == "" {
				t = string(config.Streamable_HTTP)
			}
			ag.HttpMcp[i].Type = config.MCPtype(t)
		}
		for i := range ag.StdinMcp {
			ag.StdinMcp[i].Name = strings.TrimSpace(ag.StdinMcp[i].Name)
			ag.StdinMcp[i].Command = strings.TrimSpace(ag.StdinMcp[i].Command)
			ag.StdinMcp[i].Description = strings.TrimSpace(ag.StdinMcp[i].Description)
		}
		c.Agents.Items[id] = ag
	}

	for i := range c.Bindings {
		c.Bindings[i].Channel = strings.TrimSpace(c.Bindings[i].Channel)
		c.Bindings[i].Account = strings.TrimSpace(c.Bindings[i].Account)
		c.Bindings[i].ChatID = strings.TrimSpace(c.Bindings[i].ChatID)
		c.Bindings[i].PeerID = strings.TrimSpace(c.Bindings[i].PeerID)
		c.Bindings[i].Agent = strings.TrimSpace(c.Bindings[i].Agent)
	}
}

// Validate 校验网关配置的完整语义与引用一致性。
func (c *GatewayConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("gateway config is nil")
	}
	modelNames := make([]string, 0, len(c.Models))
	for name := range c.Models {
		modelNames = append(modelNames, name)
	}
	sort.Strings(modelNames)
	for _, name := range modelNames {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("model preset key cannot be empty")
		}
		if err := ValidateModel(c.Models[name]); err != nil {
			return fmt.Errorf("models[%q]: %w", name, err)
		}
	}

	if len(c.Agents.Items) == 0 {
		return fmt.Errorf("agents.items must contain at least one agent")
	}
	if strings.TrimSpace(c.Agents.Default) == "" {
		return fmt.Errorf("agents.default is required")
	}
	if _, ok := c.Agents.Items[c.Agents.Default]; !ok {
		return fmt.Errorf("agents.default %q not found in agents.items", c.Agents.Default)
	}

	agentIDs := make([]string, 0, len(c.Agents.Items))
	for id := range c.Agents.Items {
		agentIDs = append(agentIDs, id)
	}
	sort.Strings(agentIDs)
	for _, id := range agentIDs {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("agent id in agents.items cannot be empty")
		}
		ag := c.Agents.Items[id]
		if ag.Model == "" && ag.ModelOverride == nil {
			return fmt.Errorf("agents.items[%q]: either model or model_override is required", id)
		}
		var resolved config.Model
		if ag.Model != "" {
			preset, ok := c.Models[ag.Model]
			if !ok {
				return fmt.Errorf("agents.items[%q]: unknown model preset %q", id, ag.Model)
			}
			resolved = preset
		}
		if ag.ModelOverride != nil {
			resolved = *ag.ModelOverride
		}
		if err := ValidateModel(resolved); err != nil {
			return fmt.Errorf("agents.items[%q]: %w", id, err)
		}
		if err := validateAgentMCP(id, ag); err != nil {
			return err
		}
	}

	for i, b := range c.Bindings {
		if b.Agent == "" {
			return fmt.Errorf("bindings[%d]: agent is required", i)
		}
		if _, ok := c.Agents.Items[b.Agent]; !ok {
			return fmt.Errorf("bindings[%d]: unknown agent %q", i, b.Agent)
		}
	}
	return nil
}

// Clone 返回 GatewayConfig 的深拷贝。
func (c *GatewayConfig) Clone() *GatewayConfig {
	if c == nil {
		return nil
	}
	cp := *c
	if c.Models != nil {
		cp.Models = make(map[string]config.Model, len(c.Models))
		for k, m := range c.Models {
			cp.Models[k] = cloneModel(m)
		}
	}
	if c.Agents.Items != nil {
		cp.Agents.Items = make(map[string]AgentConfig, len(c.Agents.Items))
		for id, ag := range c.Agents.Items {
			cpAg := ag
			if ag.Admin != nil {
				v := *ag.Admin
				cpAg.Admin = &v
			}
			if ag.ModelOverride != nil {
				m := cloneModel(*ag.ModelOverride)
				cpAg.ModelOverride = &m
			}
			cpAg.HttpMcp = cloneHttpMCPs(ag.HttpMcp)
			cpAg.StdinMcp = cloneStdinMCPs(ag.StdinMcp)
			cp.Agents.Items[id] = cpAg
		}
	}
	if c.Channels != nil {
		cp.Channels = cloneAnyMap(c.Channels)
	}
	if len(c.Bindings) > 0 {
		cp.Bindings = append([]BindingConfig(nil), c.Bindings...)
	} else if c.Bindings != nil {
		cp.Bindings = []BindingConfig{}
	}
	return &cp
}

func cloneModel(m config.Model) config.Model {
	cp := m
	if m.MaxViewImages != nil {
		limit := *m.MaxViewImages
		cp.MaxViewImages = &limit
	}
	return cp
}

func cloneHttpMCPs(src []config.HttpMCP) []config.HttpMCP {
	if src == nil {
		return nil
	}
	out := make([]config.HttpMCP, len(src))
	for i, h := range src {
		out[i] = h
		if len(h.Headers) > 0 {
			hdrs := make(map[string]string, len(h.Headers))
			for k, v := range h.Headers {
				hdrs[k] = v
			}
			out[i].Headers = hdrs
		}
	}
	return out
}

func cloneStdinMCPs(src []config.StdinMCP) []config.StdinMCP {
	if src == nil {
		return nil
	}
	out := make([]config.StdinMCP, len(src))
	for i, s := range src {
		out[i] = s
		if len(s.Args) > 0 {
			out[i].Args = append([]string(nil), s.Args...)
		} else if s.Args != nil {
			out[i].Args = []string{}
		}
	}
	return out
}

func cloneAnyMap(src map[string]any) map[string]any {
	b, err := json.Marshal(src)
	if err != nil {
		cp := make(map[string]any, len(src))
		for k, v := range src {
			cp[k] = v
		}
		return cp
	}
	var cp map[string]any
	if err := json.Unmarshal(b, &cp); err != nil {
		cp = make(map[string]any, len(src))
		for k, v := range src {
			cp[k] = v
		}
	}
	return cp
}

// AgentDisplayName 返回 Agent 的展示名（缺省 main 为 HyperBot，其余为 id 本身）。
// 展示名只用于提示词自称与 UI，不参与任何存储主键。
func (c *GatewayConfig) AgentDisplayName(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if c != nil {
		if ag, ok := c.Agents.Items[agentID]; ok {
			if name := strings.TrimSpace(ag.Name); name != "" {
				return name
			}
		}
	}
	if agentID == DefaultAgentID {
		return "HyperBot"
	}
	return agentID
}

// ResolveAgentConfig 合并模型预设、目录默认值与分层人设文件，生成供单个 Engine 使用的只读配置。
func (c *GatewayConfig) ResolveAgentConfig(agentID string, opts StoreOptions) (*config.Config, error) {
	if c == nil {
		return nil, fmt.Errorf("gateway config is nil")
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		agentID = c.Agents.Default
	}
	ag, ok := c.Agents.Items[agentID]
	if !ok {
		return nil, fmt.Errorf("agent %q not found in gateway config", agentID)
	}

	var mdl config.Model
	if ag.Model != "" {
		preset, ok := c.Models[ag.Model]
		if !ok {
			return nil, fmt.Errorf("agent %q references unknown model preset %q", agentID, ag.Model)
		}
		mdl = cloneModel(preset)
	}
	if ag.ModelOverride != nil {
		mdl = cloneModel(*ag.ModelOverride)
	}
	NormalizeModel(&mdl)

	name := c.AgentDisplayName(agentID)

	admin := IsAgentAdmin(agentID, ag)
	p := resolveAgentPaths(agentID, ag, opts)
	agentPrompt, err := assembleAgentPrompt(agentID, name, ag, admin, p)
	if err != nil {
		return nil, err
	}

	return &config.Config{
		AgentID:             agentID,
		AgentName:           name,
		IncludeBuiltinGuide: admin,
		DefaultUserID:       c.User.UserID,
		Workspace:           p.workspace,
		DataDir:             p.dataDir,
		SkillDirs:           p.skillDirs,
		OutputDir:           strings.TrimSpace(opts.OutputDir),
		AgentPrompt:         agentPrompt,
		Model:               mdl,
		HttpMcp:             cloneHttpMCPs(ag.HttpMcp),
		StdinMcp:            cloneStdinMCPs(ag.StdinMcp),
	}, nil
}

func validateAgentMCP(agentID string, ag AgentConfig) error {
	seen := make(map[string]string, len(ag.HttpMcp)+len(ag.StdinMcp))
	for _, h := range ag.HttpMcp {
		name := strings.TrimSpace(h.Name)
		if name == "" {
			return fmt.Errorf("agents.items[%q]: http_mcp server name is required", agentID)
		}
		if prev, dup := seen[name]; dup {
			return fmt.Errorf("agents.items[%q]: duplicate MCP server name %q (already used as %s)", agentID, name, prev)
		}
		seen[name] = "http"
		if strings.TrimSpace(h.Endpoint) == "" {
			return fmt.Errorf("agents.items[%q]: http_mcp[%q]: endpoint is required", agentID, name)
		}
		if h.Type != "" && h.Type != config.SSE && h.Type != config.Streamable_HTTP {
			return fmt.Errorf("agents.items[%q]: http_mcp[%q]: unsupported type %q", agentID, name, h.Type)
		}
	}
	for _, s := range ag.StdinMcp {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			return fmt.Errorf("agents.items[%q]: stdin_mcp server name is required", agentID)
		}
		if prev, dup := seen[name]; dup {
			return fmt.Errorf("agents.items[%q]: duplicate MCP server name %q (already used as %s)", agentID, name, prev)
		}
		seen[name] = "stdin"
		if strings.TrimSpace(s.Command) == "" {
			return fmt.Errorf("agents.items[%q]: stdin_mcp[%q]: command is required", agentID, name)
		}
	}
	return nil
}

// IsCoreModelConfigured 检查模型核心连接参数是否已就绪（模型名、BaseURL、非占位符 APIKey、APIType）。
func IsCoreModelConfigured(m config.Model) bool {
	key := strings.TrimSpace(m.APIKey)
	if key == "" || key == PlaceholderAPIKey {
		return false
	}
	if strings.TrimSpace(m.Model) == "" || strings.TrimSpace(m.BaseURL) == "" {
		return false
	}
	return ValidateModel(m) == nil
}

// HasValidCoreModelConfig 检查网关配置是否已具备可启动的核心模型配置（缺失需先引导 /config）。
func HasValidCoreModelConfig(cfg *GatewayConfig) bool {
	m, ok := resolveModelForCoreCheck(cfg)
	return ok && IsCoreModelConfigured(m)
}

func resolveModelForCoreCheck(cfg *GatewayConfig) (config.Model, bool) {
	if cfg == nil {
		return config.Model{}, false
	}
	if len(cfg.Agents.Items) > 0 {
		id := strings.TrimSpace(cfg.Agents.Default)
		if _, ok := cfg.Agents.Items[id]; !ok {
			if _, hasMain := cfg.Agents.Items[DefaultAgentID]; hasMain {
				id = DefaultAgentID
			} else {
				ids := make([]string, 0, len(cfg.Agents.Items))
				for aid := range cfg.Agents.Items {
					ids = append(ids, aid)
				}
				sort.Strings(ids)
				id = ids[0]
			}
		}
		ag := cfg.Agents.Items[id]
		if ag.ModelOverride != nil {
			return *ag.ModelOverride, true
		}
		if m, ok := cfg.Models[ag.Model]; ok {
			return m, true
		}
	}
	if len(cfg.Models) == 0 {
		return config.Model{}, false
	}
	if m, ok := cfg.Models[DefaultModelPreset]; ok {
		return m, true
	}
	names := make([]string, 0, len(cfg.Models))
	for k := range cfg.Models {
		names = append(names, k)
	}
	sort.Strings(names)
	return cfg.Models[names[0]], true
}

// EnsureDefaultAgent 在模型已配好但 agents.items 为空时生成默认 main Agent 并补齐 Default 与 UserID，返回是否发生了补齐。
func EnsureDefaultAgent(cfg *GatewayConfig) bool {
	if cfg == nil || len(cfg.Agents.Items) > 0 || len(cfg.Models) == 0 {
		return false
	}
	preset := DefaultModelPreset
	if _, ok := cfg.Models[preset]; !ok {
		names := make([]string, 0, len(cfg.Models))
		for k := range cfg.Models {
			names = append(names, k)
		}
		sort.Strings(names)
		preset = names[0]
	}
	cfg.Agents = AgentsConfig{
		Default: DefaultAgentID,
		Items: map[string]AgentConfig{
			DefaultAgentID: {
				Name:  "HyperBot",
				Model: preset,
			},
		},
	}
	if strings.TrimSpace(cfg.User.UserID) == "" {
		cfg.User.UserID = uuid.NewString()
	}
	return true
}

// appendUniquePath 追加非空且不重复的路径，保持优先级顺序。
func appendUniquePath(list []string, p string) []string {
	if strings.TrimSpace(p) == "" {
		return list
	}
	for _, existing := range list {
		if existing == p {
			return list
		}
	}
	return append(list, p)
}

// ConfigStore 负责 gateway.json 的加载、校验、局部写回与变更探测。
type ConfigStore struct {
	opts StoreOptions

	mu      sync.Mutex
	current *GatewayConfig
	stamps  map[string]fileStamp
	loaded  bool
}

// fileStamp 是被监听文件的指纹。exists=false 也登记，这样「人设文件从无到有」同样能触发热重载。
type fileStamp struct {
	exists  bool
	modTime time.Time
	size    int64
}

func statStamp(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, modTime: info.ModTime(), size: info.Size()}
}

// watchPaths 返回配置本体与全部已关联人设文件的路径（含尚不存在的）。
func (s *ConfigStore) watchPaths(cfg *GatewayConfig) []string {
	paths := []string{s.opts.ConfigPath}
	if cfg == nil {
		return paths
	}
	for _, id := range sortedAgentIDs(cfg.Agents.Items) {
		paths = append(paths, personaPaths(id, cfg.Agents.Items[id], s.opts)...)
	}
	return paths
}

// refreshStampsLocked 重建指纹表，调用方须持 s.mu。
func (s *ConfigStore) refreshStampsLocked(cfg *GatewayConfig) {
	stamps := make(map[string]fileStamp)
	for _, p := range s.watchPaths(cfg) {
		stamps[p] = statStamp(p)
	}
	s.stamps = stamps
}

// NewConfigStore 构造基于 gateway.json 的配置存储。
func NewConfigStore(opts StoreOptions) *ConfigStore {
	if opts.ConfigPath == "" && opts.ConfigDir != "" {
		opts.ConfigPath = filepath.Join(opts.ConfigDir, DefaultConfigFile)
	}
	if opts.ConfigDir == "" && opts.ConfigPath != "" {
		opts.ConfigDir = filepath.Dir(opts.ConfigPath)
	}
	return &ConfigStore{opts: opts}
}

// Options 返回 StoreOptions 副本。
func (s *ConfigStore) Options() StoreOptions {
	if s == nil {
		return StoreOptions{}
	}
	return s.opts
}

// Exists 探测 gateway.json 是否已存在。
func (s *ConfigStore) Exists() (bool, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return false, fmt.Errorf("gateway config path is not configured")
	}
	_, err := os.Stat(s.opts.ConfigPath)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("stat gateway config: %w", err)
}

// Load 读取、校验并缓存 gateway.json，同时登记全部被监听文件的指纹。
func (s *ConfigStore) Load() (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		return nil, fmt.Errorf("stat gateway config: %w", err)
	}
	cfg, err := LoadGatewayConfig(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.current = cfg.Clone()
	s.refreshStampsLocked(cfg)
	s.loaded = true
	s.mu.Unlock()
	return cfg, nil
}

// ReloadIfChanged 在任一被监听文件（gateway.json 或人设文件）变更时重载并校验配置；
// 校验失败保留已有快照与旧指纹并返回 changed=true, err!=nil，下一轮继续重试。
func (s *ConfigStore) ReloadIfChanged() (*GatewayConfig, bool, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, false, nil
	}

	s.mu.Lock()
	loaded := s.loaded
	prev := s.stamps
	cur := s.current
	s.mu.Unlock()

	if !loaded {
		if _, err := os.Stat(s.opts.ConfigPath); err != nil {
			if os.IsNotExist(err) {
				return nil, false, nil
			}
			return nil, true, fmt.Errorf("stat gateway config: %w", err)
		}
	} else {
		changed := false
		for _, p := range s.watchPaths(cur) {
			if statStamp(p) != prev[p] {
				changed = true
				break
			}
		}
		if !changed {
			return nil, false, nil
		}
	}

	cfg, err := LoadGatewayConfig(s.opts.ConfigPath)
	if err != nil {
		return nil, true, err
	}

	s.mu.Lock()
	s.current = cfg.Clone()
	s.refreshStampsLocked(cfg)
	s.loaded = true
	s.mu.Unlock()
	return cfg, true, nil
}

// Snapshot 返回当前内存缓存的网关配置快照副本。
func (s *ConfigStore) Snapshot() *GatewayConfig {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current.Clone()
}

// CachePartial 缓存尚未通过完整启动校验的配置草稿，供 /config 预填已配置的模型字段。
func (s *ConfigStore) CachePartial(cfg *GatewayConfig) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.current = cfg.Clone()
	s.loaded = false
	s.mu.Unlock()
}

// CommitLoaded 提交已校验通过的配置并登记所有监听文件指纹。
func (s *ConfigStore) CommitLoaded(cfg *GatewayConfig) {
	if s == nil || cfg == nil {
		return
	}
	s.mu.Lock()
	s.current = cfg.Clone()
	s.refreshStampsLocked(cfg)
	s.loaded = true
	s.mu.Unlock()
}

// HasConfiguredAgents 探测当前磁盘配置里是否已显式声明至少一个 Agent。
func (s *ConfigStore) HasConfiguredAgents() bool {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return false
	}
	cfg, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
	if err != nil || cfg == nil {
		return false
	}
	return len(cfg.Agents.Items) > 0
}

// SaveGatewayConfig 归一化、校验并原子写盘完整网关配置。
func (s *ConfigStore) SaveGatewayConfig(cfg *GatewayConfig) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	if cfg == nil {
		return nil, fmt.Errorf("gateway config is nil")
	}
	cloned := cfg.Clone()
	cloned.Normalize()
	if err := cloned.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistLocked(cloned)
}

func defaultModelTemplate() config.Model {
	return DefaultGatewayConfig("").Models[DefaultModelPreset]
}

// ModelFields 返回指定 Agent 的 7 项表单模型字段；无缓存或文件时回退默认模板且不触盘写文件。
func (s *ConfigStore) ModelFields(agentID string) map[string]string {
	var cfg *GatewayConfig
	if s != nil {
		s.mu.Lock()
		if s.current != nil {
			cfg = s.current.Clone()
		}
		path := s.opts.ConfigPath
		s.mu.Unlock()
		if cfg == nil && strings.TrimSpace(path) != "" {
			if loaded, err := LoadGatewayConfigRaw(path); err == nil {
				cfg = loaded
			}
		}
	}
	if cfg == nil {
		cfg = DefaultGatewayConfig("")
	}

	var m config.Model
	if len(cfg.Agents.Items) > 0 {
		targetID := strings.TrimSpace(agentID)
		if targetID == "" {
			targetID = cfg.Agents.Default
		}
		ag, ok := cfg.Agents.Items[targetID]
		if !ok {
			if _, hasDefault := cfg.Agents.Items[cfg.Agents.Default]; hasDefault {
				targetID = cfg.Agents.Default
				ag = cfg.Agents.Items[targetID]
			} else if _, hasMain := cfg.Agents.Items[DefaultAgentID]; hasMain {
				ag = cfg.Agents.Items[DefaultAgentID]
			} else {
				ids := make([]string, 0, len(cfg.Agents.Items))
				for aid := range cfg.Agents.Items {
					ids = append(ids, aid)
				}
				sort.Strings(ids)
				ag = cfg.Agents.Items[ids[0]]
			}
		}
		if ag.ModelOverride != nil {
			m = *ag.ModelOverride
		} else if preset, ok := cfg.Models[ag.Model]; ok {
			m = preset
		} else if defPreset, ok := cfg.Models[DefaultModelPreset]; ok {
			m = defPreset
		} else {
			m = defaultModelTemplate()
		}
	} else if len(cfg.Models) > 0 {
		if defPreset, ok := cfg.Models[DefaultModelPreset]; ok {
			m = defPreset
		} else {
			names := make([]string, 0, len(cfg.Models))
			for k := range cfg.Models {
				names = append(names, k)
			}
			sort.Strings(names)
			m = cfg.Models[names[0]]
		}
	} else {
		m = defaultModelTemplate()
	}

	def := defaultModelTemplate()
	if m.Model == "" {
		m.Model = def.Model
	}
	if m.BaseURL == "" {
		m.BaseURL = def.BaseURL
	}
	if strings.TrimSpace(m.APIKey) == PlaceholderAPIKey {
		m.APIKey = ""
	}
	if m.APIType == "" {
		m.APIType = def.APIType
	}
	if m.ContextWindow <= 0 {
		m.ContextWindow = def.ContextWindow
	}

	return map[string]string{
		"model":            m.Model,
		"baseurl":          m.BaseURL,
		"apikey":           m.APIKey,
		"apitype":          m.APIType,
		"contextwindow":    strconv.Itoa(m.ContextWindow),
		"reasoning_effort": m.ReasoningEffort,
		"vision":           strconv.FormatBool(m.Vision),
	}
}

// SaveModelFields 校验表单字段并原子写回 gateway.json（新建、补全空缺 Agent 或仅覆写目标 Agent 模型字段，完整保留其余配置段）。
func (s *ConfigStore) SaveModelFields(agentID string, vals map[string]string) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	for _, k := range []string{"model", "baseurl", "apikey", "apitype"} {
		if strings.TrimSpace(vals[k]) == "" {
			return nil, fmt.Errorf("model config field %q is required", k)
		}
	}
	if strings.TrimSpace(vals["apikey"]) == PlaceholderAPIKey {
		return nil, fmt.Errorf("model config field \"apikey\" must not use placeholder %q", PlaceholderAPIKey)
	}
	if err := ValidateAPIType(vals["apitype"]); err != nil {
		return nil, err
	}

	var parsedCtxWindow *int
	if raw, ok := vals["contextwindow"]; ok {
		raw = strings.TrimSpace(raw)
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("model.contextwindow must be a positive integer, got %q", raw)
		}
		parsedCtxWindow = &n
	}

	var parsedVision *bool
	if raw, ok := vals["vision"]; ok {
		raw = strings.ToLower(strings.TrimSpace(raw))
		switch raw {
		case "":
		case "true":
			v := true
			parsedVision = &v
		case "false":
			v := false
			parsedVision = &v
		default:
			return nil, fmt.Errorf("model.vision must be \"true\" or \"false\", got %q", vals["vision"])
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadForModelSaveLocked()
	if err != nil {
		return nil, err
	}

	applyModelPatch := func(m *config.Model) {
		m.Model = vals["model"]
		m.BaseURL = vals["baseurl"]
		m.APIKey = vals["apikey"]
		m.APIType = vals["apitype"]
		if parsedCtxWindow != nil {
			m.ContextWindow = *parsedCtxWindow
		}
		if raw, ok := vals["reasoning_effort"]; ok {
			m.ReasoningEffort = strings.TrimSpace(raw)
		}
		if parsedVision != nil {
			m.Vision = *parsedVision
		}
		if raw, ok := vals["auth_header"]; ok {
			m.AuthHeader = strings.TrimSpace(raw)
		}
	}

	if cfg.Models == nil {
		cfg.Models = map[string]config.Model{}
	}
	if len(cfg.Agents.Items) == 0 {
		presetName := DefaultModelPreset
		if _, ok := cfg.Models[presetName]; !ok && len(cfg.Models) > 0 {
			names := make([]string, 0, len(cfg.Models))
			for k := range cfg.Models {
				names = append(names, k)
			}
			sort.Strings(names)
			presetName = names[0]
		}
		m, ok := cfg.Models[presetName]
		if !ok {
			m = defaultModelTemplate()
		}
		applyModelPatch(&m)
		cfg.Models[presetName] = m
		EnsureDefaultAgent(cfg)
	} else {
		targetID := strings.TrimSpace(agentID)
		if targetID == "" {
			targetID = cfg.Agents.Default
		}
		if targetID == "" {
			if _, ok := cfg.Agents.Items[DefaultAgentID]; ok {
				targetID = DefaultAgentID
			} else {
				ids := make([]string, 0, len(cfg.Agents.Items))
				for aid := range cfg.Agents.Items {
					ids = append(ids, aid)
				}
				sort.Strings(ids)
				targetID = ids[0]
			}
		}
		ag, exists := cfg.Agents.Items[targetID]
		if !exists {
			return nil, fmt.Errorf("agent %q not found in gateway config", targetID)
		}
		if cfg.Agents.Default == "" {
			cfg.Agents.Default = targetID
		}
		if ag.ModelOverride != nil {
			applyModelPatch(ag.ModelOverride)
		} else {
			presetName := ag.Model
			if presetName == "" {
				presetName = DefaultModelPreset
				ag.Model = presetName
			}
			m, ok := cfg.Models[presetName]
			if !ok {
				m = defaultModelTemplate()
			}
			applyModelPatch(&m)
			cfg.Models[presetName] = m
		}
		cfg.Agents.Items[targetID] = ag
	}

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return s.persistLocked(cfg)
}

// Patch 在持锁状态下读取当前配置、应用变更、校验并原子写回，随后刷新缓存与指纹。
// 宿主管理工具经此入口改配置：校验失败绝不落盘，错误原文返回给模型自行修正。
func (s *ConfigStore) Patch(mutate func(*GatewayConfig) error) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	if mutate == nil {
		return nil, fmt.Errorf("config patch function is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadOrTemplateLocked()
	if err != nil {
		return nil, err
	}
	if err := mutate(cfg); err != nil {
		return nil, err
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return s.persistLocked(cfg)
}

// loadOrTemplateLocked 读取已有完整配置，缺失时用默认模板（补齐 userid），调用方须持 s.mu。
func (s *ConfigStore) loadOrTemplateLocked() (*GatewayConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat gateway config: %w", err)
		}
		return DefaultGatewayConfig(uuid.NewString()), nil
	}
	cfg, err := LoadGatewayConfig(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.User.UserID) == "" {
		cfg.User.UserID = uuid.NewString()
	}
	return cfg, nil
}

// loadForModelSaveLocked 用于 /config 写回：允许修复尚未配置完整模型/Agent 的现有文件。调用方须持 s.mu。
func (s *ConfigStore) loadForModelSaveLocked() (*GatewayConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat gateway config: %w", err)
		}
		return DefaultGatewayConfig(uuid.NewString()), nil
	}
	cfg, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.User.UserID) == "" {
		cfg.User.UserID = uuid.NewString()
	}
	return cfg, nil
}

// persistLocked 原子写盘并刷新缓存与指纹，调用方须持 s.mu 且 cfg 已通过校验。
func (s *ConfigStore) persistLocked(cfg *GatewayConfig) (*GatewayConfig, error) {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal gateway config: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(s.opts.ConfigPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create config directory: %w", err)
	}
	if err := writeFileAtomic(s.opts.ConfigPath, data, 0o600); err != nil {
		return nil, err
	}
	s.refreshStampsLocked(cfg)
	s.current = cfg.Clone()
	s.loaded = true
	return cfg.Clone(), nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".gateway-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config file: %w", err)
	}
	cleanup = false
	return nil
}
