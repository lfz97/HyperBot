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
	// DefaultHTTPAddr 是 Gin HTTP/SSE 控制面适配器的默认监听地址。
	DefaultHTTPAddr = "127.0.0.1:18789"
)

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// HTTPConfig 描述持久化于 adapters/http/config.json 的 Gin HTTP/SSE 控制面监听地址与鉴权令牌配置。
type HTTPConfig struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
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

// LoadHTTPConfigRaw 读取并归一化 adapters/http/config.json（不做完整语义校验）。
func LoadHTTPConfigRaw(path string) (HTTPConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return HTTPConfig{}, fmt.Errorf("failed to read http adapter config: %w", err)
	}
	var cfg HTTPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return HTTPConfig{}, fmt.Errorf("failed to parse http adapter config: %w", err)
	}
	cfg.Normalize()
	return cfg, nil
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
