package adapter

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

	"HyperBot/service/api"
)

const (
	defaultIMSenderIDLabel         = "user_id"
	defaultIMAllowUsersPlaceholder = "user_id1, user_id2 (empty=reply id, *=all)"
	defaultIMAllowUsersPrompt      = "Allow users (comma-separated IDs, empty=deny all & reply sender ID, *=all)"
)

// IMPlatformDriver 描述单个 IM 平台的轻量声明式规格与纯配置校验/标识钩子（不依赖任何平台 SDK）。
type IMPlatformDriver struct {
	Type                  string
	DisplayName           string
	SenderIDLabel         string
	NamePrefix            string
	SupportedChatTypes    []string
	PlatformFields        []api.IMFieldSpec
	AllowUsersPlaceholder string
	NormalizeOptions      func(opts map[string]string)
	ValidateOptions       func(opts map[string]string, enabled bool) error
	RuntimeAccount        func(opts map[string]string) string
	DisplayAccount        func(opts map[string]string) string
	DuplicateError        func(opts map[string]string, prevChannel string) string
}

// SupportsChatType 判断该平台是否支持指定会话类型（"" 或未声明 SupportedChatTypes 时视为支持）。
func (d IMPlatformDriver) SupportsChatType(chatType string) bool {
	ct := strings.ToLower(strings.TrimSpace(chatType))
	if ct == "" || len(d.SupportedChatTypes) == 0 {
		return true
	}
	for _, supported := range d.SupportedChatTypes {
		if strings.ToLower(strings.TrimSpace(supported)) == ct {
			return true
		}
	}
	return false
}

// TypeSpec 生成供 TUI / CLI 向导消费的完整声明式渠道元数据（含通用 allow_users 与 enabled 字段）。
func (d IMPlatformDriver) TypeSpec() api.IMTypeSpec {
	t := strings.ToLower(strings.TrimSpace(d.Type))
	displayName := strings.TrimSpace(d.DisplayName)
	if displayName == "" {
		displayName = t
	}
	senderLabel := strings.TrimSpace(d.SenderIDLabel)
	if senderLabel == "" {
		senderLabel = defaultIMSenderIDLabel
	}
	allowPlaceholder := strings.TrimSpace(d.AllowUsersPlaceholder)
	if allowPlaceholder == "" {
		allowPlaceholder = defaultIMAllowUsersPlaceholder
	}

	fields := make([]api.IMFieldSpec, 0, len(d.PlatformFields)+2)
	for _, f := range d.PlatformFields {
		copied := f
		copied.Choices = slices.Clone(f.Choices)
		fields = append(fields, copied)
	}
	fields = append(fields,
		api.IMFieldSpec{
			Key:         api.IMFieldAllowUsers,
			Label:       "Allow Users",
			Placeholder: allowPlaceholder,
			Prompt:      defaultIMAllowUsersPrompt,
			Default:     "",
			AppendPaste: true,
		},
		api.IMFieldSpec{
			Key:     api.IMFieldEnabled,
			Label:   "Enabled",
			Choices: []string{"true", "false"},
			Default: "true",
		},
	)

	return api.IMTypeSpec{
		Type:               t,
		DisplayName:        displayName,
		SenderIDLabel:      senderLabel,
		SupportedChatTypes: slices.Clone(d.SupportedChatTypes),
		Fields:             fields,
	}
}

func cloneIMPlatformDriver(d IMPlatformDriver) IMPlatformDriver {
	d.Type = strings.ToLower(strings.TrimSpace(d.Type))
	d.DisplayName = strings.TrimSpace(d.DisplayName)
	d.SenderIDLabel = strings.TrimSpace(d.SenderIDLabel)
	d.NamePrefix = strings.TrimSpace(d.NamePrefix)
	d.AllowUsersPlaceholder = strings.TrimSpace(d.AllowUsersPlaceholder)
	if len(d.SupportedChatTypes) > 0 {
		cleaned := make([]string, 0, len(d.SupportedChatTypes))
		for _, ct := range d.SupportedChatTypes {
			if norm := strings.ToLower(strings.TrimSpace(ct)); norm != "" {
				cleaned = append(cleaned, norm)
			}
		}
		d.SupportedChatTypes = cleaned
	} else {
		d.SupportedChatTypes = nil
	}
	if len(d.PlatformFields) > 0 {
		copied := make([]api.IMFieldSpec, len(d.PlatformFields))
		for i, f := range d.PlatformFields {
			copied[i] = f
			copied[i].Choices = slices.Clone(f.Choices)
		}
		d.PlatformFields = copied
	}
	return d
}

// IMPlatformRegistry 维护按注册顺序排列的线程安全 IM 平台规格注册表。
type IMPlatformRegistry struct {
	mu      sync.RWMutex
	order   []string
	drivers map[string]IMPlatformDriver
}

// NewIMPlatformRegistry 构造一个空的 IM 平台注册表。
func NewIMPlatformRegistry() *IMPlatformRegistry {
	return &IMPlatformRegistry{
		drivers: make(map[string]IMPlatformDriver),
	}
}

// Register 向注册表登记或替换一个 IM 平台规格（拒绝空类型名）。
func (r *IMPlatformRegistry) Register(driver IMPlatformDriver) error {
	norm := cloneIMPlatformDriver(driver)
	if norm.Type == "" {
		return fmt.Errorf("IM platform type is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.drivers[norm.Type]; !exists {
		r.order = append(r.order, norm.Type)
	}
	r.drivers[norm.Type] = norm
	return nil
}

// Lookup 按类型名（大小写不敏感）查找已注册的 IM 平台规格。
func (r *IMPlatformRegistry) Lookup(imType string) (IMPlatformDriver, bool) {
	key := strings.ToLower(strings.TrimSpace(imType))
	if key == "" {
		return IMPlatformDriver{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[key]
	if !ok {
		return IMPlatformDriver{}, false
	}
	return cloneIMPlatformDriver(d), true
}

// List 按注册顺序返回全部已注册的 IM 平台规格副本。
func (r *IMPlatformRegistry) List() []IMPlatformDriver {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]IMPlatformDriver, 0, len(r.order))
	for _, key := range r.order {
		out = append(out, cloneIMPlatformDriver(r.drivers[key]))
	}
	return out
}

var defaultIMRegistry = NewIMPlatformRegistry()

// RegisterIMPlatform 向默认全局注册表登记一个 IM 平台规格。
func RegisterIMPlatform(driver IMPlatformDriver) error {
	return defaultIMRegistry.Register(driver)
}

// LookupIMPlatform 从默认全局注册表按类型名查找 IM 平台规格。
func LookupIMPlatform(imType string) (IMPlatformDriver, bool) {
	return defaultIMRegistry.Lookup(imType)
}

// RegisteredIMPlatforms 按注册顺序返回默认全局注册表中的全部 IM 平台规格。
func RegisteredIMPlatforms() []IMPlatformDriver {
	return defaultIMRegistry.List()
}

// IMSenderIDLabel 返回指定 IM 平台向未授权用户回显的身份标识标签（未注册或为空时回退 "user_id"）。
func IMSenderIDLabel(imType string) string {
	if d, ok := LookupIMPlatform(imType); ok && strings.TrimSpace(d.SenderIDLabel) != "" {
		return strings.TrimSpace(d.SenderIDLabel)
	}
	return defaultIMSenderIDLabel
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

func telegramDisplayAccount(opts map[string]string) string {
	token := strings.TrimSpace(opts[api.IMFieldBotToken])
	if botID := extractTelegramBotID(ResolveSecret(token)); botID != "" {
		return botID
	}
	if isSecretEnvRef(token) {
		return token
	}
	return ""
}

func init() {
	if err := RegisterIMPlatform(IMPlatformDriver{
		Type:               api.IMPlatformQQ,
		DisplayName:        "QQ Bot",
		SenderIDLabel:      "user_openid",
		NamePrefix:         "qq",
		SupportedChatTypes: []string{"c2c"},
		PlatformFields: []api.IMFieldSpec{
			{
				Key:         api.IMFieldAppID,
				Label:       "App ID",
				Placeholder: "e.g. 102000001",
				Prompt:      "QQ App ID",
				Required:    true,
			},
			{
				Key:         api.IMFieldAppSecret,
				Label:       "App Secret",
				Placeholder: "secret or ${QQBOT_APP_SECRET}",
				Prompt:      "QQ App Secret (literal or ${ENV_VAR})",
				Required:    true,
				Secret:      true,
			},
		},
		AllowUsersPlaceholder: "openid1, openid2 (empty=reply openid, *=all)",
		ValidateOptions: func(opts map[string]string, enabled bool) error {
			appID := strings.TrimSpace(opts[api.IMFieldAppID])
			appSecret := strings.TrimSpace(opts[api.IMFieldAppSecret])
			if appID != "" && strings.ContainsAny(appID, " \t\r\n") {
				return fmt.Errorf("app_id must not contain whitespace")
			}
			if enabled {
				if appID == "" {
					return fmt.Errorf("app_id is required")
				}
				if appSecret == "" {
					return fmt.Errorf("app_secret is required")
				}
			}
			return nil
		},
		RuntimeAccount: func(opts map[string]string) string {
			return strings.TrimSpace(opts[api.IMFieldAppID])
		},
		DisplayAccount: func(opts map[string]string) string {
			return strings.TrimSpace(opts[api.IMFieldAppID])
		},
		DuplicateError: func(opts map[string]string, prevChannel string) string {
			return fmt.Sprintf("duplicate app_id %q (already used by %q)", strings.TrimSpace(opts[api.IMFieldAppID]), prevChannel)
		},
	}); err != nil {
		panic(err)
	}

	if err := RegisterIMPlatform(IMPlatformDriver{
		Type:               api.IMPlatformTelegram,
		DisplayName:        "Telegram",
		SenderIDLabel:      "user_id",
		NamePrefix:         "tg",
		SupportedChatTypes: []string{"c2c"},
		PlatformFields: []api.IMFieldSpec{
			{
				Key:         api.IMFieldBotToken,
				Label:       "Bot Token",
				Placeholder: "123456:ABC... or ${TELEGRAM_BOT_TOKEN}",
				Prompt:      "Telegram Bot Token (<bot_id>:<secret> or ${ENV_VAR})",
				Required:    true,
				Secret:      true,
			},
			{
				Key:         api.IMFieldProxy,
				Label:       "Proxy",
				Placeholder: "optional: http:// or socks5:// (empty=env)",
				Prompt:      "Proxy URL (optional, e.g. http://127.0.0.1:7890)",
				Required:    false,
			},
		},
		AllowUsersPlaceholder: "user_id1, user_id2 (empty=reply id, *=all)",
		ValidateOptions: func(opts map[string]string, enabled bool) error {
			botToken := strings.TrimSpace(opts[api.IMFieldBotToken])
			proxy := strings.TrimSpace(opts[api.IMFieldProxy])
			if botToken != "" && strings.ContainsAny(botToken, " \t\r\n") {
				return fmt.Errorf("bot_token must not contain whitespace")
			}
			if botToken != "" && !isSecretEnvRef(botToken) && extractTelegramBotID(botToken) == "" {
				return fmt.Errorf("bot_token must be <bot_id>:<secret> or ${ENV_VAR}")
			}
			if err := validateIMProxyURL(proxy); err != nil {
				return err
			}
			if enabled && botToken == "" {
				return fmt.Errorf("bot_token is required")
			}
			return nil
		},
		RuntimeAccount: func(opts map[string]string) string {
			return extractTelegramBotID(ResolveSecret(opts[api.IMFieldBotToken]))
		},
		DisplayAccount: telegramDisplayAccount,
		DuplicateError: func(opts map[string]string, prevChannel string) string {
			return fmt.Sprintf("duplicate bot_token %q (already used by %q)", telegramDisplayAccount(opts), prevChannel)
		},
	}); err != nil {
		panic(err)
	}

	if err := RegisterIMPlatform(IMPlatformDriver{
		Type:               api.IMPlatformDingTalk,
		DisplayName:        "DingTalk",
		SenderIDLabel:      "staff_id",
		NamePrefix:         "dt",
		SupportedChatTypes: []string{"c2c", "group"},
		PlatformFields: []api.IMFieldSpec{
			{
				Key:         api.IMFieldClientID,
				Label:       "Client ID",
				Placeholder: "dingxxxx (AppKey)",
				Prompt:      "DingTalk Client ID (AppKey)",
				Required:    true,
			},
			{
				Key:         api.IMFieldClientSecret,
				Label:       "Client Secret",
				Placeholder: "secret or ${DINGTALK_CLIENT_SECRET}",
				Prompt:      "DingTalk Client Secret (literal or ${ENV_VAR})",
				Required:    true,
				Secret:      true,
			},
			{
				Key:         api.IMFieldRobotCode,
				Label:       "Robot Code",
				Placeholder: "dingxxxx (from Robot settings)",
				Prompt:      "DingTalk Robot Code",
				Required:    true,
			},
		},
		AllowUsersPlaceholder: "staff_id1, staff_id2 (empty=reply staff_id, *=all)",
		ValidateOptions: func(opts map[string]string, enabled bool) error {
			clientID := strings.TrimSpace(opts[api.IMFieldClientID])
			clientSecret := strings.TrimSpace(opts[api.IMFieldClientSecret])
			robotCode := strings.TrimSpace(opts[api.IMFieldRobotCode])
			if clientID != "" && strings.ContainsAny(clientID, " \t\r\n") {
				return fmt.Errorf("client_id must not contain whitespace")
			}
			if robotCode != "" && strings.ContainsAny(robotCode, " \t\r\n") {
				return fmt.Errorf("robot_code must not contain whitespace")
			}
			if enabled {
				if clientID == "" {
					return fmt.Errorf("client_id is required")
				}
				if clientSecret == "" {
					return fmt.Errorf("client_secret is required")
				}
				if robotCode == "" {
					return fmt.Errorf("robot_code is required")
				}
			}
			return nil
		},
		RuntimeAccount: func(opts map[string]string) string {
			return strings.TrimSpace(opts[api.IMFieldClientID])
		},
		DisplayAccount: func(opts map[string]string) string {
			return strings.TrimSpace(opts[api.IMFieldClientID])
		},
		DuplicateError: func(opts map[string]string, prevChannel string) string {
			return fmt.Sprintf("duplicate client_id %q (already used by %q)", strings.TrimSpace(opts[api.IMFieldClientID]), prevChannel)
		},
	}); err != nil {
		panic(err)
	}
}
