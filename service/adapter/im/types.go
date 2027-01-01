package im

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/api"

	"github.com/google/uuid"
)

// ErrPermanentDownload 标识不可重试的入站附件下载错误（例如 4xx 或 Telegram 20 MB 官方下载上限）。
var ErrPermanentDownload = errors.New("permanent attachment download error")

const (
	ChatTypeC2C   = "c2c"
	ChatTypeGroup = "group"

	// SystemNoticePrefix 是 IM 适配器发出的系统/状态类消息统一前缀，用于与 Agent 回复和 send_message 推送区分。
	SystemNoticePrefix = "[系统]"

	// QueuedNoticeText 是运行中收到追加/插队消息时的即时回执文案。
	QueuedNoticeText = SystemNoticePrefix + " 消息已入队，请稍等。"
)

// ConversationKey 唯一标识一个 IM 会话窗口（单聊或群聊），统一用于会话键派生、活跃会话映射与回邮去重。
type ConversationKey struct {
	ChannelID string
	ChatType  string
	PeerID    string
}

// Normalize 规范化会话窗口主键：去除首尾空白、ChatType 小写化且空值回落 ChatTypeC2C。
func (k ConversationKey) Normalize() ConversationKey {
	k.ChannelID = strings.TrimSpace(k.ChannelID)
	k.ChatType = strings.ToLower(strings.TrimSpace(k.ChatType))
	if k.ChatType == "" {
		k.ChatType = ChatTypeC2C
	}
	k.PeerID = strings.TrimSpace(k.PeerID)
	return k
}

// Valid 判断会话窗口三要素是否齐全。
func (k ConversationKey) Valid() bool {
	return k.ChannelID != "" && k.ChatType != "" && k.PeerID != ""
}

// UserID 返回单/群聊统一的会话归属 UserID（<channelId>:<chatType>:<peerId>）。
func (k ConversationKey) UserID() string {
	k = k.Normalize()
	return k.ChannelID + ":" + k.ChatType + ":" + k.PeerID
}

// NewSessionID 生成该会话窗口的新会话 ID（<channelId>:<chatType>:<peerId>:<short-uuid>）。
func (k ConversationKey) NewSessionID() string {
	k = k.Normalize()
	return k.UserID() + ":" + shortID(uuid.NewString())
}

// DeliveryRoute 描述某 SessionKey 对应的出站回邮窗口与可选被动回复消息 ID。
type DeliveryRoute struct {
	Conversation ConversationKey
	ReplyToMsgID string
	UpdatedAt    time.Time
}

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
	SenderName  string
	MessageID   string
	RefID       string
	Text        string
	Quote       *InboundQuote
	Attachments []InboundAttachment
	Timestamp   time.Time
}

// OutboundMessage 描述向 IM 渠道发送的出站文本或本地媒体消息（单聊/群聊语义由 DirectChannel / GroupChannel 接口区分）。
type OutboundMessage struct {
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

// Channel 定义网关消费单个 IM 渠道身份标识与长连接生命周期的最小基础契约。
// 单聊与群聊出站发送能力分别由 DirectChannel 与 GroupChannel 独立声明，渠道至少须实现其一。
type Channel interface {
	ID() string
	Platform() string
	Start(ctx context.Context, onMessage func(context.Context, InboundMessage)) error
}

// DirectChannel 是支持单聊（c2c）出站发送的 IM 渠道能力接口。
type DirectChannel interface {
	SendC2C(ctx context.Context, msg OutboundMessage) (SendResult, error)
}

// GroupChannel 是支持群聊（group）出站发送的 IM 渠道能力接口。
type GroupChannel interface {
	SendGroup(ctx context.Context, msg OutboundMessage) (SendResult, error)
}

// SenderIDLabeler 是 Channel 的可选扩展接口，用于声明未授权回执中向用户展示的 ID 标签名。
type SenderIDLabeler interface {
	SenderIDLabel() string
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

// ReadyHook 是 Channel 的可选扩展接口，用于在渠道建连就绪或经监督重连恢复时向 Manager 报告上线事件。
// Manager 在每次运行渠道前注册回调；渠道仅应在真正可服务时调用该回调，避免在 SDK 内部短闪断重连时频繁触发。
type ReadyHook interface {
	SetOnReady(fn func())
}

// Binding 描述单个 IM 渠道实例与目标 Agent 的严格 1:1 绑定（AgentID 必填且不可重复）、白名单与身份标签。
type Binding struct {
	Channel       Channel
	AgentID       string
	AllowUsers    []string
	SenderIDLabel string
}

// ManagerOptions 描述构造 IM 运行时适配器 Manager 所需的依赖与配置。
type ManagerOptions struct {
	Port                    adapter.Port
	Bindings                []Binding
	SessionStore            SessionStore
	DBPath                  string
	InboxDir                string
	HTTPClient              *http.Client
	RetryBase               time.Duration
	ChannelRestartInitDelay time.Duration
	ChannelRestartMaxDelay  time.Duration
	ChannelStableRunMin     time.Duration
	Now                     func() time.Time
	OnSessionRotate         func(oldKey, newKey api.SessionKey) (int, error)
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
