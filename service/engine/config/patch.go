package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v2"
)

// SaveModelFields 校验并保存模型配置字段：目标文件不存在时基于内置模板新建，
// 已存在时仅覆写传入字段并完整保留其余配置段（user/mcp/observability/auth_header 等）。
func SaveModelFields(path, defaultUserID string, vals map[string]string) error {
	for _, k := range []string{"model", "baseurl", "apikey", "apitype"} {
		if strings.TrimSpace(vals[k]) == "" {
			return fmt.Errorf("model config field %q is required", k)
		}
	}

	var cfg *Config
	if _, err := os.Stat(path); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("stat config file: %w", err)
		}
		cfg, err = LoadTemplate()
		if err != nil {
			return err
		}
		cfg.User.UserID = defaultUserID
	} else {
		cfg, err = LoadConfig(path)
		if err != nil {
			return err
		}
		if uid := strings.TrimSpace(cfg.User.UserID); uid == "" || uid == "{USERID}" {
			cfg.User.UserID = defaultUserID
		}
	}

	cfg.Model.Model = vals["model"]
	cfg.Model.BaseURL = vals["baseurl"]
	cfg.Model.APIKey = vals["apikey"]
	cfg.Model.APIType = vals["apitype"]

	if raw, ok := vals["contextwindow"]; ok {
		raw = strings.TrimSpace(raw)
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return fmt.Errorf("model.contextwindow must be a positive integer, got %q", raw)
		}
		cfg.Model.ContextWindow = n
	}

	if raw, ok := vals["reasoning_effort"]; ok {
		cfg.Model.ReasoningEffort = strings.TrimSpace(raw)
	}

	if raw, ok := vals["vision"]; ok {
		raw = strings.ToLower(strings.TrimSpace(raw))
		switch raw {
		case "":
		case "true":
			cfg.Model.Vision = true
		case "false":
			cfg.Model.Vision = false
		default:
			return fmt.Errorf("model.vision must be \"true\" or \"false\", got %q", vals["vision"])
		}
	}

	if raw, ok := vals["auth_header"]; ok {
		cfg.Model.AuthHeader = strings.TrimSpace(raw)
	}

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %v", err)
	}
	return os.WriteFile(path, data, 0600)
}
