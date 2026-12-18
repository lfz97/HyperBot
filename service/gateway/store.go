package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"HyperBot/service/engine/config"
)

// ConfigStore 负责 gateway.json 与 agents/<id>/agent.json 包的加载、校验与原子写回。
type ConfigStore struct {
	opts StoreOptions

	mu       sync.Mutex
	current  *GatewayConfig
	warnings []string
}

func (s *ConfigStore) configDir() string {
	dir := strings.TrimSpace(s.opts.ConfigDir)
	if dir == "" && strings.TrimSpace(s.opts.ConfigPath) != "" {
		dir = filepath.Dir(s.opts.ConfigPath)
	}
	return dir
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

// BootstrapLoadResult 描述启动探测与首次目录扫描结果。
type BootstrapLoadResult struct {
	Config      *GatewayConfig
	Warnings    []string
	NeedsConfig bool
}

// Bootstrap 一次性探测 gateway.json、单次扫描 agents/ 目录，并区分未配模型（保留部分草稿供 /config 预填）与语法/结构错误。
func (s *ConfigStore) Bootstrap() (BootstrapLoadResult, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return BootstrapLoadResult{}, fmt.Errorf("gateway config path is not configured")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if os.IsNotExist(err) {
			return BootstrapLoadResult{NeedsConfig: true}, nil
		}
		return BootstrapLoadResult{}, fmt.Errorf("stat gateway config: %w", err)
	}

	cfg, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
	if err != nil {
		return BootstrapLoadResult{}, err
	}
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models, nil)
	if len(agents) > 0 {
		cfg.Agents = agents
	}
	if !HasValidCoreModelConfig(cfg) {
		// 保留磁盘上已填的部分字段（如 model / baseurl）供 /config 表单预填
		s.current = cfg.Clone()
		return BootstrapLoadResult{NeedsConfig: true}, nil
	}
	if err := cfg.Validate(); err != nil {
		return BootstrapLoadResult{}, fmt.Errorf("invalid gateway config: %w", err)
	}

	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	return BootstrapLoadResult{Config: cfg.Clone(), Warnings: warnings}, nil
}

// Reload 无条件重读磁盘上的 gateway.json 与 agents/ 目录，校验通过后更新内存快照与告警列表；
// gateway.json 解析/校验失败或全部 Agent 均不可用时保留已有快照，直接返回错误。
func (s *ConfigStore) Reload() (*GatewayConfig, error) {
	return s.reloadFromDisk(nil)
}

func (s *ConfigStore) reloadFromDisk(accept func(*GatewayConfig) error) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		return nil, fmt.Errorf("stat gateway config: %w", err)
	}

	s.mu.Lock()
	var prevAgents map[string]AgentConfig
	if s.current != nil && len(s.current.Agents) > 0 {
		prevAgents = make(map[string]AgentConfig, len(s.current.Agents))
		for id, ag := range s.current.Agents {
			prevAgents[id] = cloneAgentConfig(ag)
		}
	}
	s.mu.Unlock()

	cfg, warnings, err := loadGatewayAndScan(s.opts.ConfigPath, prevAgents)
	if err != nil {
		return nil, err
	}
	if len(cfg.Agents) == 0 {
		return nil, fmt.Errorf("no valid agents found in %s", filepath.Join(s.configDir(), DefaultAgentsFolder))
	}
	if accept != nil {
		if err := accept(cfg); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	s.mu.Unlock()
	return cfg, nil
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

func defaultModelTemplate() config.Model {
	return DefaultGatewayConfig().Models[DefaultModelPreset]
}

func formatModelFields(m config.Model) map[string]string {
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

// ModelPresetFields 返回指定模型预设名的 7 项可编辑表单字段；预设不存在时返回 (nil, false)。
func (s *ConfigStore) ModelPresetFields(preset string) (map[string]string, bool) {
	preset = strings.TrimSpace(preset)
	if preset == "" {
		return nil, false
	}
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
		return nil, false
	}
	m, ok := cfg.Models[preset]
	if !ok {
		return nil, false
	}
	return formatModelFields(m), true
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
				}
				cfg = loaded
			}
		}
	}
	if cfg == nil {
		cfg = DefaultGatewayConfig()
	}

	var preset string
	targetID := strings.TrimSpace(agentID)
	if targetID == "" {
		preset = defaultPresetForEmptyTarget(cfg, cfg.Agents)
	} else if len(cfg.Agents) > 0 {
		if ag, ok := cfg.Agents[targetID]; ok {
			preset = ag.Model
		} else {
			preset = defaultPresetForEmptyTarget(cfg, cfg.Agents)
		}
	} else if configDir != "" {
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

	return formatModelFields(m)
}

type presetSaveMode int

const (
	presetSaveUpsert presetSaveMode = iota
	presetSaveCreate
	presetSaveUpdate
)

type parsedModelFields struct {
	model           string
	baseURL         string
	apiKey          string
	apiType         string
	ctxWindow       *int
	hasReasoning    bool
	reasoningEffort string
	vision          *bool
	hasAuthHeader   bool
	authHeader      string
}

func parseModelFieldMap(vals map[string]string) (parsedModelFields, error) {
	for _, k := range []string{"model", "baseurl", "apikey", "apitype"} {
		if strings.TrimSpace(vals[k]) == "" {
			return parsedModelFields{}, fmt.Errorf("model config field %q is required", k)
		}
	}
	if strings.TrimSpace(vals["apikey"]) == PlaceholderAPIKey {
		return parsedModelFields{}, fmt.Errorf("model config field \"apikey\" must not use placeholder %q", PlaceholderAPIKey)
	}
	if err := ValidateAPIType(vals["apitype"]); err != nil {
		return parsedModelFields{}, err
	}

	out := parsedModelFields{
		model:   vals["model"],
		baseURL: vals["baseurl"],
		apiKey:  vals["apikey"],
		apiType: vals["apitype"],
	}
	if raw, ok := vals["contextwindow"]; ok {
		raw = strings.TrimSpace(raw)
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return parsedModelFields{}, fmt.Errorf("model.contextwindow must be a positive integer, got %q", raw)
		}
		out.ctxWindow = &n
	}
	if raw, ok := vals["reasoning_effort"]; ok {
		out.hasReasoning = true
		out.reasoningEffort = strings.TrimSpace(raw)
	}
	if raw, ok := vals["vision"]; ok {
		raw = strings.ToLower(strings.TrimSpace(raw))
		switch raw {
		case "":
		case "true":
			v := true
			out.vision = &v
		case "false":
			v := false
			out.vision = &v
		default:
			return parsedModelFields{}, fmt.Errorf("model.vision must be \"true\" or \"false\", got %q", vals["vision"])
		}
	}
	if raw, ok := vals["auth_header"]; ok {
		out.hasAuthHeader = true
		out.authHeader = strings.TrimSpace(raw)
	}
	return out, nil
}

func applyParsedModelFields(m *config.Model, parsed parsedModelFields) {
	m.Model = parsed.model
	m.BaseURL = parsed.baseURL
	m.APIKey = parsed.apiKey
	m.APIType = parsed.apiType
	if parsed.ctxWindow != nil {
		m.ContextWindow = *parsed.ctxWindow
	}
	if parsed.hasReasoning {
		m.ReasoningEffort = parsed.reasoningEffort
	}
	if parsed.vision != nil {
		m.Vision = *parsed.vision
	}
	if parsed.hasAuthHeader {
		m.AuthHeader = parsed.authHeader
	}
}

// saveModelPreset 校验表单字段并按预设名新增或更新 gateway.json 中的模型条目，完整保留其余宿主段与各 Agent 清单。
func (s *ConfigStore) saveModelPreset(presetName string, vals map[string]string, mode presetSaveMode) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	presetName = strings.TrimSpace(presetName)
	if mode == presetSaveCreate {
		if err := ValidateModelPresetName(presetName); err != nil {
			return nil, err
		}
	} else if presetName == "" {
		return nil, fmt.Errorf("model preset name is required")
	}
	parsed, err := parseModelFieldMap(vals)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var cfg *GatewayConfig
	if mode == presetSaveUpsert {
		cfg, err = s.loadForModelSaveLocked()
	} else {
		cfg, err = s.loadOrTemplateLocked()
	}
	if err != nil {
		return nil, err
	}
	cfg.Agents = nil

	if cfg.Models == nil {
		cfg.Models = map[string]config.Model{}
	}
	existing, exists := cfg.Models[presetName]
	switch mode {
	case presetSaveCreate:
		if exists {
			return nil, fmt.Errorf("model preset %q already exists", presetName)
		}
		existing = defaultModelTemplate()
		existing.AuthHeader = ""
		existing.ReasoningEffort = ""
	case presetSaveUpdate:
		if !exists {
			return nil, fmt.Errorf("unknown model preset %q", presetName)
		}
	case presetSaveUpsert:
		if !exists {
			existing = defaultModelTemplate()
		}
	}

	applyParsedModelFields(&existing, parsed)
	cfg.Models[presetName] = existing

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models, s.currentAgentsLocked())
	if len(agents) > 0 {
		cfg.Agents = agents
	}
	return s.persistLocked(cfg, warnings)
}

// saveModelFields 校验表单字段并原子写回 gateway.json 中目标 Agent 对应的模型预设，完整保留其余宿主段与各 Agent 清单。
func (s *ConfigStore) saveModelFields(agentID string, vals map[string]string) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	parsed, err := parseModelFieldMap(vals)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadForModelSaveLocked()
	if err != nil {
		return nil, err
	}
	cfg.Agents = nil

	configDir := s.configDir()
	preAgents, _ := scanAgentsDir(configDir, cfg.Models, s.currentAgentsLocked())
	targetID := strings.TrimSpace(agentID)
	if len(preAgents) > 0 && targetID != "" {
		if _, ok := preAgents[targetID]; !ok {
			return nil, fmt.Errorf("agent %q not found", targetID)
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
	applyParsedModelFields(&m, parsed)
	cfg.Models[presetName] = m

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	agents, warnings := scanAgentsDir(configDir, cfg.Models, s.currentAgentsLocked())
	if len(agents) > 0 {
		cfg.Agents = agents
	}

	saved, err := s.persistLocked(cfg, warnings)
	if err != nil {
		return nil, err
	}
	return saved, nil
}

func (s *ConfigStore) targetPresetForModelSaveLocked(configDir string, cfg *GatewayConfig, targetID string, preAgents map[string]AgentConfig) string {
	if targetID == "" {
		return defaultPresetForEmptyTarget(cfg, preAgents)
	}
	if configDir != "" {
		if ag, err := loadAgentManifest(agentManifestPath(configDir, targetID)); err == nil && ag.Model != "" {
			return ag.Model
		}
	}
	if ag, ok := preAgents[targetID]; ok && ag.Model != "" {
		return ag.Model
	}
	if s.current != nil {
		if ag, ok := s.current.Agents[targetID]; ok && ag.Model != "" {
			return ag.Model
		}
	}
	return defaultModelPresetFor(cfg.Models)
}

// CreateAgent 在 <ConfigDir>/agents/<agentID>/ 下先校验再原子写入 agent.json 与可选人设文件，绝不改写 gateway.json。
func (s *ConfigStore) CreateAgent(agentID string, ag AgentConfig, soul, rules, worker string) (*GatewayConfig, error) {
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
	if err := writePersonaSeed(dir, soul, rules, worker); err != nil {
		cleanupOnErr()
		return nil, err
	}
	if err := writeAgentManifestAtomic(configDir, agentID, cp); err != nil {
		cleanupOnErr()
		return nil, err
	}

	agents, warnings := scanAgentsDir(configDir, cfg.Models, s.currentAgentsLocked())
	cfg.Agents = agents
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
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
	s.current = cfg.Clone()
	s.warnings = append([]string(nil), warnings...)
	return cfg.Clone(), nil
}

// loadOrTemplateLocked 读取已有宿主配置，缺失时用默认模板，调用方须持 s.mu。
func (s *ConfigStore) loadOrTemplateLocked() (*GatewayConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat gateway config: %w", err)
		}
		return DefaultGatewayConfig(), nil
	}
	cfg, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid gateway config: %w", err)
	}
	return cfg, nil
}

// loadForModelSaveLocked 用于 /config 写回：允许修复尚未配置完整模型的现有文件。调用方须持 s.mu。
func (s *ConfigStore) loadForModelSaveLocked() (*GatewayConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat gateway config: %w", err)
		}
		return DefaultGatewayConfig(), nil
	}
	cfg, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// persistLocked 原子写盘 gateway.json 并刷新缓存与告警，调用方须持 s.mu 且 cfg 已通过校验。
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
