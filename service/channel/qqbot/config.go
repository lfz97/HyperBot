package qqbot

import "net/http"

const (
	// DefaultBaseURL 是 QQ 机器人官方 OpenAPI 接入域名。
	DefaultBaseURL = "https://api.bot.qq.com"

	// PlatformName 是该渠道在 Gateway 中上报的平台标识。
	PlatformName = "qq"

	// IntentGroupAndC2C 订阅群聊与单聊消息事件（含 C2C_MESSAGE_CREATE）。
	IntentGroupAndC2C = 1 << 25

	// MaxDirectUploadBytes 是 QQ 官方单聊富媒体二进制直传上限（5 MB）。
	MaxDirectUploadBytes = 5 * 1024 * 1024

	// MaxTextRunes 是单条 QQ 文本消息的拆分阈值。
	MaxTextRunes = 2000
)

// Config 描述构造单个 QQ 官方 Bot 渠道实例所需的连接参数。
type Config struct {
	ID         string
	AppID      string
	AppSecret  string
	BaseURL    string
	HTTPClient *http.Client
	Logger     func(format string, args ...any)
	OnReady    func(botID, username string)
}
