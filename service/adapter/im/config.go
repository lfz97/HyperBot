package im

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"HyperBot/service/api"
)

// channelNamePattern 约束 IM 渠道池别名：字母或数字开头，仅含字母/数字/点/下划线/短横，最长 64。
var channelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ChannelConfig 描述单个命名 IM 渠道的配置（通用信封 + 归属 AgentID + 平台专属 Options 映射）。
type ChannelConfig struct {
	Type       string
	Enabled    bool
	AgentID    string
	AllowUsers []string
	Options    map[string]string
}

// Config 描述 adapters/im/im.db 中的命名渠道池配置。
type Config struct {
	Channels map[string]ChannelConfig
}

func isReservedIMChannelKey(key string) bool {
	switch key {
	case api.IMFieldType, api.IMFieldEnabled, api.IMFieldAllowUsers, "agent_id", "options":
		return true
	default:
		return false
	}
}

// Option 返回去除首尾空白后的平台专属配置值。
func (c ChannelConfig) Option(key string) string {
	if len(c.Options) == 0 {
		return ""
	}
	return strings.TrimSpace(c.Options[strings.TrimSpace(key)])
}

// SetOption 设置或删除（值为空时）平台专属配置项。
func (c *ChannelConfig) SetOption(key, val string) {
	if c == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" || isReservedIMChannelKey(key) {
		return
	}
	val = strings.TrimSpace(val)
	if val == "" {
		if c.Options != nil {
			delete(c.Options, key)
			if len(c.Options) == 0 {
				c.Options = nil
			}
		}
		return
	}
	if c.Options == nil {
		c.Options = make(map[string]string)
	}
	c.Options[key] = val
}

// ValidateChannelName 校验 IM 渠道别名的格式合法性。
func ValidateChannelName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("channel name is required")
	}
	if !channelNamePattern.MatchString(name) {
		return fmt.Errorf("invalid channel name %q (must match %s)", name, channelNamePattern.String())
	}
	return nil
}

// RuntimeID 返回渠道在运行时的稳定主键（如 "qq:<app_id>"、"telegram:<bot_id>"）；缺少有效账号标识或类型未注册时返回空串。
func (c ChannelConfig) RuntimeID() string {
	driver, ok := LookupPlatform(c.Type)
	if !ok || driver.RuntimeAccount == nil {
		return ""
	}
	acc := strings.TrimSpace(driver.RuntimeAccount(c.Options))
	if acc == "" {
		return ""
	}
	return driver.Type + ":" + acc
}

// DisplayAccount 返回用于脱敏摘要展示的平台账号标识（永不暴露密钥）。
func (c ChannelConfig) DisplayAccount() string {
	driver, ok := LookupPlatform(c.Type)
	if !ok || driver.DisplayAccount == nil {
		return ""
	}
	return strings.TrimSpace(driver.DisplayAccount(c.Options))
}

// Normalize 规范化单个 IM 渠道配置的空白、类型大小写、归属 AgentID、平台 Options 与白名单条目。
func (c *ChannelConfig) Normalize() {
	if c == nil {
		return
	}
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	c.AgentID = strings.TrimSpace(c.AgentID)
	if len(c.Options) > 0 {
		cleaned := make(map[string]string, len(c.Options))
		for k, v := range c.Options {
			tk := strings.TrimSpace(k)
			tv := strings.TrimSpace(v)
			if tk == "" || isReservedIMChannelKey(tk) || tv == "" {
				continue
			}
			cleaned[tk] = tv
		}
		if driver, ok := LookupPlatform(c.Type); ok && driver.NormalizeOptions != nil {
			driver.NormalizeOptions(cleaned)
		}
		if len(cleaned) == 0 {
			c.Options = nil
		} else {
			c.Options = cleaned
		}
	} else {
		c.Options = nil
	}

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

// Validate 校验单个 IM 渠道的归属 AgentID（非空时）、平台类型与平台注册规格字段合法性。
func (c ChannelConfig) Validate() error {
	c.Normalize()
	if c.AgentID != "" {
		if err := api.ValidateAgentID(c.AgentID); err != nil {
			return err
		}
	}
	driver, ok := LookupPlatform(c.Type)
	if !ok {
		return fmt.Errorf("unsupported type %q", c.Type)
	}
	if driver.ValidateOptions != nil {
		return driver.ValidateOptions(c.Options, c.Enabled)
	}
	return nil
}

// Clone 返回 ChannelConfig 的深拷贝。
func (c ChannelConfig) Clone() ChannelConfig {
	c.AllowUsers = slices.Clone(c.AllowUsers)
	if c.Options != nil {
		c.Options = maps.Clone(c.Options)
	}
	return c
}

// Normalize 规范化 IM 配置中的所有渠道，并清理空集合。
func (c *Config) Normalize() {
	if c == nil {
		return
	}
	for name, ch := range c.Channels {
		ch.Normalize()
		c.Channels[name] = ch
	}
	if len(c.Channels) == 0 {
		c.Channels = nil
	}
}

// Validate 校验 IM 配置的渠道字段、唯一运行时标识与 AgentID 1:1 绑定唯一性。
func (c *Config) Validate() error {
	if c == nil {
		return nil
	}

	seenRuntimeID := make(map[string]string, len(c.Channels))
	seenAgentID := make(map[string]string, len(c.Channels))
	for _, name := range slices.Sorted(maps.Keys(c.Channels)) {
		if err := ValidateChannelName(name); err != nil {
			return fmt.Errorf("im.channels[%q]: %w", name, err)
		}
		ch := c.Channels[name]
		ch.Normalize()
		if err := ch.Validate(); err != nil {
			return fmt.Errorf("im.channels[%q]: %w", name, err)
		}
		if ch.AgentID != "" {
			if prev, dup := seenAgentID[ch.AgentID]; dup {
				return fmt.Errorf("im.channels[%q]: agent %q is already bound to channel %q", name, ch.AgentID, prev)
			}
			seenAgentID[ch.AgentID] = name
		}
		if rid := ch.RuntimeID(); rid != "" {
			if prev, dup := seenRuntimeID[rid]; dup {
				if driver, ok := LookupPlatform(ch.Type); ok && driver.DuplicateError != nil {
					return fmt.Errorf("im.channels[%q]: %s", name, driver.DuplicateError(ch.Options, prev))
				}
				return fmt.Errorf("im.channels[%q]: duplicate runtime id %q (already used by %q)", name, rid, prev)
			}
			seenRuntimeID[rid] = name
		}
	}
	return nil
}

// Clone 返回 Config 的深拷贝。
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	imCopy := &Config{}
	if c.Channels != nil {
		imCopy.Channels = make(map[string]ChannelConfig, len(c.Channels))
		for name, ch := range c.Channels {
			imCopy.Channels[name] = ch.Clone()
		}
	}
	return imCopy
}
