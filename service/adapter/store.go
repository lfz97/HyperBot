package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/fsutil"
)

// StoreOptions 描述构建适配器配置存储所需的路径与运行期回调。
type StoreOptions struct {
	ConfigPath string
	// HasAgent 校验目标 Agent 是否存在（可选；未设置时仅校验 agentID 语法格式）。
	HasAgent func(agentID string) bool
	// OnNotice 在运行期 CRUD 完成后向宿主广播全局通知（可选）。
	OnNotice func(api.Notice)
}

// ConfigStore 负责 <HYPERBOT_HOME>/adapters.json 的并发安全加载、校验与 0600 原子写盘，
// 并直接实现 api.IMConfigClient 供 HTTP/SSE 控制面与 init 向导复用。
type ConfigStore struct {
	opts StoreOptions

	mu      sync.Mutex
	current *AdapterConfig
}

var _ api.IMConfigClient = (*ConfigStore)(nil)

// NewConfigStore 构造基于 adapters.json 的适配器配置存储。
func NewConfigStore(opts StoreOptions) *ConfigStore {
	return &ConfigStore{opts: opts}
}

// ConfigPath 返回当前存储绑定的 adapters.json 路径。
func (s *ConfigStore) ConfigPath() string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.opts.ConfigPath)
}

// Load 加载并校验 adapters.json；文件不存在时缓存空配置且不触盘，配置损坏时直接返回错误。
func (s *ConfigStore) Load() (*AdapterConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("adapter config path is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadFileLocked(true)
	if err != nil {
		return nil, err
	}
	s.current = cfg
	return cfg.Clone(), nil
}

// Snapshot 返回当前内存缓存的适配器配置副本（尚未加载时尝试从磁盘只读加载）。
func (s *ConfigStore) Snapshot() *AdapterConfig {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	cfg := s.current
	path := strings.TrimSpace(s.opts.ConfigPath)
	s.mu.Unlock()
	if cfg != nil {
		return cfg.Clone()
	}
	if path != "" {
		if loaded, err := LoadConfigRaw(path); err == nil {
			return loaded.Clone()
		}
	}
	return &AdapterConfig{}
}

// EnsureHTTPConfig 加载 adapters.json，若缺失或 http.addr/http.token 为空则补齐默认地址与随机令牌并 0600 原子写盘，
// 完整保留已有的 im 等其他适配器段。
func (s *ConfigStore) EnsureHTTPConfig() (HTTPConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return HTTPConfig{}, fmt.Errorf("adapter config path is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	_, statErr := os.Stat(s.opts.ConfigPath)
	fileMissing := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !fileMissing {
		return HTTPConfig{}, fmt.Errorf("stat adapter config: %w", statErr)
	}

	var cfg *AdapterConfig
	if fileMissing {
		cfg = &AdapterConfig{}
	} else {
		loaded, err := LoadConfigRaw(s.opts.ConfigPath)
		if err != nil {
			return HTTPConfig{}, err
		}
		if err := loaded.Validate(); err != nil {
			return HTTPConfig{}, fmt.Errorf("invalid adapter config: %w", err)
		}
		cfg = loaded
	}

	dirty := fileMissing
	if cfg.HTTP.Addr == "" {
		cfg.HTTP.Addr = DefaultHTTPAddr
		dirty = true
	}
	if cfg.HTTP.Token == "" {
		tok, err := GenerateToken()
		if err != nil {
			return HTTPConfig{}, err
		}
		cfg.HTTP.Token = tok
		dirty = true
	}

	if dirty {
		persisted, err := s.persistLocked(cfg)
		if err != nil {
			return HTTPConfig{}, err
		}
		return persisted.HTTP, nil
	}
	s.current = cfg
	return cfg.HTTP, nil
}

func (s *ConfigStore) emitNotice(kind, code string, params map[string]string) {
	if s == nil || s.opts.OnNotice == nil {
		return
	}
	s.opts.OnNotice(api.Notice{
		Kind:   kind,
		Code:   code,
		Params: params,
		SetAt:  time.Now(),
	})
}

func (s *ConfigStore) checkAgentExists(agentID string) error {
	if err := api.ValidateAgentID(agentID); err != nil {
		return err
	}
	if s.opts.HasAgent != nil && !s.opts.HasAgent(agentID) {
		return fmt.Errorf("agent %q not found", agentID)
	}
	return nil
}

func (s *ConfigStore) loadFileLocked(validate bool) (*AdapterConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat adapter config: %w", err)
		}
		return &AdapterConfig{}, nil
	}
	cfg, err := LoadConfigRaw(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if validate {
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("invalid adapter config: %w", err)
		}
	}
	return cfg, nil
}

func (s *ConfigStore) persistLocked(cfg *AdapterConfig) (*AdapterConfig, error) {
	cfg.Normalize()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal adapter config: %w", err)
	}
	data = append(data, '\n')

	if err := fsutil.WriteFileAtomic(s.opts.ConfigPath, data, 0o600); err != nil {
		return nil, err
	}
	s.current = cfg
	return cfg.Clone(), nil
}
