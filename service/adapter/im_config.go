package adapter

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"HyperBot/service/api"
)

// channelNamePattern 约束 IM 渠道池别名：字母或数字开头，仅含字母/数字/点/下划线/短横，最长 64。
var channelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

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

// Normalize 规范化单个 IM 渠道配置的空白、类型大小写与白名单条目。
func (c *IMChannelConfig) Normalize() {
	if c == nil {
		return
	}
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	c.AppID = strings.TrimSpace(c.AppID)
	c.AppSecret = strings.TrimSpace(c.AppSecret)
	c.BotToken = strings.TrimSpace(c.BotToken)
	c.Proxy = strings.TrimSpace(c.Proxy)
	if len(c.AllowUsers) > 0 {
		cleaned := make([]string, 0, len(c.AllowUsers))
		for _, u := range c.AllowUsers {
			if u = strings.TrimSpace(u); u != "" {
				cleaned = append(cleaned, u)
			}
		}
		if len(cleaned) == 0 {
			c.AllowUsers = nil
		} else {
			c.AllowUsers = cleaned
		}
	} else {
		c.AllowUsers = nil
	}
}

// Validate 校验单个 IM 渠道的平台类型与字段合法性。
func (c IMChannelConfig) Validate() error {
	c.Normalize()
	switch c.Type {
	case api.IMPlatformQQ:
		if c.AppID != "" && strings.ContainsAny(c.AppID, " \t\r\n") {
			return fmt.Errorf("app_id must not contain whitespace")
		}
		if c.Enabled {
			if c.AppID == "" {
				return fmt.Errorf("app_id is required")
			}
			if c.AppSecret == "" {
				return fmt.Errorf("app_secret is required")
			}
		}
		return nil
	case api.IMPlatformTelegram:
		if c.BotToken != "" && !isSecretEnvRef(c.BotToken) && extractTelegramBotID(c.BotToken) == "" {
			return fmt.Errorf("bot_token must be <bot_id>:<secret> or ${ENV_VAR}")
		}
		if err := validateIMProxyURL(c.Proxy); err != nil {
			return err
		}
		if c.Enabled && c.BotToken == "" {
			return fmt.Errorf("bot_token is required")
		}
		return nil
	default:
		return fmt.Errorf("unsupported type %q", c.Type)
	}
}

// Clone 返回 IMChannelConfig 的深拷贝。
func (c IMChannelConfig) Clone() IMChannelConfig {
	c.AllowUsers = slices.Clone(c.AllowUsers)
	return c
}

// Normalize 规范化 IM 适配器段中的所有渠道与绑定映射，并清理空 map。
func (c *IMConfig) Normalize() {
	if c == nil {
		return
	}
	for name, ch := range c.Channels {
		ch.Normalize()
		c.Channels[name] = ch
	}
	for agentID, chName := range c.Bindings {
		c.Bindings[agentID] = strings.TrimSpace(chName)
	}
	if len(c.Channels) == 0 {
		c.Channels = nil
	}
	if len(c.Bindings) == 0 {
		c.Bindings = nil
	}
}

// Validate 校验 IM 适配器段的渠道字段、唯一运行时标识与 1-to-1 Agent 绑定约束。
func (c *IMConfig) Validate() error {
	if c == nil {
		return nil
	}

	seenRuntimeID := make(map[string]string, len(c.Channels))
	for _, name := range slices.Sorted(maps.Keys(c.Channels)) {
		if err := ValidateIMChannelName(name); err != nil {
			return fmt.Errorf("im.channels[%q]: %w", name, err)
		}
		ch := c.Channels[name]
		if err := ch.Validate(); err != nil {
			return fmt.Errorf("im.channels[%q]: %w", name, err)
		}
		if rid := ch.RuntimeID(); rid != "" {
			if prev, dup := seenRuntimeID[rid]; dup {
				switch strings.ToLower(strings.TrimSpace(ch.Type)) {
				case api.IMPlatformQQ:
					return fmt.Errorf("im.channels[%q]: duplicate app_id %q (already used by %q)", name, strings.TrimSpace(ch.AppID), prev)
				case api.IMPlatformTelegram:
					return fmt.Errorf("im.channels[%q]: duplicate bot_token %q (already used by %q)", name, ch.DisplayAccount(), prev)
				default:
					return fmt.Errorf("im.channels[%q]: duplicate runtime id %q (already used by %q)", name, rid, prev)
				}
			}
			seenRuntimeID[rid] = name
		}
	}

	seenChannelOwner := make(map[string]string, len(c.Bindings))
	for _, agentID := range slices.Sorted(maps.Keys(c.Bindings)) {
		if err := api.ValidateAgentID(agentID); err != nil {
			return fmt.Errorf("im.bindings[%q]: %w", agentID, err)
		}
		chName := strings.TrimSpace(c.Bindings[agentID])
		if chName == "" {
			return fmt.Errorf("im.bindings[%q]: channel name is required", agentID)
		}
		if _, ok := c.Channels[chName]; !ok {
			return fmt.Errorf("im.bindings[%q]: unknown channel %q", agentID, chName)
		}
		if owner, dup := seenChannelOwner[chName]; dup {
			return fmt.Errorf("im.bindings[%q]: channel %q is already bound to agent %q", agentID, chName, owner)
		}
		seenChannelOwner[chName] = agentID
	}
	return nil
}

// Clone 返回 IMConfig 的深拷贝。
func (c *IMConfig) Clone() *IMConfig {
	if c == nil {
		return nil
	}
	imCopy := &IMConfig{}
	if c.Channels != nil {
		imCopy.Channels = make(map[string]IMChannelConfig, len(c.Channels))
		for name, ch := range c.Channels {
			imCopy.Channels[name] = ch.Clone()
		}
	}
	if c.Bindings != nil {
		imCopy.Bindings = maps.Clone(c.Bindings)
	}
	return imCopy
}
