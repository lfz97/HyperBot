package adapter

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"HyperBot/service/api"
)

const (
	// DefaultConfigFile 是所有外围接入适配器（HTTP/SSE 控制面、IM 渠道等）的统一配置文件名（位于 <HYPERBOT_HOME>/adapters.json）。
	DefaultConfigFile = "adapters.json"
	// DefaultHTTPAddr 是 Gin HTTP/SSE 控制面适配器的默认监听地址。
	DefaultHTTPAddr = "127.0.0.1:18789"
)

var (
	// channelNamePattern 约束 IM 渠道池别名：字母或数字开头，仅含字母/数字/点/下划线/短横，最长 64。
	channelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	agentIDPattern     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	envVarNamePattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// HTTPConfig 描述持久化于 adapters.json 中 "http" 段的 Gin HTTP/SSE 控制面监听地址与鉴权令牌配置。
type HTTPConfig struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

// IMChannelConfig 描述 adapters.json 中单个命名 IM 渠道的配置（扁平结构，按 Type 校验专属字段）。
type IMChannelConfig struct {
	Type       string   `json:"type"`
	Enabled    bool     `json:"enabled"`
	AppID      string   `json:"app_id,omitempty"`
	AppSecret  string   `json:"app_secret,omitempty"`
	BotToken   string   `json:"bot_token,omitempty"`
	Proxy      string   `json:"proxy,omitempty"`
	AllowUsers []string `json:"allow_users,omitempty"`
}

// IMConfig 描述 adapters.json 中 "im" 段的命名渠道池与 Agent 1-to-1 绑定关系。
type IMConfig struct {
	Channels map[string]IMChannelConfig `json:"channels,omitempty"`
	Bindings map[string]string          `json:"bindings,omitempty"`
}

// IsEmpty 判断 IM 配置段是否为空（无渠道且无绑定）。
func (c *IMConfig) IsEmpty() bool {
	return c == nil || (len(c.Channels) == 0 && len(c.Bindings) == 0)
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

// ValidateIMChannelName 校验 IM 渠道别名的格式合法性。
func ValidateIMChannelName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("channel name is required")
	}
	if !channelNamePattern.MatchString(name) {
		return fmt.Errorf("invalid channel name %q (must match %s)", name, channelNamePattern.String())
	}
	return nil
}

func isSecretEnvRef(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && envVarNamePattern.MatchString(s[2:len(s)-1])
}

func extractTelegramBotID(token string) string {
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return ""
	}
	id, secret, ok := strings.Cut(token, ":")
	if !ok || id == "" || secret == "" {
		return ""
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return ""
		}
	}
	return id
}

func validateIMProxyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid proxy URL %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("proxy URL %q must use http, https, socks5, or socks5h scheme", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("proxy URL %q must include a host", raw)
	}
	return nil
}

// RuntimeID 返回渠道在运行时的稳定主键（如 "qq:<app_id>"、"telegram:<bot_id>"）；缺少有效账号标识或类型不支持时返回空串。
func (c IMChannelConfig) RuntimeID() string {
	switch strings.ToLower(strings.TrimSpace(c.Type)) {
	case api.IMPlatformQQ:
		appID := strings.TrimSpace(c.AppID)
		if appID == "" {
			return ""
		}
		return api.IMPlatformQQ + ":" + appID
	case api.IMPlatformTelegram:
		botID := extractTelegramBotID(ResolveSecret(c.BotToken))
		if botID == "" {
			return ""
		}
		return api.IMPlatformTelegram + ":" + botID
	default:
		return ""
	}
}

// DisplayAccount 返回用于脱敏摘要展示的平台账号标识（永不暴露密钥）。
func (c IMChannelConfig) DisplayAccount() string {
	switch strings.ToLower(strings.TrimSpace(c.Type)) {
	case api.IMPlatformQQ:
		return strings.TrimSpace(c.AppID)
	case api.IMPlatformTelegram:
		if botID := extractTelegramBotID(ResolveSecret(c.BotToken)); botID != "" {
			return botID
		}
		if isSecretEnvRef(c.BotToken) {
			return strings.TrimSpace(c.BotToken)
		}
		return ""
	default:
		return ""
	}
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

// ParseIMAllowUsers 从 adapters.json 原始字节提取每个 IM 渠道（按 RuntimeID）的最新 allow_users 列表，
// 供 service/adapter/im 热重载白名单直接调用。
func ParseIMAllowUsers(data []byte) (map[string][]string, error) {
	var cfg AdapterConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	cfg.Normalize()
	if cfg.IM == nil || len(cfg.IM.Channels) == 0 {
		return map[string][]string{}, nil
	}
	updates := make(map[string][]string, len(cfg.IM.Channels))
	for _, ch := range cfg.IM.Channels {
		rid := ch.RuntimeID()
		if rid == "" {
			continue
		}
		updates[rid] = slices.Clone(ch.AllowUsers)
	}
	return updates, nil
}

// Normalize 规范化所有适配器配置字段空白与大小写，并在 IM 段为空时置 nil 以保持 JSON 简洁。
func (c *AdapterConfig) Normalize() {
	if c == nil {
		return
	}
	c.HTTP.Addr = strings.TrimSpace(c.HTTP.Addr)
	c.HTTP.Token = strings.TrimSpace(c.HTTP.Token)

	if c.IM == nil {
		return
	}
	for name, ch := range c.IM.Channels {
		ch.Type = strings.ToLower(strings.TrimSpace(ch.Type))
		ch.AppID = strings.TrimSpace(ch.AppID)
		ch.AppSecret = strings.TrimSpace(ch.AppSecret)
		ch.BotToken = strings.TrimSpace(ch.BotToken)
		ch.Proxy = strings.TrimSpace(ch.Proxy)
		if len(ch.AllowUsers) > 0 {
			cleaned := make([]string, 0, len(ch.AllowUsers))
			for _, u := range ch.AllowUsers {
				if u = strings.TrimSpace(u); u != "" {
					cleaned = append(cleaned, u)
				}
			}
			if len(cleaned) == 0 {
				ch.AllowUsers = nil
			} else {
				ch.AllowUsers = cleaned
			}
		} else {
			ch.AllowUsers = nil
		}
		c.IM.Channels[name] = ch
	}
	for agentID, chName := range c.IM.Bindings {
		c.IM.Bindings[agentID] = strings.TrimSpace(chName)
	}
	if len(c.IM.Channels) == 0 {
		c.IM.Channels = nil
	}
	if len(c.IM.Bindings) == 0 {
		c.IM.Bindings = nil
	}
	if c.IM.IsEmpty() {
		c.IM = nil
	}
}

// Validate 校验外围适配器配置的语义一致性（IM 渠道字段、唯一运行时标识与 1-to-1 Agent 绑定）。
func (c *AdapterConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("adapter config is nil")
	}
	if c.IM == nil {
		return nil
	}

	seenRuntimeID := make(map[string]string, len(c.IM.Channels))
	for _, name := range slices.Sorted(maps.Keys(c.IM.Channels)) {
		if err := ValidateIMChannelName(name); err != nil {
			return fmt.Errorf("im.channels[%q]: %w", name, err)
		}
		ch := c.IM.Channels[name]
		switch ch.Type {
		case api.IMPlatformQQ:
			if ch.AppID != "" && strings.ContainsAny(ch.AppID, " \t\r\n") {
				return fmt.Errorf("im.channels[%q]: app_id must not contain whitespace", name)
			}
			if ch.Enabled {
				if ch.AppID == "" {
					return fmt.Errorf("im.channels[%q]: app_id is required", name)
				}
				if ch.AppSecret == "" {
					return fmt.Errorf("im.channels[%q]: app_secret is required", name)
				}
			}
		case api.IMPlatformTelegram:
			if ch.BotToken != "" && !isSecretEnvRef(ch.BotToken) && extractTelegramBotID(ch.BotToken) == "" {
				return fmt.Errorf("im.channels[%q]: bot_token must be <bot_id>:<secret> or ${ENV_VAR}", name)
			}
			if err := validateIMProxyURL(ch.Proxy); err != nil {
				return fmt.Errorf("im.channels[%q]: %w", name, err)
			}
			if ch.Enabled && ch.BotToken == "" {
				return fmt.Errorf("im.channels[%q]: bot_token is required", name)
			}
		default:
			return fmt.Errorf("im.channels[%q]: unsupported type %q", name, ch.Type)
		}
		if rid := ch.RuntimeID(); rid != "" {
			if prev, dup := seenRuntimeID[rid]; dup {
				switch ch.Type {
				case api.IMPlatformQQ:
					return fmt.Errorf("im.channels[%q]: duplicate app_id %q (already used by %q)", name, ch.AppID, prev)
				case api.IMPlatformTelegram:
					return fmt.Errorf("im.channels[%q]: duplicate bot_token %q (already used by %q)", name, ch.DisplayAccount(), prev)
				default:
					return fmt.Errorf("im.channels[%q]: duplicate runtime id %q (already used by %q)", name, rid, prev)
				}
			}
			seenRuntimeID[rid] = name
		}
	}

	seenChannelOwner := make(map[string]string, len(c.IM.Bindings))
	for _, agentID := range slices.Sorted(maps.Keys(c.IM.Bindings)) {
		if !agentIDPattern.MatchString(agentID) {
			return fmt.Errorf("im.bindings[%q]: invalid agent id (must match %s)", agentID, agentIDPattern.String())
		}
		chName := c.IM.Bindings[agentID]
		if chName == "" {
			return fmt.Errorf("im.bindings[%q]: channel name is required", agentID)
		}
		if _, ok := c.IM.Channels[chName]; !ok {
			return fmt.Errorf("im.bindings[%q]: unknown channel %q", agentID, chName)
		}
		if owner, dup := seenChannelOwner[chName]; dup {
			return fmt.Errorf("im.bindings[%q]: channel %q is already bound to agent %q", agentID, chName, owner)
		}
		seenChannelOwner[chName] = agentID
	}
	return nil
}

// Clone 返回 AdapterConfig 的深拷贝。
func (c *AdapterConfig) Clone() *AdapterConfig {
	if c == nil {
		return nil
	}
	cp := *c
	if c.IM != nil {
		imCopy := &IMConfig{}
		if c.IM.Channels != nil {
			imCopy.Channels = make(map[string]IMChannelConfig, len(c.IM.Channels))
			for name, ch := range c.IM.Channels {
				ch.AllowUsers = slices.Clone(ch.AllowUsers)
				imCopy.Channels[name] = ch
			}
		}
		if c.IM.Bindings != nil {
			imCopy.Bindings = maps.Clone(c.IM.Bindings)
		}
		cp.IM = imCopy
	}
	return &cp
}
