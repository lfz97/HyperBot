package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// DefaultConfigFile 是 TUI 客户端持久化的配置文件名（位于 <HYPERBOT_HOME>/tui.json）。
const DefaultConfigFile = "tui.json"

// Config 描述 TUI 客户端自身的身份与会话偏好配置，与服务端 gateway.json 解耦。
type Config struct {
	UserID    string `json:"userid"`
	LastAgent string `json:"last_agent,omitempty"`
}

// LoadOrCreateConfig 加载指定路径的 tui.json；文件缺失或 userid 为空时自动生成 UUID 并原子写盘。
// 若文件存在但 JSON 损坏，直接返回错误而不是静默覆盖。
func LoadOrCreateConfig(path string) (Config, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return Config{}, fmt.Errorf("tui config path is required")
	}

	var cfg Config
	raw, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse tui config %s: %w", path, err)
		}
		cfg.UserID = strings.TrimSpace(cfg.UserID)
		cfg.LastAgent = strings.TrimSpace(cfg.LastAgent)
		if cfg.UserID != "" {
			return cfg, nil
		}
	} else if !os.IsNotExist(err) {
		return Config{}, fmt.Errorf("read tui config %s: %w", path, err)
	}

	cfg.UserID = uuid.NewString()
	if err := writeTUIConfigAtomic(path, cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// SaveConfig 原子写回 TUI 客户端配置（如更新 last_agent）。
func SaveConfig(path string, cfg Config) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("tui config path is required")
	}
	cfg.UserID = strings.TrimSpace(cfg.UserID)
	cfg.LastAgent = strings.TrimSpace(cfg.LastAgent)
	if cfg.UserID == "" {
		return fmt.Errorf("tui config userid is required")
	}
	return writeTUIConfigAtomic(path, cfg)
}

func writeTUIConfigAtomic(path string, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tui config: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create tui config dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tui-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp tui config: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp tui config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp tui config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp tui config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename tui config: %w", err)
	}
	cleanup = false
	return nil
}
