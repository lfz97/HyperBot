package gateway

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/layout"
	"HyperBot/service/sqlitex"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ConfigStore 负责 gateway/gateway.db（models、mcp_servers、agents、agent_mcps）
// 与可选 gateway/observability.json 的并发安全读写与快照缓存。
type ConfigStore struct {
	opts StoreOptions

	mu      sync.Mutex
	db      *gorm.DB
	closed  bool
	current *GatewayConfig // 发布后只读的不可变配置快照，仅整指针替换
}

func (s *ConfigStore) homeDir() string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.opts.HomeDir)
}

// NewConfigStore 构造基于 gateway/gateway.db 的配置存储。
func NewConfigStore(opts StoreOptions) *ConfigStore {
	if strings.TrimSpace(opts.DBPath) == "" && strings.TrimSpace(opts.HomeDir) != "" {
		opts.DBPath = layout.NewHome(opts.HomeDir).GatewayDB()
	}
	opts.DBPath = strings.TrimSpace(opts.DBPath)
	opts.HomeDir = strings.TrimSpace(opts.HomeDir)
	return &ConfigStore{opts: opts}
}

// DBPath 返回当前存储绑定的 gateway.db 路径。
func (s *ConfigStore) DBPath() string {
	if s == nil {
		return ""
	}
	return s.opts.DBPath
}

// Options 返回 StoreOptions 副本。
func (s *ConfigStore) Options() StoreOptions {
	if s == nil {
		return StoreOptions{}
	}
	return s.opts
}

// Close 幂等关闭底层 SQLite 连接池。
func (s *ConfigStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	db := s.db
	s.db = nil
	s.closed = true
	s.mu.Unlock()
	return sqlitex.Close(db)
}

// Warnings 保留空实现（SQLite 强约束后不再有被静默忽略的损坏目录告警）。
func (s *ConfigStore) Warnings() []string { return nil }

func (s *ConfigStore) ensureDBLocked() (*gorm.DB, error) {
	if s == nil || s.opts.DBPath == "" {
		return nil, fmt.Errorf("gateway db path is not configured")
	}
	if s.closed {
		return nil, fmt.Errorf("gateway config store is closed")
	}
	if s.db != nil {
		return s.db, nil
	}
	db, err := openGatewayDB(s.opts.DBPath)
	if err != nil {
		return nil, err
	}
	s.db = db
	return db, nil
}

func (s *ConfigStore) commitCatalogLocked(cfg *GatewayConfig) *GatewayConfig {
	s.current = cfg
	return cfg.Clone()
}

func (s *ConfigStore) commitCatalog(cfg *GatewayConfig) *GatewayConfig {
	s.mu.Lock()
	cloned := s.commitCatalogLocked(cfg)
	s.mu.Unlock()
	return cloned
}

// BootstrapLoadResult 描述启动加载结果。
type BootstrapLoadResult struct {
	Config   *GatewayConfig
	Warnings []string
}

// LoadOrInit 打开 gateway/gateway.db 并加载模型、MCP、Agent 与可选 observability.json：
// - gateway.db 不存在时自动建表并以空模型池就绪；
// - 存在可用模型且 agents 表为空时自动插入默认 main Agent；
// - gateway.db 或 observability.json 损坏时直接返回 error（绝不静默覆盖）。
func (s *ConfigStore) LoadOrInit() (BootstrapLoadResult, error) {
	if s == nil || s.opts.DBPath == "" {
		return BootstrapLoadResult{}, fmt.Errorf("gateway db path is not configured")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	db, err := s.ensureDBLocked()
	if err != nil {
		return BootstrapLoadResult{}, err
	}
	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return BootstrapLoadResult{}, err
	}
	if HasValidModels(cfg) && len(cfg.Agents) == 0 {
		if err := s.ensureDefaultAgentLocked(db, cfg, defaultModelPresetFor(cfg.Models)); err != nil {
			return BootstrapLoadResult{}, err
		}
		cfg, err = s.loadFromDBLocked(db)
		if err != nil {
			return BootstrapLoadResult{}, err
		}
	}
	return BootstrapLoadResult{Config: s.commitCatalogLocked(cfg)}, nil
}

func (s *ConfigStore) ensureDefaultAgentLocked(db *gorm.DB, cfg *GatewayConfig, preferredPreset string) error {
	preset := strings.TrimSpace(preferredPreset)
	if m, ok := cfg.Models[preset]; !ok || !IsCoreModelConfigured(m) {
		preset = firstValidModelPreset(cfg.Models)
	}
	if preset == "" {
		return nil
	}
	row := gatewayAgentRow{
		ID:          DefaultAgentID,
		Name:        DefaultAgentName,
		ModelPreset: preset,
		UpdatedAt:   time.Now().UTC(),
	}
	if err := db.Omit(clause.Associations).Create(&row).Error; err != nil {
		return fmt.Errorf("create default %s agent: %w", DefaultAgentID, err)
	}
	if homeDir := s.homeDir(); homeDir != "" {
		if err := os.MkdirAll(layout.NewHome(homeDir).Agent(DefaultAgentID).Dir(), 0o755); err != nil {
			return fmt.Errorf("create default %s agent directory: %w", DefaultAgentID, err)
		}
	}
	return nil
}

func (s *ConfigStore) loadFromDBLocked(db *gorm.DB) (*GatewayConfig, error) {
	obsPath := layout.NewHome(s.homeDir()).ObservabilityConfig()
	obs, err := LoadObservabilityConfig(obsPath)
	if err != nil {
		return nil, err
	}

	var modelRows []gatewayModelRow
	if err := db.Order("preset ASC").Find(&modelRows).Error; err != nil {
		return nil, fmt.Errorf("load gateway models: %w", err)
	}
	var mcpRows []gatewayMCPRow
	if err := db.Order("id ASC").Find(&mcpRows).Error; err != nil {
		return nil, fmt.Errorf("load gateway mcp servers: %w", err)
	}
	var agentRows []gatewayAgentRow
	if err := db.Order("id ASC").Find(&agentRows).Error; err != nil {
		return nil, fmt.Errorf("load gateway agents: %w", err)
	}
	var linkRows []gatewayAgentMCPRow
	if err := db.Order("agent_id ASC, position ASC, mcp_id ASC").Find(&linkRows).Error; err != nil {
		return nil, fmt.Errorf("load gateway agent_mcps: %w", err)
	}

	cfg := &GatewayConfig{
		Observability: obs,
		Models:        make(map[string]config.Model, len(modelRows)),
		MCPs:          make(map[string]config.MCPServer, len(mcpRows)),
		Agents:        make(map[string]AgentConfig, len(agentRows)),
	}
	for _, row := range modelRows {
		cfg.Models[row.Preset] = decodeGatewayModelRow(row)
	}
	for _, row := range mcpRows {
		srv, err := decodeGatewayMCPRow(row)
		if err != nil {
			return nil, err
		}
		cfg.MCPs[row.ID] = srv
	}
	linksByAgent := make(map[string][]string, len(agentRows))
	for _, link := range linkRows {
		linksByAgent[link.AgentID] = append(linksByAgent[link.AgentID], link.MCPID)
	}
	for _, row := range agentRows {
		cfg.Agents[row.ID] = AgentConfig{
			Name:  row.Name,
			Model: row.ModelPreset,
			MCPs:  linksByAgent[row.ID],
		}
	}

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid gateway config: %w", err)
	}
	return cfg, nil
}

// Reload 从 gateway.db 与 observability.json 重新加载并提交内存快照。
func (s *ConfigStore) Reload() (*GatewayConfig, error) {
	cfg, err := s.readDBForReload(nil)
	if err != nil {
		return nil, err
	}
	return s.commitCatalog(cfg), nil
}

// readDBForReload 读取并校验数据库与 observability.json，但不提交 s.current，
// 以便网关先完成忙碌校验与引擎驱逐后再提交快照，避免失败时 store 与 gateway 撕裂。
func (s *ConfigStore) readDBForReload(accept func(*GatewayConfig) error) (*GatewayConfig, error) {
	s.mu.Lock()
	db, err := s.ensureDBLocked()
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	cfg, err := s.loadFromDBLocked(db)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if len(cfg.Agents) == 0 {
		return nil, fmt.Errorf("no agents configured in %s", s.opts.DBPath)
	}
	if accept != nil {
		if err := accept(cfg); err != nil {
			return nil, err
		}
	}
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

func (s *ConfigStore) snapshotOrLoadDB() *GatewayConfig {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil {
		return s.current.Clone()
	}
	if s.closed || s.opts.DBPath == "" {
		return nil
	}
	if s.db == nil {
		if _, err := os.Stat(s.opts.DBPath); err != nil {
			return nil
		}
	}
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil
	}
	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil
	}
	return cfg
}

// SaveModel 校验并写入单个模型预设（不自动创建默认 main Agent），供程序化写入与测试使用。
func (s *ConfigStore) SaveModel(preset string, m config.Model) (*GatewayConfig, error) {
	preset = strings.TrimSpace(preset)
	if err := ValidateModelPresetName(preset); err != nil {
		return nil, err
	}
	cp := m.Clone()
	NormalizeModel(&cp)
	if err := ValidateModel(cp); err != nil {
		return nil, fmt.Errorf("models[%q]: %w", preset, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}
	row := encodeGatewayModelRow(preset, cp, time.Now().UTC())
	if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
		return nil, fmt.Errorf("save model preset %q: %w", preset, err)
	}
	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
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

// saveModelPresetAndBindAgent 在单事务内新增预设并绑定到指定 Agent（若尚无任何 Agent 则创建默认 main）。
func (s *ConfigStore) saveModelPresetAndBindAgent(preset string, fields map[string]string, bindAgentID string) (*GatewayConfig, bool, error) {
	var bound bool
	cfg, err := s.saveModelPresetWithBind(preset, fields, presetSaveCreate, bindAgentID, &bound)
	return cfg, bound, err
}

func (s *ConfigStore) saveModelPreset(preset string, fields map[string]string, mode presetSaveMode) (*GatewayConfig, error) {
	return s.saveModelPresetInternal(preset, fields, mode, "")
}

func (s *ConfigStore) saveModelPresetInternal(preset string, fields map[string]string, mode presetSaveMode, bindAgentID string) (*GatewayConfig, error) {
	return s.saveModelPresetWithBind(preset, fields, mode, bindAgentID, nil)
}

func (s *ConfigStore) saveModelPresetWithBind(preset string, fields map[string]string, mode presetSaveMode, bindAgentID string, boundOut *bool) (*GatewayConfig, error) {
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
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	var createdDefaultAgent bool
	var bound bool
	err = db.Transaction(func(tx *gorm.DB) error {
		var existing gatewayModelRow
		findErr := tx.Where("preset = ?", preset).First(&existing).Error
		exists := findErr == nil
		if findErr != nil && !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return findErr
		}

		var modelCfg config.Model
		switch mode {
		case presetSaveCreate:
			if exists {
				return fmt.Errorf("model preset %q already exists", preset)
			}
			modelCfg = defaultModelTemplate()
		case presetSaveUpdate:
			if !exists {
				return fmt.Errorf("unknown model preset %q", preset)
			}
			modelCfg = decodeGatewayModelRow(existing)
		case presetSaveUpsert:
			if exists {
				modelCfg = decodeGatewayModelRow(existing)
			} else {
				modelCfg = defaultModelTemplate()
			}
		}

		applyParsedModelFields(&modelCfg, parsed)
		NormalizeModel(&modelCfg)
		if err := ValidateModel(modelCfg); err != nil {
			return fmt.Errorf("models[%q]: %w", preset, err)
		}

		row := encodeGatewayModelRow(preset, modelCfg, now)
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
			return fmt.Errorf("save model preset %q: %w", preset, err)
		}

		var agentCount int64
		if err := tx.Model(&gatewayAgentRow{}).Count(&agentCount).Error; err != nil {
			return err
		}
		if mode == presetSaveCreate && bindAgentID != "" && agentCount > 0 {
			if err := api.ValidateAgentID(bindAgentID); err != nil {
				return err
			}
			res := tx.Model(&gatewayAgentRow{}).Where("id = ?", bindAgentID).Updates(map[string]any{
				"model_preset": preset,
				"updated_at":   now,
			})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return fmt.Errorf("agent %q not found", bindAgentID)
			}
			bound = true
		} else if agentCount == 0 {
			var modelRows []gatewayModelRow
			if err := tx.Order("preset ASC").Find(&modelRows).Error; err != nil {
				return err
			}
			models := make(map[string]config.Model, len(modelRows))
			for _, mr := range modelRows {
				models[mr.Preset] = decodeGatewayModelRow(mr)
			}
			defPreset := preset
			if m, ok := models[defPreset]; !ok || !IsCoreModelConfigured(m) {
				defPreset = firstValidModelPreset(models)
			}
			if defPreset != "" {
				agRow := gatewayAgentRow{
					ID:          DefaultAgentID,
					Name:        DefaultAgentName,
					ModelPreset: defPreset,
					UpdatedAt:   now,
				}
				if err := tx.Omit(clause.Associations).Create(&agRow).Error; err != nil {
					return fmt.Errorf("create default %s agent: %w", DefaultAgentID, err)
				}
				createdDefaultAgent = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if createdDefaultAgent {
		if homeDir := s.homeDir(); homeDir != "" {
			if err := os.MkdirAll(layout.NewHome(homeDir).Agent(DefaultAgentID).Dir(), 0o755); err != nil {
				return nil, fmt.Errorf("create default %s agent directory: %w", DefaultAgentID, err)
			}
		}
	}
	if boundOut != nil {
		*boundOut = bound
	}
	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
}

// DeleteModelPreset 删除未被任何 Agent 引用的模型预设。
func (s *ConfigStore) DeleteModelPreset(preset string) (*GatewayConfig, error) {
	preset = strings.TrimSpace(preset)
	if preset == "" {
		return nil, fmt.Errorf("model preset name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}

	err = db.Transaction(func(tx *gorm.DB) error {
		var existing gatewayModelRow
		if err := tx.Where("preset = ?", preset).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("unknown model preset %q", preset)
			}
			return err
		}
		var refs []string
		if err := tx.Model(&gatewayAgentRow{}).Where("model_preset = ?", preset).Order("id ASC").Pluck("id", &refs).Error; err != nil {
			return err
		}
		if len(refs) > 0 {
			return fmt.Errorf("model preset %q is still referenced by agents (%s); switch them first", preset, strings.Join(refs, ", "))
		}
		return tx.Where("preset = ?", preset).Delete(&gatewayModelRow{}).Error
	})
	if err != nil {
		return nil, err
	}
	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
}

// CreateAgent 在 gateway.db 写入新 Agent 与有序 MCP 引用，并初始化 agents/<id>/ 与可选人设文件。
func (s *ConfigStore) CreateAgent(agentID string, ag AgentConfig, soul, rules, worker string) (*GatewayConfig, error) {
	agentID = strings.TrimSpace(agentID)
	if err := api.ValidateAgentID(agentID); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}

	cp := cloneAgentConfig(ag)
	if strings.TrimSpace(cp.Name) == "" {
		cp.Name = agentID
	}
	NormalizeAgentConfig(&cp)

	homeDir := s.homeDir()
	var dir string
	var dirExisted bool
	var dirCreated bool
	cleanupOnErr := func() {
		if dirCreated && !dirExisted && dir != "" {
			_ = os.RemoveAll(dir)
		}
	}

	now := time.Now().UTC()
	err = db.Transaction(func(tx *gorm.DB) error {
		var existing gatewayAgentRow
		if err := tx.Where("id = ?", agentID).First(&existing).Error; err == nil {
			return fmt.Errorf("agent %q already exists; pick a different id", agentID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		if err := validateAgentRefsTx(tx, agentID, cp); err != nil {
			return err
		}

		if homeDir != "" {
			dir = layout.NewHome(homeDir).Agent(agentID).Dir()
			if _, statErr := os.Stat(dir); statErr == nil {
				dirExisted = true
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create agent directory: %w", err)
			}
			dirCreated = !dirExisted
			if err := writePersonaSeed(dir, soul, rules, worker); err != nil {
				return err
			}
		}

		agRow := gatewayAgentRow{
			ID:          agentID,
			Name:        cp.Name,
			ModelPreset: cp.Model,
			UpdatedAt:   now,
		}
		if err := tx.Omit(clause.Associations).Create(&agRow).Error; err != nil {
			return err
		}
		return insertAgentMCPsTx(tx, agentID, cp.MCPs)
	})
	if err != nil {
		cleanupOnErr()
		return nil, err
	}

	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
}

// PatchAgent 在单事务内读取、修改、校验并写回目标 Agent 及其有序 MCP 引用。
func (s *ConfigStore) PatchAgent(agentID string, mutate func(*AgentConfig) error) (*GatewayConfig, error) {
	agentID = strings.TrimSpace(agentID)
	if err := api.ValidateAgentID(agentID); err != nil {
		return nil, err
	}
	if mutate == nil {
		return nil, fmt.Errorf("agent patch function is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	err = db.Transaction(func(tx *gorm.DB) error {
		var row gatewayAgentRow
		if err := tx.Where("id = ?", agentID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("agent %q not found; use %s to see available agents", agentID, GatewayListAgentsToolName)
			}
			return err
		}
		var links []gatewayAgentMCPRow
		if err := tx.Where("agent_id = ?", agentID).Order("position ASC, mcp_id ASC").Find(&links).Error; err != nil {
			return err
		}
		mcps := make([]string, 0, len(links))
		for _, l := range links {
			mcps = append(mcps, l.MCPID)
		}
		ag := AgentConfig{
			Name:  row.Name,
			Model: row.ModelPreset,
			MCPs:  mcps,
		}
		if err := mutate(&ag); err != nil {
			return err
		}
		NormalizeAgentConfig(&ag)
		if err := validateAgentRefsTx(tx, agentID, ag); err != nil {
			return err
		}
		if err := tx.Model(&gatewayAgentRow{}).Where("id = ?", agentID).Updates(map[string]any{
			"name":         ag.Name,
			"model_preset": ag.Model,
			"updated_at":   now,
		}).Error; err != nil {
			return err
		}
		if err := tx.Where("agent_id = ?", agentID).Delete(&gatewayAgentMCPRow{}).Error; err != nil {
			return err
		}
		return insertAgentMCPsTx(tx, agentID, ag.MCPs)
	})
	if err != nil {
		return nil, err
	}

	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
}

// DeleteAgent 从 gateway.db 删除指定 Agent（级联清理 agent_mcps），保留磁盘上的 agents/<id>/ 数据目录。
// 拒绝删除最后一个剩余 Agent。
func (s *ConfigStore) DeleteAgent(agentID string) (*GatewayConfig, error) {
	agentID = strings.TrimSpace(agentID)
	if err := api.ValidateAgentID(agentID); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}

	err = db.Transaction(func(tx *gorm.DB) error {
		var row gatewayAgentRow
		if err := tx.Where("id = ?", agentID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("agent %q not found", agentID)
			}
			return err
		}
		var count int64
		if err := tx.Model(&gatewayAgentRow{}).Count(&count).Error; err != nil {
			return err
		}
		if count <= 1 {
			return fmt.Errorf("cannot delete the last remaining agent %q", agentID)
		}
		return tx.Where("id = ?", agentID).Delete(&gatewayAgentRow{}).Error
	})
	if err != nil {
		return nil, err
	}

	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
}

// UpsertMCPServer 在 gateway.db 的 mcp_servers 表中原子新增或更新单个具名 MCP 服务。
func (s *ConfigStore) UpsertMCPServer(id string, mutate func(existing *config.MCPServer, exists bool) (config.MCPServer, error)) (*GatewayConfig, error) {
	id = strings.TrimSpace(id)
	if err := ValidateMCPID(id); err != nil {
		return nil, err
	}
	if mutate == nil {
		return nil, fmt.Errorf("mcp mutate function is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	err = db.Transaction(func(tx *gorm.DB) error {
		var existingRow gatewayMCPRow
		findErr := tx.Where("id = ?", id).First(&existingRow).Error
		exists := findErr == nil
		if findErr != nil && !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return findErr
		}
		var existingPtr *config.MCPServer
		if exists {
			decoded, err := decodeGatewayMCPRow(existingRow)
			if err != nil {
				return err
			}
			cp := decoded.Clone()
			existingPtr = &cp
		}
		srv, err := mutate(existingPtr, exists)
		if err != nil {
			return err
		}
		NormalizeMCPServer(&srv)
		if err := ValidateMCPServer(id, srv); err != nil {
			return err
		}
		row, err := encodeGatewayMCPRow(id, srv, now)
		if err != nil {
			return err
		}
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
	})
	if err != nil {
		return nil, err
	}

	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
}

// RemoveMCPServer 从 gateway.db 中移除未被任何 Agent 引用的 MCP 服务。
func (s *ConfigStore) RemoveMCPServer(id string) (*GatewayConfig, error) {
	id = strings.TrimSpace(id)
	if err := ValidateMCPID(id); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.ensureDBLocked()
	if err != nil {
		return nil, err
	}

	err = db.Transaction(func(tx *gorm.DB) error {
		var existing gatewayMCPRow
		if err := tx.Where("id = ?", id).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("MCP server %q not found", id)
			}
			return err
		}
		var refs []string
		if err := tx.Model(&gatewayAgentMCPRow{}).Where("mcp_id = ?", id).Order("agent_id ASC").Pluck("agent_id", &refs).Error; err != nil {
			return err
		}
		if len(refs) > 0 {
			return fmt.Errorf("MCP server %q is still referenced by agents (%s); detach it with %s first", id, strings.Join(refs, ", "), GatewayUpdateAgentToolName)
		}
		return tx.Where("id = ?", id).Delete(&gatewayMCPRow{}).Error
	})
	if err != nil {
		return nil, err
	}

	cfg, err := s.loadFromDBLocked(db)
	if err != nil {
		return nil, err
	}
	return s.commitCatalogLocked(cfg), nil
}

func validateAgentRefsTx(tx *gorm.DB, agentID string, ag AgentConfig) error {
	var modelRow gatewayModelRow
	if err := tx.Where("preset = ?", ag.Model).First(&modelRow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("unknown model preset %q; use %s to see the available presets", ag.Model, GatewayListAgentsToolName)
		}
		return err
	}
	modelCfg := decodeGatewayModelRow(modelRow)
	if err := ValidateModel(modelCfg); err != nil {
		return fmt.Errorf("agent %q: %w", agentID, err)
	}
	for _, mcpID := range ag.MCPs {
		if err := ValidateMCPID(mcpID); err != nil {
			return fmt.Errorf("agent %q: %w", agentID, err)
		}
		var mcpRow gatewayMCPRow
		if err := tx.Where("id = ?", mcpID).First(&mcpRow).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("agent %q: unknown MCP server %q", agentID, mcpID)
			}
			return err
		}
	}
	return nil
}

func insertAgentMCPsTx(tx *gorm.DB, agentID string, mcps []string) error {
	for i, mcpID := range slices.Clone(mcps) {
		link := gatewayAgentMCPRow{
			AgentID:  agentID,
			MCPID:    mcpID,
			Position: i,
		}
		if err := tx.Omit(clause.Associations).Create(&link).Error; err != nil {
			return err
		}
	}
	return nil
}
