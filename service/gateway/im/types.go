package im

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"HyperBot/service/api"
)

// ErrPermanentDownload 标识不可重试的入站附件下载错误（例如 4xx 或 Telegram 20 MB 官方下载上限）。
var ErrPermanentDownload = errors.New("permanent attachment download error")

const (
	ChatTypeC2C        = "c2c"
	ChatTypeGroup      = "group"
	DefaultInboxFolder = "im_inbox"

	// SendToolName 是监听模式下动态注入给已绑定 IM 渠道的主 Agent 的出站发送工具名。
	SendToolName = "im_send"

	// QueuedNoticeText 是运行中收到追加/插队消息时的即时回执文案。
	QueuedNoticeText = "消息已入队，请稍等。"
)

// InboundAttachment 描述入站 IM 消息携带的单个附件元数据。
type InboundAttachment struct {
	URL          string
	FileID       string
	Filename     string
	ContentType  string
	Size         int64
	ASRReferText string
}

// InboundQuote 描述入站消息引用的历史消息文本与附件元数据。
type InboundQuote struct {
	RefID       string
	Text        string
	Attachments []InboundAttachment
}

// InboundMessage 描述归一化后的跨平台入站 IM 消息。
type InboundMessage struct {
	ChannelID   string
	Platform    string
	ChatType    string
	PeerID      string
	SenderID    string
	MessageID   string
	RefID       string
	Text        string
	Quote       *InboundQuote
	Attachments []InboundAttachment
	Timestamp   time.Time
}

// OutboundMessage 描述向 IM 渠道发送的出站文本或本地媒体消息。
type OutboundMessage struct {
	ChatType     string
	PeerID       string
	ReplyToMsgID string
	Text         string
	FilePath     string
	MediaType    string // "", "auto", "image", "video", "voice", "file"
}

// SendResult 描述 IM 渠道发送成功后的回执信息。
type SendResult struct {
	MessageID  string
	RefID      string
	MediaRefID string
}

// Channel 定义网关消费单个 IM 渠道长连接与出站发送的统一契约。
type Channel interface {
	ID() string
	Platform() string
	Start(ctx context.Context, onMessage func(context.Context, InboundMessage)) error
	Send(ctx context.Context, msg OutboundMessage) (SendResult, error)
}

// TypingChannel 是 Channel 的可选扩展接口，用于在处理耗时轮次时发送“正在输入”通知。
type TypingChannel interface {
	NotifyTyping(ctx context.Context, peerID, replyToMsgID string, seconds int) error
}

// Command 描述网关内置且可同步到 IM 平台（如指令面板/快捷命令列表）的斜杠指令元数据。
type Command struct {
	Command     string
	Description string
}

// CommandRegistrar 是 Channel 的可选扩展接口，用于在监听模式启动时将网关斜杠指令同步到平台侧。
type CommandRegistrar interface {
	SyncCommands(ctx context.Context, commands []Command) error
}

// AttachmentFetcher 是 Channel 的可选扩展接口，供需要鉴权、独立代理或两阶段取链（如 Telegram getFile）的平台直接打开入站附件流。
type AttachmentFetcher interface {
	FetchAttachment(ctx context.Context, att InboundAttachment) (body io.ReadCloser, contentLength int64, err error)
}

// Binding 描述单个 IM 渠道实例到目标 Agent 与白名单用户的绑定关系。
type Binding struct {
	Channel    Channel
	AgentID    string
	AllowUsers []string
}

// Host 定义 IM 编排器对宿主 Gateway 所需的最小运行时接口。
type Host interface {
	Submit(key api.SessionKey, prompt string) (reqID string, queued bool, ok bool)
	StartGoal(key api.SessionKey, objective string) error
	InterruptAndDrainQueued(key api.SessionKey) (recalled []string, interrupted bool)
	Reload(agentID string) error
}

// ManagerOptions 描述构造 IM 运行时编排器 Manager 所需的依赖与配置。
type ManagerOptions struct {
	Host            Host
	HasAgent        func(agentID string) bool
	Bindings        []Binding
	ConfigPath      string
	InboxDir        string
	ParseAllowUsers func(data []byte) (map[string][]string, error)
	HTTPClient      *http.Client
	RetryBase       time.Duration
	Now             func() time.Time
}

// ParseAllowUsers 将配置中的 allow_users 列表归一化为集合及全量放行标记（"*"）。
func ParseAllowUsers(list []string) (map[string]struct{}, bool) {
	allow := make(map[string]struct{}, len(list))
	allowAll := false
	for _, u := range list {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if u == "*" {
			allowAll = true
			continue
		}
		allow[u] = struct{}{}
	}
	return allow, allowAll
}
