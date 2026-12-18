package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"HyperBot/service/engine/config"
)

// ConfigStore 负责 gateway.json 与 agents/<id>/agent.json 包的加载、校验与原子写回。
type ConfigStore struct {
	opts StoreOptions

	mu       sync.Mutex
	current  *GatewayConfig // 发布后只读的不可变配置快照，仅整指针替换
	warnings []string
}

func (s *ConfigStore) configDir() string {
	dir := strings.TrimSpace(s.opts.ConfigDir)
	if dir == "" && strings.TrimSpace(s.opts.ConfigPath) != "" {
		dir = filepath.Dir(s.opts.ConfigPath)
	}
	return dir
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
	return slices.Clone(s.warnings)
}

func (s *ConfigStore) commitCatalogLocked(cfg *GatewayConfig, warnings []string) *GatewayConfig {
	s.current = cfg
	s.warnings = slices.Clone(warnings)
	return cfg.Clone()
}

func (s *ConfigStore) rescanAndCommitLocked(cfg *GatewayConfig) *GatewayConfig {
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	cfg.Agents = agents
	return s.commitCatalogLocked(cfg, warnings)
}

// BootstrapLoadResult 描述启动探测与首次目录扫描结果。
type BootstrapLoadResult struct {
	Config      *GatewayConfig
	Warnings    []string
	NeedsConfig bool
}

// Bootstrap 一次性探测 gateway.json、单次扫描 agents/ 目录，并区分未配模型（保留部分草稿供首次配置页预填）与语法/结构错误。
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
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	if len(agents) > 0 {
		cfg.Agents = agents
	}
	if !HasValidCoreModelConfig(cfg) {
		// 保留磁盘上已填的部分字段（如 model / baseurl）供首次配置表单预填
		s.current = cfg
		return BootstrapLoadResult{NeedsConfig: true}, nil
	}
	if err := cfg.Validate(); err != nil {
		return BootstrapLoadResult{}, fmt.Errorf("invalid gateway config: %w", err)
	}

	return BootstrapLoadResult{Config: s.commitCatalogLocked(cfg, warnings), Warnings: warnings}, nil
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

	cfg, warnings, err := loadDiskConfig(s.opts.ConfigPath)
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
	cloned := s.commitCatalogLocked(cfg, warnings)
	s.mu.Unlock()
	return cloned, nil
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

func (s *ConfigStore) snapshotOrLoadRaw() *GatewayConfig {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	cfg := s.current
	path := s.opts.ConfigPath
	s.mu.Unlock()
	if cfg == nil && strings.TrimSpace(path) != "" {
		if loaded, err := LoadGatewayConfigRaw(path); err == nil {
			cfg = loaded
		}
	}
	return cfg
}

type presetSaveMode int

const (
	presetSaveUpsert presetSaveMode = iota
	presetSaveCreate
	presetSaveUpdate
)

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

	cfg, err := s.loadGatewayFileLocked(mode != presetSaveUpsert)
	if err != nil {
		return nil, err
	}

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

	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	if len(agents) > 0 {
		cfg.Agents = agents
	}
	return s.persistLocked(cfg, warnings)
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

	cfg, err := s.loadGatewayFileLocked(true)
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

	return s.rescanAndCommitLocked(cfg), nil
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

	cfg, err := s.loadGatewayFileLocked(true)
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

	return s.rescanAndCommitLocked(cfg), nil
}

// loadGatewayFileLocked 读取已有宿主配置，文件不存在时回退默认模板，调用方须持 s.mu。
func (s *ConfigStore) loadGatewayFileLocked(validate bool) (*GatewayConfig, error) {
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
	if validate {
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("invalid gateway config: %w", err)
		}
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
	return s.commitCatalogLocked(cfg, warnings), nil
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
