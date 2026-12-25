package telegram

import (
	"net/http"

	"HyperBot/service/api"
)

const (
	// DefaultBaseURL 是 Telegram Bot API 默认接入地址。
	DefaultBaseURL = "https://api.telegram.org"

	// PlatformName 是该渠道在 Gateway 中上报的平台标识。
	PlatformName = api.IMPlatformTelegram

	// MaxMessageUTF16Units 是 Telegram 单条文本消息的 UTF-16 代码单元上限。
	MaxMessageUTF16Units = 4096

	// DefaultChunkRunes 是发送长文本前的软拆分字符阈值（为 HTML 转义标签预留空间）。
	DefaultChunkRunes = 3800

	// MaxCaptionUTF16Units 是 Telegram 富媒体内联标题（caption）的 UTF-16 代码单元上限。
	MaxCaptionUTF16Units = 1024

	// DefaultPollTimeout 是 getUpdates 长轮询的默认服务端挂起秒数。
	DefaultPollTimeout = 30
)

// Config 描述构造单个 Telegram Bot 渠道实例所需的参数。
type Config struct {
	ID          string
	BotToken    string
	BaseURL     string
	Proxy       string
	HTTPClient  *http.Client
	PollTimeout int
	Logger      func(format string, args ...any)
	OnReady     func(botID, username string)
}
