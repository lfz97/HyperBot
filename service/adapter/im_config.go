package adapter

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

// IMChannelConfig 描述单个命名 IM 渠道的配置（通用信封 + 平台专属 Options 映射）。
type IMChannelConfig struct {
	Type       string            `json:"type"`
	Enabled    bool              `json:"enabled"`
	AllowUsers []string          `json:"allow_users,omitempty"`
	Options    map[string]string `json:"options,omitempty"`
}

// IMRouteConfig 描述单条声明式入站路由规则（优先级：精确 peer > chat_type > channel 默认）。
// ChatType 与 PeerID 均为空时表示该渠道的默认归属路由。
type IMRouteConfig struct {
	Channel  string `json:"channel"`
	ChatType string `json:"chat_type,omitempty"`
	PeerID   string `json:"peer_id,omitempty"`
	AgentID  string `json:"agent_id"`
}

// IMConfig 描述 adapters/im/im.db 中的命名渠道池与统一入站路由表。
type IMConfig struct {
	Channels map[string]IMChannelConfig `json:"channels,omitempty"`
	Routes   []IMRouteConfig            `json:"routes,omitempty"`
}

func isReservedIMChannelKey(key string) bool {
	switch key {
	case api.IMFieldType, api.IMFieldEnabled, api.IMFieldAllowUsers, "options":
		return true
	default:
		return false
	}
}

// Option 返回去除首尾空白后的平台专属配置值。
func (c IMChannelConfig) Option(key string) string {
	if len(c.Options) == 0 {
		return ""
	}
	return strings.TrimSpace(c.Options[strings.TrimSpace(key)])
}

// SetOption 设置或删除（值为空时）平台专属配置项。
func (c *IMChannelConfig) SetOption(key, val string) {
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

// IsEmpty 判断 IM 配置段是否为空（无渠道且无路由规则）。
func (c *IMConfig) IsEmpty() bool {
	return c == nil || (len(c.Channels) == 0 && len(c.Routes) == 0)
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

// RuntimeID 返回渠道在运行时的稳定主键（如 "qq:<app_id>"、"telegram:<bot_id>"）；缺少有效账号标识或类型未注册时返回空串。
func (c IMChannelConfig) RuntimeID() string {
	driver, ok := LookupIMPlatform(c.Type)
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
func (c IMChannelConfig) DisplayAccount() string {
	driver, ok := LookupIMPlatform(c.Type)
	if !ok || driver.DisplayAccount == nil {
		return ""
	}
	return strings.TrimSpace(driver.DisplayAccount(c.Options))
}

// Normalize 规范化单个 IM 渠道配置的空白、类型大小写、平台 Options 与白名单条目。
func (c *IMChannelConfig) Normalize() {
	if c == nil {
		return
	}
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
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
		if driver, ok := LookupIMPlatform(c.Type); ok && driver.NormalizeOptions != nil {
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

// Validate 校验单个 IM 渠道的平台类型与平台注册规格字段合法性。
func (c IMChannelConfig) Validate() error {
	c.Normalize()
	driver, ok := LookupIMPlatform(c.Type)
	if !ok {
		return fmt.Errorf("unsupported type %q", c.Type)
	}
	if driver.ValidateOptions != nil {
		return driver.ValidateOptions(c.Options, c.Enabled)
	}
	return nil
}

// Clone 返回 IMChannelConfig 的深拷贝。
func (c IMChannelConfig) Clone() IMChannelConfig {
	c.AllowUsers = slices.Clone(c.AllowUsers)
	if c.Options != nil {
		c.Options = maps.Clone(c.Options)
	}
	return c
}

// Normalize 规范化 IM 配置中的所有渠道与路由规则，按 (Channel, ChatType, PeerID) 稳定排序路由，并清理空集合。
func (c *IMConfig) Normalize() {
	if c == nil {
		return
	}
	for name, ch := range c.Channels {
		ch.Normalize()
		c.Channels[name] = ch
	}
	for i := range c.Routes {
		c.Routes[i].Channel = strings.TrimSpace(c.Routes[i].Channel)
		c.Routes[i].ChatType = strings.ToLower(strings.TrimSpace(c.Routes[i].ChatType))
		c.Routes[i].PeerID = strings.TrimSpace(c.Routes[i].PeerID)
		c.Routes[i].AgentID = strings.TrimSpace(c.Routes[i].AgentID)
	}
	if len(c.Routes) > 1 {
		slices.SortFunc(c.Routes, func(a, b IMRouteConfig) int {
			if a.Channel != b.Channel {
				return strings.Compare(a.Channel, b.Channel)
			}
			if a.ChatType != b.ChatType {
				return strings.Compare(a.ChatType, b.ChatType)
			}
			return strings.Compare(a.PeerID, b.PeerID)
		})
	}
	if len(c.Channels) == 0 {
		c.Channels = nil
	}
	if len(c.Routes) == 0 {
		c.Routes = nil
	}
}

// Validate 校验 IM 配置的渠道字段、唯一运行时标识与统一路由规则。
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
				if driver, ok := LookupIMPlatform(ch.Type); ok && driver.DuplicateError != nil {
					return fmt.Errorf("im.channels[%q]: %s", name, driver.DuplicateError(ch.Options, prev))
				}
				return fmt.Errorf("im.channels[%q]: duplicate runtime id %q (already used by %q)", name, rid, prev)
			}
			seenRuntimeID[rid] = name
		}
	}

	type routeSelector struct {
		channel  string
		chatType string
		peerID   string
	}
	seenRoutes := make(map[routeSelector]int, len(c.Routes))
	for i, r := range c.Routes {
		chName := strings.TrimSpace(r.Channel)
		chatType := strings.ToLower(strings.TrimSpace(r.ChatType))
		peerID := strings.TrimSpace(r.PeerID)
		agentID := strings.TrimSpace(r.AgentID)

		if chName == "" {
			return fmt.Errorf("im.routes[%d]: channel name is required", i)
		}
		ch, ok := c.Channels[chName]
		if !ok {
			return fmt.Errorf("im.routes[%d]: unknown channel %q", i, chName)
		}
		if err := api.ValidateAgentID(agentID); err != nil {
			return fmt.Errorf("im.routes[%d]: %w", i, err)
		}
		switch chatType {
		case "", "c2c", "group":
		default:
			return fmt.Errorf("im.routes[%d]: unsupported chat_type %q (want c2c or group)", i, chatType)
		}
		if chatType != "" {
			if driver, ok := LookupIMPlatform(ch.Type); ok && !driver.SupportsChatType(chatType) {
				return fmt.Errorf("im.routes[%d]: channel %q (type %q) does not support chat_type %q", i, chName, ch.Type, chatType)
			}
		}
		if peerID != "" && chatType == "" {
			return fmt.Errorf("im.routes[%d]: chat_type is required when peer_id is set", i)
		}
		sel := routeSelector{channel: chName, chatType: chatType, peerID: peerID}
		if prevIdx, dup := seenRoutes[sel]; dup {
			return fmt.Errorf("im.routes[%d]: duplicate route selector (already defined at im.routes[%d])", i, prevIdx)
		}
		seenRoutes[sel] = i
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
	if c.Routes != nil {
		imCopy.Routes = slices.Clone(c.Routes)
	}
	return imCopy
}
