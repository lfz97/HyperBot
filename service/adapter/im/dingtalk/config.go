package dingtalk

import (
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// PlatformName 是该渠道在 Gateway 中上报的平台标识。
	PlatformName = "dingtalk"

	// DefaultAPIBaseURL 是钉钉新版 OpenAPI / Stream 接入地址。
	DefaultAPIBaseURL = "https://api.dingtalk.com"

	// DefaultOAPIBaseURL 是钉钉旧版 OAPI（媒体上传等）默认接入地址。
	DefaultOAPIBaseURL = "https://oapi.dingtalk.com"

	// DefaultChunkRunes 是发送长 Markdown 文本前的软拆分字符阈值。
	DefaultChunkRunes = 3800

	// DefaultMaxSessionWebhooks 是内存缓存 sessionWebhook 的最大条目数。
	DefaultMaxSessionWebhooks = 512

	// MaxMediaBytes 是钉钉媒体上传单文件上限（20 MiB）。
	MaxMediaBytes = 20 << 20

	streamBotTopic = "/v1.0/im/bot/messages/get"
)

// Config 描述构造单个钉钉企业内部机器人（Stream 模式）渠道实例所需的参数。
type Config struct {
	ID          string
	ClientID    string
	ClientSecret string
	RobotCode   string // 可选，留空时默认复用 ClientID。
	APIBaseURL  string
	OAPIBaseURL string
	HTTPClient  *http.Client
	Dialer      *websocket.Dialer
	Logger      func(format string, args ...any)
	OnReady     func(clientID string)
	Now         func() time.Time
}
