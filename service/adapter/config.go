package adapter

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const (
	// DefaultConfigFile 是所有外围接入适配器（HTTP/SSE 控制面、IM 渠道等）的统一配置文件名（位于 <HYPERBOT_HOME>/adapters.json）。
	DefaultConfigFile = "adapters.json"
	// DefaultHTTPAddr 是 Gin HTTP/SSE 控制面适配器的默认监听地址。
	DefaultHTTPAddr = "127.0.0.1:18789"
)

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// HTTPConfig 描述持久化于 adapters.json 中 "http" 段的 Gin HTTP/SSE 控制面监听地址与鉴权令牌配置。
type HTTPConfig struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

// AdapterConfig 描述 <HYPERBOT_HOME>/adapters.json 的完整外围接入适配器配置。
type AdapterConfig struct {
	HTTP HTTPConfig `json:"http"`
	IM   *IMConfig  `json:"im,omitempty"`
}

// GenerateToken 生成用于 HTTP 控制面 Bearer 鉴权的随机 32 字节十六进制令牌。
func GenerateToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate adapter http token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ResolveSecret 解析配置中的密钥值：支持字面量或 `${ENV_NAME}` 环境变量引用。
func ResolveSecret(raw string) string {
	s := strings.TrimSpace(raw)
	if isSecretEnvRef(s) {
		return strings.TrimSpace(os.Getenv(s[2 : len(s)-1]))
	}
	return s
}

// ResolveHTTPToken 解析 HTTP 适配器鉴权令牌：支持字面量或 `${ENV_NAME}` 环境变量引用，不允许为空。
func ResolveHTTPToken(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if isSecretEnvRef(s) {
		name := s[2 : len(s)-1]
		val := strings.TrimSpace(os.Getenv(name))
		if val == "" {
			return "", fmt.Errorf("adapter http token env %q is empty", name)
		}
		return val, nil
	}
	if s == "" {
		return "", fmt.Errorf("adapter http token is required")
	}
	return s, nil
}

func isSecretEnvRef(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && envVarNamePattern.MatchString(s[2:len(s)-1])
}

// LoadConfigRaw 读取并归一化 adapters.json（不做完整语义校验）。
func LoadConfigRaw(path string) (*AdapterConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read adapter config: %w", err)
	}
	var cfg AdapterConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse adapter config: %w", err)
	}
	cfg.Normalize()
	return &cfg, nil
}

// Normalize 规范化 HTTP 适配器配置字段空白。
func (c *HTTPConfig) Normalize() {
	if c == nil {
		return
	}
	c.Addr = strings.TrimSpace(c.Addr)
	c.Token = strings.TrimSpace(c.Token)
}

// Validate 校验 HTTP 适配器配置：非空 addr 须为合法 host:port（端口 0-65535），非空 token 不得含空白字符。
func (c HTTPConfig) Validate() error {
	c.Normalize()
	if c.Addr != "" {
		host, portStr, err := net.SplitHostPort(c.Addr)
		if err != nil {
			return fmt.Errorf("addr %q must be host:port: %w", c.Addr, err)
		}
		if strings.ContainsAny(host, " \t\r\n") {
			return fmt.Errorf("addr %q host must not contain whitespace", c.Addr)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 0 || port > 65535 {
			return fmt.Errorf("addr %q has invalid port %q (must be 0-65535)", c.Addr, portStr)
		}
	}
	if c.Token != "" && strings.ContainsAny(c.Token, " \t\r\n") {
		return fmt.Errorf("token must not contain whitespace")
	}
	return nil
}

// Normalize 规范化所有适配器配置段，并在 IM 段为空时置 nil 以保持 JSON 简洁。
func (c *AdapterConfig) Normalize() {
	if c == nil {
		return
	}
	c.HTTP.Normalize()
	if c.IM != nil {
		c.IM.Normalize()
		if c.IM.IsEmpty() {
			c.IM = nil
		}
	}
}

// Validate 依次校验各外围适配器配置段（http、im 等）的语义一致性。
func (c *AdapterConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("adapter config is nil")
	}
	if err := c.HTTP.Validate(); err != nil {
		return fmt.Errorf("http: %w", err)
	}
	if err := c.IM.Validate(); err != nil {
		return err
	}
	return nil
}

// Clone 返回 AdapterConfig 的深拷贝。
func (c *AdapterConfig) Clone() *AdapterConfig {
	if c == nil {
		return nil
	}
	cp := *c
	cp.IM = c.IM.Clone()
	return &cp
}
