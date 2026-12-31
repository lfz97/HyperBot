package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"HyperBot/service/fsutil"
)

// HTTPConfigStore 负责 adapters/http/config.json 的并发安全加载、校验与 0600 原子落盘。
type HTTPConfigStore struct {
	path string
	mu   sync.Mutex
}

// NewHTTPConfigStore 构造基于 adapters/http/config.json 的 HTTP 控制面配置存储。
func NewHTTPConfigStore(path string) *HTTPConfigStore {
	return &HTTPConfigStore{path: strings.TrimSpace(path)}
}

// Path 返回当前存储绑定的配置文件路径。
func (s *HTTPConfigStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Load 加载并校验 HTTP 配置文件；文件不存在时返回零值且不触盘，文件损坏或非法时直接报错。
func (s *HTTPConfigStore) Load() (HTTPConfig, error) {
	if s == nil || s.path == "" {
		return HTTPConfig{}, fmt.Errorf("http adapter config path is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := os.Stat(s.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HTTPConfig{}, nil
		}
		return HTTPConfig{}, fmt.Errorf("stat http adapter config: %w", err)
	}
	cfg, err := LoadHTTPConfigRaw(s.path)
	if err != nil {
		return HTTPConfig{}, err
	}
	if err := cfg.Validate(); err != nil {
		return HTTPConfig{}, fmt.Errorf("invalid http adapter config: %w", err)
	}
	return cfg, nil
}

// Ensure 加载 adapters/http/config.json，若缺失或 addr/token 为空则补齐默认值与随机令牌，
// 确保父目录为 0700 并以 0600 权限原子写盘。
func (s *HTTPConfigStore) Ensure() (HTTPConfig, error) {
	if s == nil || s.path == "" {
		return HTTPConfig{}, fmt.Errorf("http adapter config path is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	_, statErr := os.Stat(s.path)
	fileMissing := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !fileMissing {
		return HTTPConfig{}, fmt.Errorf("stat http adapter config: %w", statErr)
	}

	var cfg HTTPConfig
	if !fileMissing {
		loaded, err := LoadHTTPConfigRaw(s.path)
		if err != nil {
			return HTTPConfig{}, err
		}
		if err := loaded.Validate(); err != nil {
			return HTTPConfig{}, fmt.Errorf("invalid http adapter config: %w", err)
		}
		cfg = loaded
	}

	dirty := fileMissing
	if cfg.Addr == "" {
		cfg.Addr = DefaultHTTPAddr
		dirty = true
	}
	if cfg.Token == "" {
		tok, err := GenerateToken()
		if err != nil {
			return HTTPConfig{}, err
		}
		cfg.Token = tok
		dirty = true
	}

	if dirty {
		cfg.Normalize()
		if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
			return HTTPConfig{}, fmt.Errorf("create http adapter config directory: %w", err)
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return HTTPConfig{}, fmt.Errorf("marshal http adapter config: %w", err)
		}
		data = append(data, '\n')
		if err := fsutil.WriteFileAtomic(s.path, data, 0o600); err != nil {
			return HTTPConfig{}, err
		}
	}
	return cfg, nil
}
