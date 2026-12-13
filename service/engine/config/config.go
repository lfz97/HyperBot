package config

import (
	"fmt"
	"gopkg.in/yaml.v2"
	"os"
)

type User struct {
	UserID string `yaml:"userid"`
}

type Config struct {
	HttpMcp       []HttpMCP     `yaml:"http_mcp"`
	StdinMcp      []StdinMCP    `yaml:"stdin_mcp"`
	Model         Model         `yaml:"model"`
	User          User          `yaml:"user"`
	Observability Observability `yaml:"observability"`
}

func LoadConfig(path string) (*Config, error) {
	YamlConfig := Config{}
	yamlFile, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %v", err)
	}
	err = yaml.Unmarshal(yamlFile, &YamlConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config file: %v", err)
	}
	YamlConfig.Normalize()
	return &YamlConfig, nil
}

// LoadTemplate 从内置模板解析默认配置并执行规范化（不触碰磁盘）。
func LoadTemplate() (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal([]byte(Template), &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config template: %v", err)
	}
	cfg.Normalize()
	return &cfg, nil
}

// Normalize 规范化全局配置并填充默认值。
func (c *Config) Normalize() {
	c.Model.Normalize()
}

// Validate 校验全局配置在运行期的有效性。
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("config is nil")
	}
	return c.Model.Validate()
}

// ReasoningEffortPtr 未配置（空串）返回 nil：框架对 nil 不下发 reasoning_effort 字段。
func (m *Model) ReasoningEffortPtr() *string {
	if m.ReasoningEffort == "" {
		return nil
	}
	return &m.ReasoningEffort
}
