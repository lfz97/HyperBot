package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
)

// modelPresetPattern 约束通过 UI 新增的模型预设别名：字母或数字开头，仅含字母/数字/点/下划线/短横，最长 64。
// 无空白字符，保证 `/model <preset>` 命令参数解析无歧义。
var modelPresetPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// channelNamePattern 约束 IM 渠道池别名：规则同 modelPresetPattern，保证 `/im <name>` 参数解析无歧义。
var channelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateModelPresetName 校验新增模型预设别名的格式合法性。
func ValidateModelPresetName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("preset name is required")
	}
	if !modelPresetPattern.MatchString(name) {
		return fmt.Errorf("invalid preset name %q (must match %s)", name, modelPresetPattern.String())
	}
	return nil
}

// ValidateIMChannelName 校验 IM 渠道别名的格式合法性。
func ValidateIMChannelName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("channel name is required")
	}
	if !channelNamePattern.MatchString(name) {
		return fmt.Errorf("invalid channel name %q (must match %s)", name, channelNamePattern.String())
	}
	return nil
}

// ResolveSecret 解析配置中的密钥值：支持字面量或 `${ENV_NAME}` 环境变量引用。
func ResolveSecret(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") {
		name := s[2 : len(s)-1]
		if envVarNamePattern.MatchString(name) {
			return strings.TrimSpace(os.Getenv(name))
		}
	}
	return s
}

const (
	DefaultConfigFolder = ".hyperbot"
	DefaultConfigFile   = "gateway.json"
	DefaultAgentsFolder = "agents"
	DefaultAgentFile    = "agent.json"
	DefaultAgentID      = "main"
	DefaultAgentName    = "HyperBot"
	DefaultSkillsFolder = "skills"
	DefaultStateFolder  = "state"
	DefaultCacheFolder  = "cache"
	DefaultLogsFolder   = "logs"
	DefaultModelPreset  = "default"
	PlaceholderAPIKey   = "your-api-key"
)

// IMChannelConfig 描述 gateway.json 中单个命名 IM 渠道的配置（扁平结构，按 Type 校验专属字段）。
type IMChannelConfig struct {
	Type       string   `json:"type"`
	Enabled    bool     `json:"enabled"`
	AppID      string   `json:"app_id,omitempty"`
	AppSecret  string   `json:"app_secret,omitempty"`
	BotToken   string   `json:"bot_token,omitempty"`
	Proxy      string   `json:"proxy,omitempty"`
	AllowUsers []string `json:"allow_users,omitempty"`
}

func isSecretEnvRef(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && envVarNamePattern.MatchString(s[2:len(s)-1])
}

func extractTelegramBotID(token string) string {
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return ""
	}
	id, secret, ok := strings.Cut(token, ":")
	if !ok || id == "" || secret == "" {
		return ""
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return ""
		}
	}
	return id
}

func validateIMProxyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid proxy URL %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("proxy URL %q must use http, https, socks5, or socks5h scheme", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("proxy URL %q must include a host", raw)
	}
	return nil
}

// RuntimeID 返回渠道在运行时的稳定主键（如 "qq:<app_id>"、"telegram:<bot_id>"）；缺少有效账号标识或类型不支持时返回空串。
func (c IMChannelConfig) RuntimeID() string {
	switch strings.ToLower(strings.TrimSpace(c.Type)) {
	case api.IMPlatformQQ:
		appID := strings.TrimSpace(c.AppID)
		if appID == "" {
			return ""
		}
		return api.IMPlatformQQ + ":" + appID
	case api.IMPlatformTelegram:
		botID := extractTelegramBotID(ResolveSecret(c.BotToken))
		if botID == "" {
			return ""
		}
		return api.IMPlatformTelegram + ":" + botID
	default:
		return ""
	}
}

// DisplayAccount 返回用于脱敏摘要展示的平台账号标识（永不暴露密钥）。
func (c IMChannelConfig) DisplayAccount() string {
	switch strings.ToLower(strings.TrimSpace(c.Type)) {
	case api.IMPlatformQQ:
		return strings.TrimSpace(c.AppID)
	case api.IMPlatformTelegram:
		if botID := extractTelegramBotID(ResolveSecret(c.BotToken)); botID != "" {
			return botID
		}
		if isSecretEnvRef(c.BotToken) {
			return strings.TrimSpace(c.BotToken)
		}
		return ""
	default:
		return ""
	}
}

// GatewayConfig 描述 gateway.json 的宿主级配置模型与从 agents/ 扫描得到的 Agent 映射。
type GatewayConfig struct {
	Observability config.Observability       `json:"observability"`
	Models        map[string]config.Model    `json:"models"`
	Channels      map[string]IMChannelConfig `json:"channels,omitempty"`
	IMBindings    map[string]string          `json:"im_bindings,omitempty"`

	// Agents 由磁盘 <ConfigDir>/agents/<id>/agent.json 扫描加载，不写入 gateway.json。
	Agents map[string]AgentConfig `json:"-"`
}

// AgentConfig 描述单个具名 Agent 在 agents/<id>/agent.json 中的清单配置。
type AgentConfig struct {
	Name     string            `json:"name,omitempty"`
	Model    string            `json:"model,omitempty"`
	HttpMcp  []config.HttpMCP  `json:"http_mcp,omitempty"`
	StdinMcp []config.StdinMCP `json:"stdin_mcp,omitempty"`
}

// StoreOptions 描述宿主向 ConfigStore 注入的路径基准。
type StoreOptions struct {
	ConfigPath string
	ConfigDir  string
	WorkDir    string
	OutputDir  string
}

// DefaultGatewayConfig 返回用于首次初始化或表单预填的内存默认网关配置。
func DefaultGatewayConfig() *GatewayConfig {
	maxView := config.DefaultMaxViewImages
	return &GatewayConfig{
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
				ReasoningEffort: "",
				Vision:          false,
				MaxViewImages:   &maxView,
				HttpTimeout:     3600,
			},
		},
	}
}

func isLegacyChannelsArrayFormat(data []byte) bool {
	var probe struct {
		Channels map[string]json.RawMessage `json:"channels"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return false
	}
	for _, raw := range probe.Channels {
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '[' {
			return true
		}
	}
	return false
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
		if isLegacyChannelsArrayFormat(data) {
			return nil, fmt.Errorf("failed to parse gateway config: legacy channels array format detected (e.g. channels.qq[]); migrate to named channels map + im_bindings or remove channels and reconfigure via /im in TUI")
		}
		return nil, fmt.Errorf("failed to parse gateway config: %w", err)
	}
	cfg.Normalize()
	return &cfg, nil
}

func loadDiskConfig(path string) (*GatewayConfig, []string, error) {
	cfg, err := LoadGatewayConfigRaw(path)
	if err != nil {
		return nil, nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid gateway config: %w", err)
	}
	agents, warnings := scanAgentsDir(filepath.Dir(path), cfg.Models)
	cfg.Agents = agents
	return cfg, warnings, nil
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

// Normalize 规范化网关配置中的所有字段并补齐模型、渠道与已加载 Agent 默认值。
func (c *GatewayConfig) Normalize() {
	if c == nil {
		return
	}
	c.Observability.Service = strings.TrimSpace(c.Observability.Service)
	c.Observability.Host = strings.TrimSpace(c.Observability.Host)
	c.Observability.Public = strings.TrimSpace(c.Observability.Public)
	c.Observability.Secret = strings.TrimSpace(c.Observability.Secret)

	for name, m := range c.Models {
		NormalizeModel(&m)
		c.Models[name] = m
	}

	for name, ch := range c.Channels {
		ch.Type = strings.ToLower(strings.TrimSpace(ch.Type))
		ch.AppID = strings.TrimSpace(ch.AppID)
		ch.AppSecret = strings.TrimSpace(ch.AppSecret)
		ch.BotToken = strings.TrimSpace(ch.BotToken)
		ch.Proxy = strings.TrimSpace(ch.Proxy)
		if len(ch.AllowUsers) > 0 {
			cleaned := make([]string, 0, len(ch.AllowUsers))
			for _, u := range ch.AllowUsers {
				if u = strings.TrimSpace(u); u != "" {
					cleaned = append(cleaned, u)
				}
			}
			if len(cleaned) == 0 {
				ch.AllowUsers = nil
			} else {
				ch.AllowUsers = cleaned
			}
		} else {
			ch.AllowUsers = nil
		}
		c.Channels[name] = ch
	}

	for agentID, chName := range c.IMBindings {
		c.IMBindings[agentID] = strings.TrimSpace(chName)
	}

	for id, ag := range c.Agents {
		NormalizeAgentConfig(&ag)
		c.Agents[id] = ag
	}
}

// Validate 校验宿主模型、渠道池、绑定关系以及（当内存映射非空时）各 Agent 配置的语义一致性。
func (c *GatewayConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("gateway config is nil")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Models)) {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("model preset key cannot be empty")
		}
		if err := ValidateModel(c.Models[name]); err != nil {
			return fmt.Errorf("models[%q]: %w", name, err)
		}
	}

	seenRuntimeID := make(map[string]string, len(c.Channels))
	for _, name := range slices.Sorted(maps.Keys(c.Channels)) {
		if err := ValidateIMChannelName(name); err != nil {
			return fmt.Errorf("channels[%q]: %w", name, err)
		}
		ch := c.Channels[name]
		switch ch.Type {
		case api.IMPlatformQQ:
			if ch.AppID != "" && strings.ContainsAny(ch.AppID, " \t\r\n") {
				return fmt.Errorf("channels[%q]: app_id must not contain whitespace", name)
			}
			if ch.Enabled {
				if ch.AppID == "" {
					return fmt.Errorf("channels[%q]: app_id is required", name)
				}
				if ch.AppSecret == "" {
					return fmt.Errorf("channels[%q]: app_secret is required", name)
				}
			}
		case api.IMPlatformTelegram:
			if ch.BotToken != "" && !isSecretEnvRef(ch.BotToken) && extractTelegramBotID(ch.BotToken) == "" {
				return fmt.Errorf("channels[%q]: bot_token must be <bot_id>:<secret> or ${ENV_VAR}", name)
			}
			if err := validateIMProxyURL(ch.Proxy); err != nil {
				return fmt.Errorf("channels[%q]: %w", name, err)
			}
			if ch.Enabled && ch.BotToken == "" {
				return fmt.Errorf("channels[%q]: bot_token is required", name)
			}
		default:
			return fmt.Errorf("channels[%q]: unsupported type %q", name, ch.Type)
		}
		if rid := ch.RuntimeID(); rid != "" {
			if prev, dup := seenRuntimeID[rid]; dup {
				switch ch.Type {
				case api.IMPlatformQQ:
					return fmt.Errorf("channels[%q]: duplicate app_id %q (already used by %q)", name, ch.AppID, prev)
				case api.IMPlatformTelegram:
					return fmt.Errorf("channels[%q]: duplicate bot_token %q (already used by %q)", name, ch.DisplayAccount(), prev)
				default:
					return fmt.Errorf("channels[%q]: duplicate runtime id %q (already used by %q)", name, rid, prev)
				}
			}
			seenRuntimeID[rid] = name
		}
	}

	seenChannelOwner := make(map[string]string, len(c.IMBindings))
	for _, agentID := range slices.Sorted(maps.Keys(c.IMBindings)) {
		if !agentIDPattern.MatchString(agentID) {
			return fmt.Errorf("im_bindings[%q]: invalid agent id (must match %s)", agentID, agentIDPattern.String())
		}
		chName := c.IMBindings[agentID]
		if chName == "" {
			return fmt.Errorf("im_bindings[%q]: channel name is required", agentID)
		}
		if _, ok := c.Channels[chName]; !ok {
			return fmt.Errorf("im_bindings[%q]: unknown channel %q", agentID, chName)
		}
		if owner, dup := seenChannelOwner[chName]; dup {
			return fmt.Errorf("im_bindings[%q]: channel %q is already bound to agent %q", agentID, chName, owner)
		}
		seenChannelOwner[chName] = agentID
	}

	for _, id := range sortedAgentIDs(c.Agents) {
		if err := ValidateAgentConfig(id, c.Agents[id], c.Models); err != nil {
			return err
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
			cp.Models[k] = m.Clone()
		}
	}
	if c.Channels != nil {
		cp.Channels = make(map[string]IMChannelConfig, len(c.Channels))
		for name, ch := range c.Channels {
			ch.AllowUsers = slices.Clone(ch.AllowUsers)
			cp.Channels[name] = ch
		}
	}
	if c.IMBindings != nil {
		cp.IMBindings = maps.Clone(c.IMBindings)
	}
	if c.Agents != nil {
		cp.Agents = make(map[string]AgentConfig, len(c.Agents))
		for id, ag := range c.Agents {
			cp.Agents[id] = cloneAgentConfig(ag)
		}
	}
	return &cp
}

func (a AgentConfig) modelPreset() string {
	if p := strings.TrimSpace(a.Model); p != "" {
		return p
	}
	return DefaultModelPreset
}

// AgentDisplayName 返回 Agent 的展示名（缺省回退为 id 本身）。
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
	return agentID
}

// ResolveAgentConfig 合并模型预设、约定目录与分层人设文件，生成供单个 Engine 使用的只读配置。
func (c *GatewayConfig) ResolveAgentConfig(agentID string, opts StoreOptions) (*config.Config, error) {
	if c == nil {
		return nil, fmt.Errorf("gateway config is nil")
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return nil, fmt.Errorf("agent id is required")
	}
	ag, ok := c.Agents[agentID]
	if !ok {
		return nil, fmt.Errorf("agent %q not found", agentID)
	}

	presetName := ag.modelPreset()
	preset, ok := c.Models[presetName]
	if !ok {
		return nil, fmt.Errorf("agent %q references unknown model preset %q", agentID, presetName)
	}
	mdl := preset.Clone()
	NormalizeModel(&mdl)

	name := c.AgentDisplayName(agentID)
	p := resolveAgentPaths(agentID, opts)
	agentPrompt, err := assembleAgentPrompt(agentID, name, p)
	if err != nil {
		return nil, err
	}
	workerPrompt, err := assembleWorkerPrompt(agentID, p)
	if err != nil {
		return nil, err
	}

	return &config.Config{
		AgentID:      agentID,
		AgentName:    name,
		Workspace:    p.workspace,
		DataDir:      p.dataDir,
		SkillDirs:    p.skillDirs,
		OutputDir:    strings.TrimSpace(opts.OutputDir),
		AgentPrompt:  agentPrompt,
		WorkerPrompt: workerPrompt,
		Model:        mdl,
		HttpMcp:      config.CloneHttpMCPs(ag.HttpMcp),
		StdinMcp:     config.CloneStdinMCPs(ag.StdinMcp),
	}, nil
}

// EmptyGatewayConfig 返回不含占位模型预设的空白宿主配置，供首次无配置文件启动与保存首模型使用。
func EmptyGatewayConfig() *GatewayConfig {
	return &GatewayConfig{
		Observability: DefaultGatewayConfig().Observability,
		Models:        map[string]config.Model{},
	}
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

// HasValidModels 检查网关配置中是否至少存在一个核心参数完备的可用模型预设。
func HasValidModels(cfg *GatewayConfig) bool {
	if cfg == nil {
		return false
	}
	return firstValidModelPreset(cfg.Models) != ""
}

// firstValidModelPreset 优先返回 DefaultModelPreset，否则按字典序返回首个核心参数完备的模型预设名。
func firstValidModelPreset(models map[string]config.Model) string {
	if len(models) == 0 {
		return ""
	}
	if m, ok := models[DefaultModelPreset]; ok && IsCoreModelConfigured(m) {
		return DefaultModelPreset
	}
	for _, name := range slices.Sorted(maps.Keys(models)) {
		if IsCoreModelConfigured(models[name]) {
			return name
		}
	}
	return ""
}

// HasValidCoreModelConfig 检查网关配置是否已具备可启动的核心模型配置。
func HasValidCoreModelConfig(cfg *GatewayConfig) bool {
	m, ok := resolveModelForCoreCheck(cfg)
	return ok && IsCoreModelConfigured(m)
}

func resolveModelForCoreCheck(cfg *GatewayConfig) (config.Model, bool) {
	if cfg == nil {
		return config.Model{}, false
	}
	if len(cfg.Agents) > 0 {
		ag := cfg.Agents[sortedAgentIDs(cfg.Agents)[0]]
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

// appendUniquePath 追加不重复的路径，保持优先级顺序。
func appendUniquePath(list []string, p string) []string {
	for _, existing := range list {
		if existing == p {
			return list
		}
	}
	return append(list, p)
}
