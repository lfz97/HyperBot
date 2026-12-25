package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/fsutil"
	"HyperBot/service/layout"
)

// ConfigStore 负责 gateway.json 与 agents/<id>/agent.json 包的加载、校验与原子写回。
type ConfigStore struct {
	opts StoreOptions

	mu       sync.Mutex
	current  *GatewayConfig // 发布后只读的不可变配置快照，仅整指针替换
	warnings []string
}

func (s *ConfigStore) homeDir() string {
	dir := strings.TrimSpace(s.opts.HomeDir)
	if dir == "" && strings.TrimSpace(s.opts.ConfigPath) != "" {
		dir = filepath.Dir(s.opts.ConfigPath)
	}
	return dir
}

// NewConfigStore 构造基于 gateway.json 与 agents/ 目录的配置存储。
func NewConfigStore(opts StoreOptions) *ConfigStore {
	if opts.ConfigPath == "" && opts.HomeDir != "" {
		opts.ConfigPath = layout.NewHome(opts.HomeDir).GatewayConfig()
	}
	if opts.HomeDir == "" && opts.ConfigPath != "" {
		opts.HomeDir = filepath.Dir(opts.ConfigPath)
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
	agents, warnings := scanAgentsDir(s.homeDir(), cfg.Models, cfg.MCPs)
	cfg.Agents = agents
	return s.commitCatalogLocked(cfg, warnings)
}

// BootstrapLoadResult 描述启动加载与首次目录扫描结果。
type BootstrapLoadResult struct {
	Config   *GatewayConfig
	Warnings []string
}

// LoadOrInit 一次性加载 gateway.json、mcp.json 与 agents/ 目录：
// - gateway.json 不存在时以空白模型池进入就绪态（绝不写出含占位符的半成品文件）；
// - 存在可用模型且 agents/ 下无任何 agent.json 时自动落盘默认 agents/main/agent.json；
// - gateway.json / mcp.json 语法或结构错误直接返回 error（绝不静默覆盖）。
func (s *ConfigStore) LoadOrInit() (BootstrapLoadResult, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return BootstrapLoadResult{}, fmt.Errorf("gateway config path is not configured")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var cfg *GatewayConfig
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return BootstrapLoadResult{}, fmt.Errorf("stat gateway config: %w", err)
		}
		cfg = EmptyGatewayConfig()
	} else {
		loaded, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
		if err != nil {
			return BootstrapLoadResult{}, err
		}
		if err := loaded.Validate(); err != nil {
			return BootstrapLoadResult{}, fmt.Errorf("invalid gateway config: %w", err)
		}
		cfg = loaded
	}

	homeDir := s.homeDir()
	mcps, err := loadMCPFile(homeDir)
	if err != nil {
		return BootstrapLoadResult{}, err
	}
	cfg.MCPs = mcps

	agents, warnings := scanAgentsDir(homeDir, cfg.Models, cfg.MCPs)
	if len(agents) > 0 {
		cfg.Agents = agents
	}
	if HasValidModels(cfg) && !hasAnyAgentManifest(homeDir) {
		if err := s.ensureDefaultAgentLocked(cfg, defaultModelPresetFor(cfg.Models)); err != nil {
			return BootstrapLoadResult{}, err
		}
		agents, warnings = scanAgentsDir(homeDir, cfg.Models, cfg.MCPs)
		cfg.Agents = agents
	}

	return BootstrapLoadResult{Config: s.commitCatalogLocked(cfg, warnings), Warnings: warnings}, nil
}

// ensureDefaultAgentLocked 在尚未存在任何 agent.json 时原子写入默认 agents/main/agent.json。
// 调用方须持 s.mu 且已确认 HasValidModels(cfg) 与 !hasAnyAgentManifest(homeDir)。
func (s *ConfigStore) ensureDefaultAgentLocked(cfg *GatewayConfig, preferredPreset string) error {
	homeDir := s.homeDir()
	if homeDir == "" || hasAnyAgentManifest(homeDir) {
		return nil
	}
	preset := strings.TrimSpace(preferredPreset)
	if m, ok := cfg.Models[preset]; !ok || !IsCoreModelConfigured(m) {
		preset = firstValidModelPreset(cfg.Models)
	}
	if preset == "" {
		return nil
	}
	ag := AgentConfig{
		Name:  DefaultAgentName,
		Model: preset,
	}
	NormalizeAgentConfig(&ag)
	if err := writeAgentManifestAtomic(homeDir, DefaultAgentID, ag); err != nil {
		return fmt.Errorf("create default %s agent: %w", DefaultAgentID, err)
	}
	return nil
}

type diskReloadState struct {
	cfg      *GatewayConfig
	warnings []string
}

// Reload 无条件重读磁盘上的 gateway.json 与 agents/ 目录，校验通过后更新内存快照与告警列表；
// gateway.json 解析/校验失败或全部 Agent 均不可用时保留已有快照，直接返回错误。
func (s *ConfigStore) Reload() (*GatewayConfig, error) {
	st, err := s.readDiskForReload(nil)
	if err != nil {
		return nil, err
	}
	return s.commitLoaded(st), nil
}

// readDiskForReload 读取并校验磁盘配置，但不提交 s.current/s.warnings，
// 以便网关先完成忙碌校验与引擎驱逐后再提交快照，避免失败时 store 与 gateway 撕裂。
func (s *ConfigStore) readDiskForReload(accept func(*GatewayConfig) error) (diskReloadState, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return diskReloadState{}, fmt.Errorf("gateway config path is not configured")
	}
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		return diskReloadState{}, fmt.Errorf("stat gateway config: %w", err)
	}

	cfg, warnings, err := loadDiskConfig(s.opts.ConfigPath)
	if err != nil {
		return diskReloadState{}, err
	}
	if len(cfg.Agents) == 0 {
		return diskReloadState{}, fmt.Errorf("no valid agents found in %s", layout.NewHome(s.homeDir()).AgentsDir())
	}
	if accept != nil {
		if err := accept(cfg); err != nil {
			return diskReloadState{}, err
		}
	}
	return diskReloadState{cfg: cfg, warnings: warnings}, nil
}

func (s *ConfigStore) commitLoaded(st diskReloadState) *GatewayConfig {
	s.mu.Lock()
	cloned := s.commitCatalogLocked(st.cfg, st.warnings)
	s.mu.Unlock()
	return cloned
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

// UpsertModelPreset 校验并新增或更新指定模型预设，且在无任何 Agent 时自动创建默认 main Agent（供 init 命令使用）。
func (s *ConfigStore) UpsertModelPreset(preset string, fields map[string]string) (*GatewayConfig, error) {
	return s.saveModelPresetInternal(preset, fields, presetSaveUpsert, "")
}

// saveModelPresetAndBindAgent 在单次锁与单次目录扫描内新增预设并绑定到指定 Agent（若尚无任何 Agent 则创建默认 main）。
func (s *ConfigStore) saveModelPresetAndBindAgent(preset string, fields map[string]string, bindAgentID string) (*GatewayConfig, bool, error) {
	var bound bool
	cfg, err := s.saveModelPresetWithBind(preset, fields, presetSaveCreate, bindAgentID, &bound)
	return cfg, bound, err
}

// saveModelPreset 校验表单字段并按预设名新增或更新 gateway.json 中的模型条目，完整保留其余宿主段与各 Agent 清单。
// 当磁盘上尚无任何 agent.json 且保存后存在有效模型时，自动创建默认 agents/main/agent.json 指向当前预设。
func (s *ConfigStore) saveModelPreset(preset string, fields map[string]string, mode presetSaveMode) (*GatewayConfig, error) {
	return s.saveModelPresetInternal(preset, fields, mode, "")
}

func (s *ConfigStore) saveModelPresetInternal(preset string, fields map[string]string, mode presetSaveMode, bindAgentID string) (*GatewayConfig, error) {
	return s.saveModelPresetWithBind(preset, fields, mode, bindAgentID, nil)
}

func (s *ConfigStore) saveModelPresetWithBind(preset string, fields map[string]string, mode presetSaveMode, bindAgentID string, boundOut *bool) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	preset = strings.TrimSpace(preset)
	bindAgentID = strings.TrimSpace(bindAgentID)
	if mode == presetSaveCreate || mode == presetSaveUpsert {
		if err := ValidateModelPresetName(preset); err != nil {
			return nil, err
		}
	} else if preset == "" {
		return nil, fmt.Errorf("model preset name is required")
	}
	parsed, err := parseModelFieldMap(fields)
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
	modelCfg, exists := cfg.Models[preset]
	switch mode {
	case presetSaveCreate:
		if exists {
			return nil, fmt.Errorf("model preset %q already exists", preset)
		}
		modelCfg = defaultModelTemplate()
	case presetSaveUpdate:
		if !exists {
			return nil, fmt.Errorf("unknown model preset %q", preset)
		}
	case presetSaveUpsert:
		if !exists {
			modelCfg = defaultModelTemplate()
		}
	}

	applyParsedModelFields(&modelCfg, parsed)
	cfg.Models[preset] = modelCfg

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	homeDir := s.homeDir()
	hasAgents := hasAnyAgentManifest(homeDir)
	var bindManifest *AgentConfig
	if mode == presetSaveCreate && bindAgentID != "" && hasAgents {
		if err := api.ValidateAgentID(bindAgentID); err != nil {
			return nil, err
		}
		ag, err := loadAgentManifest(layout.NewHome(homeDir).Agent(bindAgentID).Config())
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("agent %q not found", bindAgentID)
			}
			return nil, fmt.Errorf("agent %q load %s: %w", bindAgentID, layout.AgentConfigFile, err)
		}
		ag.Model = preset
		NormalizeAgentConfig(&ag)
		if err := ValidateAgentConfig(bindAgentID, ag, cfg.Models, cfg.MCPs); err != nil {
			return nil, err
		}
		bindManifest = &ag
	} else if HasValidModels(cfg) && !hasAgents {
		if err := s.ensureDefaultAgentLocked(cfg, preset); err != nil {
			return nil, err
		}
	}

	if bindManifest != nil {
		if err := s.writeGatewayFileLocked(cfg); err != nil {
			return nil, err
		}
		if err := writeAgentManifestAtomic(homeDir, bindAgentID, *bindManifest); err != nil {
			return nil, err
		}
		if boundOut != nil {
			*boundOut = true
		}
		return s.rescanAndCommitLocked(cfg), nil
	}

	agents, warnings := scanAgentsDir(homeDir, cfg.Models, cfg.MCPs)
	if len(agents) > 0 {
		cfg.Agents = agents
	}
	return s.persistLocked(cfg, warnings)
}

// CreateAgent 在 <HomeDir>/agents/<agentID>/ 下先校验再原子写入 agent.json 与可选人设文件，绝不改写 gateway.json。
func (s *ConfigStore) CreateAgent(agentID string, ag AgentConfig, soul, rules, worker string) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	if err := api.ValidateAgentID(agentID); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, err
	}
	homeDir := s.homeDir()
	agentLayout := layout.NewHome(homeDir).Agent(agentID)
	manifestPath := agentLayout.Config()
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
		return nil, fmt.Errorf("unknown model preset %q; use %s to see the available presets", cp.Model, GatewayListAgentsToolName)
	}
	if err := ValidateAgentConfig(agentID, cp, cfg.Models, cfg.MCPs); err != nil {
		return nil, err
	}

	dir := agentLayout.Dir()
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
	if err := writeAgentManifestAtomic(homeDir, agentID, cp); err != nil {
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
	if err := api.ValidateAgentID(agentID); err != nil {
		return nil, err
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
	homeDir := s.homeDir()
	ag, err := loadAgentManifest(layout.NewHome(homeDir).Agent(agentID).Config())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("agent %q not found; use %s to see available agents", agentID, GatewayListAgentsToolName)
		}
		return nil, fmt.Errorf("agent %q load %s: %w", agentID, layout.AgentConfigFile, err)
	}
	if err := mutate(&ag); err != nil {
		return nil, err
	}
	NormalizeAgentConfig(&ag)
	if err := ValidateAgentConfig(agentID, ag, cfg.Models, cfg.MCPs); err != nil {
		return nil, err
	}
	if err := writeAgentManifestAtomic(homeDir, agentID, ag); err != nil {
		return nil, err
	}

	return s.rescanAndCommitLocked(cfg), nil
}

// UpsertMCPServer 在 <HomeDir>/mcp.json 中原子新增或更新单个具名 MCP 服务，绝不改写 gateway.json 或 agent.json。
func (s *ConfigStore) UpsertMCPServer(id string, mutate func(existing *config.MCPServer, exists bool) (config.MCPServer, error)) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	id = strings.TrimSpace(id)
	if err := ValidateMCPID(id); err != nil {
		return nil, err
	}
	if mutate == nil {
		return nil, fmt.Errorf("mcp mutate function is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, err
	}
	if cfg.MCPs == nil {
		cfg.MCPs = map[string]config.MCPServer{}
	}
	var existingPtr *config.MCPServer
	existing, exists := cfg.MCPs[id]
	if exists {
		cp := existing.Clone()
		existingPtr = &cp
	}
	srv, err := mutate(existingPtr, exists)
	if err != nil {
		return nil, err
	}
	NormalizeMCPServer(&srv)
	if err := ValidateMCPServer(id, srv); err != nil {
		return nil, err
	}
	cfg.MCPs[id] = srv
	if err := writeMCPFileAtomic(s.homeDir(), cfg.MCPs); err != nil {
		return nil, err
	}
	return s.rescanAndCommitLocked(cfg), nil
}

// RemoveMCPServer 从 <HomeDir>/mcp.json 中移除未被任何 Agent 引用的 MCP 服务，绝不改写 gateway.json 或 agent.json。
func (s *ConfigStore) RemoveMCPServer(id string) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	id = strings.TrimSpace(id)
	if err := ValidateMCPID(id); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, err
	}
	if _, exists := cfg.MCPs[id]; !exists {
		return nil, fmt.Errorf("MCP server %q not found in %s", id, layout.MCPConfigFile)
	}
	homeDir := s.homeDir()
	agents, _ := scanAgentsDir(homeDir, cfg.Models, cfg.MCPs)
	var refs []string
	for _, agentID := range sortedAgentIDs(agents) {
		if slices.Contains(agents[agentID].MCPs, id) {
			refs = append(refs, agentID)
		}
	}
	if len(refs) > 0 {
		return nil, fmt.Errorf("MCP server %q is still referenced by agents (%s); detach it with %s first", id, strings.Join(refs, ", "), GatewayUpdateAgentToolName)
	}
	delete(cfg.MCPs, id)
	if err := writeMCPFileAtomic(homeDir, cfg.MCPs); err != nil {
		return nil, err
	}
	return s.rescanAndCommitLocked(cfg), nil
}

// loadGatewayFileLocked 读取已有宿主配置及 mcp.json，gateway.json 不存在时返回空白模型配置（不注入占位符预设），调用方须持 s.mu。
func (s *ConfigStore) loadGatewayFileLocked(validate bool) (*GatewayConfig, error) {
	var cfg *GatewayConfig
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat gateway config: %w", err)
		}
		cfg = EmptyGatewayConfig()
	} else {
		loaded, err := LoadGatewayConfigRaw(s.opts.ConfigPath)
		if err != nil {
			return nil, err
		}
		if validate {
			if err := loaded.Validate(); err != nil {
				return nil, fmt.Errorf("invalid gateway config: %w", err)
			}
		}
		cfg = loaded
	}
	mcps, err := loadMCPFile(s.homeDir())
	if err != nil {
		return nil, err
	}
	cfg.MCPs = mcps
	return cfg, nil
}

// writeGatewayFileLocked 将已校验的 cfg 原子写盘到 gateway.json，调用方须持 s.mu。
func (s *ConfigStore) writeGatewayFileLocked(cfg *GatewayConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal gateway config: %w", err)
	}
	data = append(data, '\n')
	return fsutil.WriteFileAtomic(s.opts.ConfigPath, data, 0o600)
}

// persistLocked 原子写盘 gateway.json 并刷新缓存与告警，调用方须持 s.mu 且 cfg 已通过校验。
func (s *ConfigStore) persistLocked(cfg *GatewayConfig, warnings []string) (*GatewayConfig, error) {
	if err := s.writeGatewayFileLocked(cfg); err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg, warnings), nil
}
