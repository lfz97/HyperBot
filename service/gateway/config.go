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
	DefaultAgentsFolder = "agents"
	DefaultAgentFile    = "agent.json"
	DefaultSkillsFolder = "skills"
	DefaultLogFile      = "hyperbot.log"
	DefaultOutputFolder = "output"
	DefaultAgentID      = "main"
	DefaultModelPreset  = "default"
	PlaceholderAPIKey   = "your-api-key"
)

// GatewayConfig 描述 gateway.json 的宿主级配置模型与从 agents/ 扫描得到的 Agent 映射。
type GatewayConfig struct {
	User          UserConfig              `json:"user"`
	Observability config.Observability    `json:"observability"`
	Models        map[string]config.Model `json:"models"`
	DefaultAgent  string                  `json:"default_agent,omitempty"`
	Channels      map[string]any          `json:"channels,omitempty"`
	Bindings      []BindingConfig         `json:"bindings,omitempty"`

	// Agents 由磁盘 <ConfigDir>/agents/<id>/agent.json 扫描加载，不写入 gateway.json。
	Agents map[string]AgentConfig `json:"-"`
}

// UserConfig 描述网关默认用户标识。
type UserConfig struct {
	UserID string `json:"userid"`
}

// AgentConfig 描述单个具名 Agent 在 agents/<id>/agent.json 中的清单配置。
type AgentConfig struct {
	Name     string            `json:"name,omitempty"`
	Model    string            `json:"model,omitempty"`
	HttpMcp  []config.HttpMCP  `json:"http_mcp,omitempty"`
	StdinMcp []config.StdinMCP `json:"stdin_mcp,omitempty"`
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
		DefaultAgent: DefaultAgentID,
		Agents: map[string]AgentConfig{
			DefaultAgentID: {
				Name:  "HyperBot",
				Model: DefaultModelPreset,
			},
		},
		Channels: map[string]any{},
		Bindings: []BindingConfig{
			{Default: true, Agent: DefaultAgentID},
		},
	}
}

// LoadGatewayConfigRaw 读取并归一化 gateway.json，不扫描 agents/ 也不做完整校验，
// 供启动检查区分语法错误与未配模型参数。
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

func loadGatewayAndScan(path string, prev map[string]AgentConfig) (*GatewayConfig, []string, error) {
	cfg, err := LoadGatewayConfigRaw(path)
	if err != nil {
		return nil, nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid gateway config: %w", err)
	}
	agents, warnings := scanAgentsDir(filepath.Dir(path), cfg.Models, prev)
	cfg.Agents = agents
	cfg.DefaultAgent = resolveDefaultAgentID(cfg.DefaultAgent, agents)
	return cfg, warnings, nil
}

// LoadGatewayConfig 从磁盘加载 gateway.json，并扫描同级 agents/ 下的有效 Agent 目录。
func LoadGatewayConfig(path string) (*GatewayConfig, error) {
	cfg, _, err := loadGatewayAndScan(path, nil)
	return cfg, err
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

// Normalize 规范化网关配置中的所有字段并补齐模型与已加载 Agent 默认值。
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

	c.DefaultAgent = strings.TrimSpace(c.DefaultAgent)
	for id, ag := range c.Agents {
		NormalizeAgentConfig(&ag)
		c.Agents[id] = ag
	}

	for i := range c.Bindings {
		c.Bindings[i].Channel = strings.TrimSpace(c.Bindings[i].Channel)
		c.Bindings[i].Account = strings.TrimSpace(c.Bindings[i].Account)
		c.Bindings[i].ChatID = strings.TrimSpace(c.Bindings[i].ChatID)
		c.Bindings[i].PeerID = strings.TrimSpace(c.Bindings[i].PeerID)
		c.Bindings[i].Agent = strings.TrimSpace(c.Bindings[i].Agent)
	}
}

// Validate 校验宿主模型、绑定规则以及（当内存映射非空时）各 Agent 配置的语义一致性。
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

	for _, id := range sortedAgentIDs(c.Agents) {
		if err := ValidateAgentConfig(id, c.Agents[id], c.Models); err != nil {
			return err
		}
	}

	for i, b := range c.Bindings {
		if b.Agent == "" {
			return fmt.Errorf("bindings[%d]: agent is required", i)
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
	if c.Agents != nil {
		cp.Agents = make(map[string]AgentConfig, len(c.Agents))
		for id, ag := range c.Agents {
			cp.Agents[id] = cloneAgentConfig(ag)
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
		if ag, ok := c.Agents[agentID]; ok {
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

// ResolveAgentConfig 合并模型预设、约定目录与分层人设文件，生成供单个 Engine 使用的只读配置。
func (c *GatewayConfig) ResolveAgentConfig(agentID string, opts StoreOptions) (*config.Config, error) {
	if c == nil {
		return nil, fmt.Errorf("gateway config is nil")
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		agentID = resolveDefaultAgentID(c.DefaultAgent, c.Agents)
	}
	ag, ok := c.Agents[agentID]
	if !ok {
		return nil, fmt.Errorf("agent %q not found", agentID)
	}

	presetName := strings.TrimSpace(ag.Model)
	if presetName == "" {
		presetName = DefaultModelPreset
	}
	preset, ok := c.Models[presetName]
	if !ok {
		return nil, fmt.Errorf("agent %q references unknown model preset %q", agentID, presetName)
	}
	mdl := cloneModel(preset)
	NormalizeModel(&mdl)

	name := c.AgentDisplayName(agentID)
	p := resolveAgentPaths(agentID, opts)
	agentPrompt, err := assembleAgentPrompt(agentID, name, p)
	if err != nil {
		return nil, err
	}

	return &config.Config{
		AgentID:       agentID,
		AgentName:     name,
		DefaultUserID: c.User.UserID,
		Workspace:     p.workspace,
		DataDir:       p.dataDir,
		SkillDirs:     p.skillDirs,
		OutputDir:     strings.TrimSpace(opts.OutputDir),
		AgentPrompt:   agentPrompt,
		Model:         mdl,
		HttpMcp:       cloneHttpMCPs(ag.HttpMcp),
		StdinMcp:      cloneStdinMCPs(ag.StdinMcp),
	}, nil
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
	if len(cfg.Agents) > 0 {
		id := resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
		ag := cfg.Agents[id]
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
	return cfg.Models[defaultModelPresetFor(cfg.Models)], true
}

// EnsureDefaultAgent 在模型已配好但未加载任何 Agent 时生成默认 main Agent 并补齐 DefaultAgent 与 UserID，返回是否发生了补齐。
func EnsureDefaultAgent(cfg *GatewayConfig) bool {
	if cfg == nil || len(cfg.Agents) > 0 || len(cfg.Models) == 0 {
		return false
	}
	preset := defaultModelPresetFor(cfg.Models)
	cfg.DefaultAgent = DefaultAgentID
	cfg.Agents = map[string]AgentConfig{
		DefaultAgentID: {
			Name:  "HyperBot",
			Model: preset,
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

// ConfigStore 负责 gateway.json 与 agents/<id>/agent.json 包的加载、校验、原子写回与多文件变更探测。
type ConfigStore struct {
	opts StoreOptions

	mu       sync.Mutex
	current  *GatewayConfig
	warnings []string
	stamps   map[string]fileStamp
	loaded   bool
}

// fileStamp 是被监听文件的指纹。exists=false 也登记，这样「文件从无到有」同样能触发热重载。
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

func (s *ConfigStore) configDir() string {
	dir := strings.TrimSpace(s.opts.ConfigDir)
	if dir == "" && strings.TrimSpace(s.opts.ConfigPath) != "" {
		dir = filepath.Dir(s.opts.ConfigPath)
	}
	return dir
}

func agentWatchFiles(dir string) []string {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	return []string{
		filepath.Join(dir, DefaultAgentFile),
		filepath.Join(dir, PersonaSoulFile),
		filepath.Join(dir, PersonaAgentsFile),
		filepath.Join(dir, PersonaUserFile),
	}
}

func (s *ConfigStore) collectStamps(cfg *GatewayConfig) map[string]fileStamp {
	stamps := make(map[string]fileStamp)
	if p := strings.TrimSpace(s.opts.ConfigPath); p != "" {
		stamps[p] = statStamp(p)
	}
	configDir := s.configDir()
	if configDir != "" {
		globalUser := filepath.Join(configDir, PersonaUserFile)
		stamps[globalUser] = statStamp(globalUser)

		agentsRoot := filepath.Join(configDir, DefaultAgentsFolder)
		if entries, err := os.ReadDir(agentsRoot); err == nil {
			for _, entry := range entries {
				dirPath := filepath.Join(agentsRoot, entry.Name())
				if info, statErr := os.Stat(dirPath); statErr == nil && info.IsDir() {
					for _, p := range agentWatchFiles(dirPath) {
						stamps[p] = statStamp(p)
					}
				}
			}
		}
	}
	if cfg != nil && configDir != "" {
		for _, id := range sortedAgentIDs(cfg.Agents) {
			for _, p := range agentWatchFiles(agentDir(configDir, id)) {
				stamps[p] = statStamp(p)
			}
		}
	}
	return stamps
}

// refreshStampsLocked 重建指纹表，调用方须持 s.mu。
func (s *ConfigStore) refreshStampsLocked(cfg *GatewayConfig) {
	s.stamps = s.collectStamps(cfg)
}

func (s *ConfigStore) currentAgentsLocked() map[string]AgentConfig {
	if s.current == nil {
		return nil
	}
	return s.current.Agents
}

// NewConfigStore 构造基于 gateway.json 与 agents/ 目录的配置存储。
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

// Warnings 返回最近一次扫描/重载被忽略 Agent 目录的告警列表副本。
func (s *ConfigStore) Warnings() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.warnings) == 0 {
		return nil
	}
	return append([]string(nil), s.warnings...)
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

// Load 读取、校验并缓存 gateway.json 与 agents/<id>/agent.json，同时登记全部被监听文件指纹。
func (s *ConfigStore) Load() (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		return nil, fmt.Errorf("stat gateway config: %w", err)
	}
	cfg, warnings, err := loadGatewayAndScan(s.opts.ConfigPath, nil)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	s.refreshStampsLocked(cfg)
	s.loaded = true
	s.mu.Unlock()
	return cfg, nil
}

// LoadAndEnsureAgents 扫描 agents/ 目录；若没有任何有效 Agent 且 agents/main/agent.json 不存在，
// 自动生成默认 main 包与完整 gateway.json；若 main/agent.json 已存在但损坏，绝不覆盖直接返回错误。
func (s *ConfigStore) LoadAndEnsureAgents(rawCfg *GatewayConfig) (*GatewayConfig, []string, bool, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, nil, false, fmt.Errorf("gateway config path is not configured")
	}
	if rawCfg == nil {
		return nil, nil, false, fmt.Errorf("gateway config is nil")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg := rawCfg.Clone()
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, nil, false, fmt.Errorf("invalid gateway config: %w", err)
	}

	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models, nil)
	hadAgents := len(agents) > 0
	cfg.Agents = agents
	if !hadAgents {
		if _, err := s.ensureDefaultAgentOnDiskLocked(cfg, warnings); err != nil {
			return nil, warnings, false, err
		}
		cfg.DefaultAgent = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
		saved, err := s.persistLocked(cfg, warnings)
		if err != nil {
			return nil, warnings, false, err
		}
		return saved, warnings, false, nil
	}

	cfg.DefaultAgent = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	s.refreshStampsLocked(cfg)
	s.loaded = true
	return cfg.Clone(), warnings, true, nil
}

func (s *ConfigStore) ensureDefaultAgentOnDiskLocked(cfg *GatewayConfig, warnings []string) (bool, error) {
	if len(cfg.Agents) > 0 {
		return false, nil
	}
	configDir := s.configDir()
	mainPath := agentManifestPath(configDir, DefaultAgentID)
	if _, err := os.Stat(mainPath); err == nil {
		reason := strings.Join(warnings, "; ")
		if reason == "" {
			reason = "manifest validation failed"
		}
		return false, fmt.Errorf("no valid agents found (%s); fix %s and retry", reason, mainPath)
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("stat %s: %w", mainPath, err)
	}
	if !EnsureDefaultAgent(cfg) {
		return false, fmt.Errorf("no models configured to initialize default agent")
	}
	if err := writeAgentManifestAtomic(configDir, DefaultAgentID, cfg.Agents[DefaultAgentID]); err != nil {
		return false, err
	}
	return true, nil
}

// ReloadIfChanged 在任一被监听文件（gateway.json、agents/*/{agent.json,人设} 或全局 USER.md）变更时重载并校验配置；
// gateway.json 解析失败或全部 Agent 均不可用时保留已有快照与旧指纹，返回 changed=true, err!=nil 供下一轮重试。
func (s *ConfigStore) ReloadIfChanged() (*GatewayConfig, bool, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, false, nil
	}

	s.mu.Lock()
	loaded := s.loaded
	prev := s.stamps
	cur := s.current
	var prevAgents map[string]AgentConfig
	if cur != nil && len(cur.Agents) > 0 {
		prevAgents = make(map[string]AgentConfig, len(cur.Agents))
		for id, ag := range cur.Agents {
			prevAgents[id] = cloneAgentConfig(ag)
		}
	}
	s.mu.Unlock()

	if !loaded {
		if _, err := os.Stat(s.opts.ConfigPath); err != nil {
			if os.IsNotExist(err) {
				return nil, false, nil
			}
			return nil, true, fmt.Errorf("stat gateway config: %w", err)
		}
	} else {
		nowStamps := s.collectStamps(cur)
		changed := len(nowStamps) != len(prev)
		if !changed {
			for p, st := range nowStamps {
				if prev[p] != st {
					changed = true
					break
				}
			}
		}
		if !changed {
			return nil, false, nil
		}
	}

	cfg, warnings, err := loadGatewayAndScan(s.opts.ConfigPath, prevAgents)
	if err != nil {
		return nil, true, err
	}
	if len(cfg.Agents) == 0 {
		return nil, true, fmt.Errorf("no valid agents found in %s", filepath.Join(s.configDir(), DefaultAgentsFolder))
	}

	s.mu.Lock()
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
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

// SaveGatewayConfig 归一化、校验并原子写盘宿主配置（agents/ 按磁盘目录状态同步）。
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
	if len(cloned.Agents) == 0 {
		agents, warnings := scanAgentsDir(s.configDir(), cloned.Models, s.currentAgentsLocked())
		cloned.Agents = agents
		cloned.DefaultAgent = resolveDefaultAgentID(cloned.DefaultAgent, cloned.Agents)
		return s.persistLocked(cloned, warnings)
	}
	return s.persistLocked(cloned, s.warnings)
}

func defaultModelTemplate() config.Model {
	return DefaultGatewayConfig("").Models[DefaultModelPreset]
}

// ModelFields 返回指定 Agent 所属模型预设的 7 项表单字段；无缓存或文件时回退默认模板且不触盘写文件。
func (s *ConfigStore) ModelFields(agentID string) map[string]string {
	var cfg *GatewayConfig
	var configDir string
	if s != nil {
		s.mu.Lock()
		if s.current != nil {
			cfg = s.current.Clone()
		}
		path := s.opts.ConfigPath
		configDir = s.configDir()
		s.mu.Unlock()
		if cfg == nil && strings.TrimSpace(path) != "" {
			if loaded, err := LoadGatewayConfigRaw(path); err == nil {
				if agents, _ := scanAgentsDir(configDir, loaded.Models, nil); len(agents) > 0 {
					loaded.Agents = agents
					loaded.DefaultAgent = resolveDefaultAgentID(loaded.DefaultAgent, agents)
				}
				cfg = loaded
			}
		}
	}
	if cfg == nil {
		cfg = DefaultGatewayConfig("")
	}

	var preset string
	targetID := strings.TrimSpace(agentID)
	if targetID == "" {
		targetID = cfg.DefaultAgent
	}
	if len(cfg.Agents) > 0 {
		id := targetID
		if _, ok := cfg.Agents[id]; !ok {
			id = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
		}
		preset = cfg.Agents[id].Model
	} else if targetID != "" && configDir != "" {
		if ag, err := loadAgentManifest(agentManifestPath(configDir, targetID)); err == nil && ag.Model != "" {
			preset = ag.Model
		}
	}

	var m config.Model
	found := false
	if preset != "" {
		if pm, ok := cfg.Models[preset]; ok {
			m = pm
			found = true
		}
	}
	if !found && len(cfg.Models) > 0 {
		m = cfg.Models[defaultModelPresetFor(cfg.Models)]
		found = true
	}
	if !found {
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

// SaveModelFields 校验表单字段并原子写回 gateway.json 中目标 Agent 对应的模型预设；
// 当磁盘没有任何 Agent 包时同步生成默认 agents/main/agent.json，完整保留其余宿主段与各 Agent 清单。
func (s *ConfigStore) SaveModelFields(agentID string, vals map[string]string) (*GatewayConfig, error) {
	cfg, _, err := s.saveModelFields(agentID, vals)
	return cfg, err
}

func (s *ConfigStore) saveModelFields(agentID string, vals map[string]string) (*GatewayConfig, bool, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, false, fmt.Errorf("gateway config path is not configured")
	}
	for _, k := range []string{"model", "baseurl", "apikey", "apitype"} {
		if strings.TrimSpace(vals[k]) == "" {
			return nil, false, fmt.Errorf("model config field %q is required", k)
		}
	}
	if strings.TrimSpace(vals["apikey"]) == PlaceholderAPIKey {
		return nil, false, fmt.Errorf("model config field \"apikey\" must not use placeholder %q", PlaceholderAPIKey)
	}
	if err := ValidateAPIType(vals["apitype"]); err != nil {
		return nil, false, err
	}

	var parsedCtxWindow *int
	if raw, ok := vals["contextwindow"]; ok {
		raw = strings.TrimSpace(raw)
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return nil, false, fmt.Errorf("model.contextwindow must be a positive integer, got %q", raw)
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
			return nil, false, fmt.Errorf("model.vision must be \"true\" or \"false\", got %q", vals["vision"])
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadForModelSaveLocked()
	if err != nil {
		return nil, false, err
	}
	cfg.Agents = nil

	configDir := s.configDir()
	preAgents, _ := scanAgentsDir(configDir, cfg.Models, s.currentAgentsLocked())
	targetID := strings.TrimSpace(agentID)
	if len(preAgents) > 0 && targetID != "" {
		if _, ok := preAgents[targetID]; !ok {
			return nil, false, fmt.Errorf("agent %q not found", targetID)
		}
	}

	presetName := s.targetPresetForModelSaveLocked(configDir, cfg, targetID, preAgents)
	if cfg.Models == nil {
		cfg.Models = map[string]config.Model{}
	}
	m, ok := cfg.Models[presetName]
	if !ok {
		m = defaultModelTemplate()
	}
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
	cfg.Models[presetName] = m

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, false, err
	}

	agents, warnings := scanAgentsDir(configDir, cfg.Models, s.currentAgentsLocked())
	hadAgents := len(agents) > 0
	cfg.Agents = agents
	if !hadAgents {
		if _, err := s.ensureDefaultAgentOnDiskLocked(cfg, warnings); err != nil {
			return nil, false, err
		}
	}
	cfg.DefaultAgent = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)

	saved, err := s.persistLocked(cfg, warnings)
	if err != nil {
		return nil, hadAgents, err
	}
	return saved, hadAgents, nil
}

func (s *ConfigStore) targetPresetForModelSaveLocked(configDir string, cfg *GatewayConfig, targetID string, preAgents map[string]AgentConfig) string {
	id := targetID
	if id == "" {
		id = cfg.DefaultAgent
	}
	if id == "" && len(preAgents) > 0 {
		id = resolveDefaultAgentID(cfg.DefaultAgent, preAgents)
	}
	if id == "" && configDir != "" {
		if _, err := os.Stat(agentManifestPath(configDir, DefaultAgentID)); err == nil {
			id = DefaultAgentID
		}
	}
	if id != "" {
		if configDir != "" {
			if ag, err := loadAgentManifest(agentManifestPath(configDir, id)); err == nil && ag.Model != "" {
				return ag.Model
			}
		}
		if ag, ok := preAgents[id]; ok && ag.Model != "" {
			return ag.Model
		}
		if s.current != nil {
			if ag, ok := s.current.Agents[id]; ok && ag.Model != "" {
				return ag.Model
			}
		}
	}
	return defaultModelPresetFor(cfg.Models)
}

// CreateAgent 在 <ConfigDir>/agents/<agentID>/ 下先校验再原子写入 agent.json 与可选人设文件，绝不改写 gateway.json。
func (s *ConfigStore) CreateAgent(agentID string, ag AgentConfig, soul, rules string) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	if !agentIDPattern.MatchString(agentID) {
		return nil, fmt.Errorf("invalid agent id %q: must match %s", agentID, agentIDPattern.String())
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadOrTemplateLocked()
	if err != nil {
		return nil, err
	}
	configDir := s.configDir()
	manifestPath := agentManifestPath(configDir, agentID)
	if _, err := os.Stat(manifestPath); err == nil {
		return nil, fmt.Errorf("agent %q already exists; pick a different id (agents cannot be overwritten or deleted)", agentID)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("stat %s: %w", manifestPath, err)
	}

	cp := cloneAgentConfig(ag)
	if strings.TrimSpace(cp.Name) == "" {
		cp.Name = agentID
	}
	NormalizeAgentConfig(&cp)
	if _, ok := cfg.Models[cp.Model]; !ok {
		return nil, fmt.Errorf("unknown model preset %q; use gateway_list_agents to see the available presets", cp.Model)
	}
	if err := ValidateAgentConfig(agentID, cp, cfg.Models); err != nil {
		return nil, err
	}

	dir := agentDir(configDir, agentID)
	_, dirStatErr := os.Stat(dir)
	dirExisted := dirStatErr == nil
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create agent directory: %w", err)
	}
	cleanupOnErr := func() {
		if !dirExisted {
			_ = os.RemoveAll(dir)
		}
	}
	if err := writePersonaSeed(dir, soul, rules); err != nil {
		cleanupOnErr()
		return nil, err
	}
	if err := writeAgentManifestAtomic(configDir, agentID, cp); err != nil {
		cleanupOnErr()
		return nil, err
	}

	agents, warnings := scanAgentsDir(configDir, cfg.Models, s.currentAgentsLocked())
	cfg.Agents = agents
	cfg.DefaultAgent = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	s.refreshStampsLocked(cfg)
	s.loaded = true
	return cfg.Clone(), nil
}

// PatchAgent 读取目标 agents/<agentID>/agent.json，执行变更与校验后原子写回，绝不改写 gateway.json。
func (s *ConfigStore) PatchAgent(agentID string, mutate func(*AgentConfig) error) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	if !agentIDPattern.MatchString(agentID) {
		return nil, fmt.Errorf("invalid agent id %q: must match %s", agentID, agentIDPattern.String())
	}
	if mutate == nil {
		return nil, fmt.Errorf("agent patch function is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadOrTemplateLocked()
	if err != nil {
		return nil, err
	}
	configDir := s.configDir()
	ag, err := loadAgentManifest(agentManifestPath(configDir, agentID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("agent %q not found; use gateway_list_agents to see available agents", agentID)
		}
		return nil, fmt.Errorf("agent %q load %s: %w", agentID, DefaultAgentFile, err)
	}
	if err := mutate(&ag); err != nil {
		return nil, err
	}
	NormalizeAgentConfig(&ag)
	if err := ValidateAgentConfig(agentID, ag, cfg.Models); err != nil {
		return nil, err
	}
	if err := writeAgentManifestAtomic(configDir, agentID, ag); err != nil {
		return nil, err
	}

	agents, warnings := scanAgentsDir(configDir, cfg.Models, s.currentAgentsLocked())
	cfg.Agents = agents
	cfg.DefaultAgent = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	s.refreshStampsLocked(cfg)
	s.loaded = true
	return cfg.Clone(), nil
}

// loadOrTemplateLocked 读取已有宿主配置，缺失时用默认模板（补齐 userid），调用方须持 s.mu。
func (s *ConfigStore) loadOrTemplateLocked() (*GatewayConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat gateway config: %w", err)
		}
		cfg := DefaultGatewayConfig(uuid.NewString())
		cfg.Agents = nil
		return cfg, nil
	}
	cfg, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid gateway config: %w", err)
	}
	if strings.TrimSpace(cfg.User.UserID) == "" {
		cfg.User.UserID = uuid.NewString()
	}
	return cfg, nil
}

// loadForModelSaveLocked 用于 /config 写回：允许修复尚未配置完整模型的现有文件。调用方须持 s.mu。
func (s *ConfigStore) loadForModelSaveLocked() (*GatewayConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat gateway config: %w", err)
		}
		cfg := DefaultGatewayConfig(uuid.NewString())
		cfg.Agents = nil
		cfg.DefaultAgent = ""
		return cfg, nil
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

// persistLocked 原子写盘 gateway.json 并刷新缓存、告警与文件指纹，调用方须持 s.mu 且 cfg 已通过校验。
func (s *ConfigStore) persistLocked(cfg *GatewayConfig, warnings []string) (*GatewayConfig, error) {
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
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	s.refreshStampsLocked(cfg)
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
