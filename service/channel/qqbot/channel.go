package qqbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/gateway"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	wsOpDispatch          = 0
	wsOpHeartbeat         = 1
	wsOpIdentify          = 2
	wsOpResume            = 6
	wsOpReconnect         = 7
	wsOpInvalidSession    = 9
	wsOpHello             = 10
	wsOpHeartbeatACK      = 11
	defaultHeartbeatMS    = 45000
	initialReconnectDelay = time.Second
	maxReconnectDelay     = 30 * time.Second
	defaultHTTPTimeout    = 30 * time.Second
)

// Channel 实现 QQ 官方机器人 WebSocket 长连接与 OpenAPI v2 单聊消息收发。
type Channel struct {
	id         string
	baseURL    string
	httpClient *http.Client
	tokens     *tokenManager
	limiter    *passiveLimiter
	logf       func(format string, args ...any)
	onReady    func(botID, username string)
}

var (
	_ gateway.IMChannel          = (*Channel)(nil)
	_ gateway.IMTypingChannel    = (*Channel)(nil)
	_ gateway.IMCommandRegistrar = (*Channel)(nil)
)

// New 构造并校验一个 QQ 官方 Bot 渠道实例。
func New(cfg Config) (*Channel, error) {
	id := strings.TrimSpace(cfg.ID)
	appID := strings.TrimSpace(cfg.AppID)
	appSecret := strings.TrimSpace(cfg.AppSecret)
	if id == "" {
		return nil, fmt.Errorf("qqbot channel id is required")
	}
	if appID == "" {
		return nil, fmt.Errorf("qqbot[%s]: app_id is required", id)
	}
	if appSecret == "" {
		return nil, fmt.Errorf("qqbot[%s]: app_secret is required", id)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	logf := cfg.Logger
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Channel{
		id:         id,
		baseURL:    baseURL,
		httpClient: httpClient,
		tokens:     newTokenManager(baseURL, appID, appSecret, httpClient),
		limiter:    newPassiveLimiter(),
		logf:       logf,
		onReady:    cfg.OnReady,
	}, nil
}

func (c *Channel) ID() string       { return c.id }
func (c *Channel) Platform() string { return PlatformName }

type wsPayload struct {
	Op int             `json:"op"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
	D  json.RawMessage `json:"d,omitempty"`
}

type wsHello struct {
	HeartbeatInterval int `json:"heartbeat_interval"`
}

type wsReady struct {
	Version   int    `json:"version"`
	SessionID string `json:"session_id"`
	User      struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Bot      bool   `json:"bot"`
	} `json:"user"`
}

type qqC2CEvent struct {
	ID          string              `json:"id"`
	Content     string              `json:"content"`
	Timestamp   string              `json:"timestamp"`
	MessageType int                 `json:"message_type"`
	Author      qqC2CUser           `json:"author"`
	Attachments []qqMediaAttachment `json:"attachments"`
	MsgElements []qqMsgElement      `json:"msg_elements"`
}

type qqC2CUser struct {
	ID         string `json:"id"`
	UserOpenID string `json:"user_openid"`
	Username   string `json:"username"`
	Bot        bool   `json:"bot"`
}

type qqMediaAttachment struct {
	URL          string `json:"url"`
	Filename     string `json:"filename"`
	ContentType  string `json:"content_type"`
	Size         int64  `json:"size"`
	ASRReferText string `json:"asr_refer_text"`
}

type qqMsgElement struct {
	MsgIdx      string              `json:"msg_idx"`
	MessageType int                 `json:"message_type"`
	Content     string              `json:"content"`
	Attachments []qqMediaAttachment `json:"attachments"`
	MsgElements []qqMsgElement      `json:"msg_elements"`
}

// Start 运行 WebSocket 接收主循环并自动指数退避重连，直至 ctx 取消或遇到不可恢复关闭码。
func (c *Channel) Start(ctx context.Context, onMessage func(context.Context, gateway.InboundMessage)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if onMessage == nil {
		onMessage = func(context.Context, gateway.InboundMessage) {}
	}

	var sessionID string
	var lastSeq int64
	var dispatchWG sync.WaitGroup
	defer dispatchWG.Wait()

	backoff := initialReconnectDelay
	for {
		if ctx.Err() != nil {
			return nil
		}

		res := c.runSession(ctx, &sessionID, &lastSeq, onMessage, &dispatchWG, func() {
			backoff = initialReconnectDelay
		})
		if ctx.Err() != nil {
			return nil
		}
		if res.fatalErr != nil {
			return res.fatalErr
		}
		if res.clearSession {
			sessionID = ""
			lastSeq = 0
		}
		if res.err != nil {
			c.logf("qqbot[%s]: disconnected (%v), reconnecting in %s", c.id, res.err, backoff)
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxReconnectDelay {
			backoff = maxReconnectDelay
		}
	}
}

type sessionOutcome struct {
	err          error
	fatalErr     error
	clearSession bool
}

func (c *Channel) runSession(
	ctx context.Context,
	sessionID *string,
	lastSeq *int64,
	onMessage func(context.Context, gateway.InboundMessage),
	dispatchWG *sync.WaitGroup,
	resetBackoff func(),
) sessionOutcome {
	wsURL, err := c.getGatewayURL(ctx)
	if err != nil {
		return sessionOutcome{err: err}
	}

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return sessionOutcome{err: fmt.Errorf("dial gateway: %w", err)}
	}
	conn.SetReadLimit(16 * 1024 * 1024)
	defer conn.Close(websocket.StatusNormalClosure, "")

	var hello wsPayload
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		return sessionOutcome{err: fmt.Errorf("read hello: %w", err)}
	}
	if hello.Op != wsOpHello {
		return sessionOutcome{err: fmt.Errorf("expected HELLO (op 10), got op %d", hello.Op)}
	}
	var hd wsHello
	_ = json.Unmarshal(hello.D, &hd)
	hbInterval := time.Duration(hd.HeartbeatInterval) * time.Millisecond
	if hbInterval <= 0 {
		hbInterval = defaultHeartbeatMS * time.Millisecond
	}

	tok, err := c.tokens.get(ctx)
	if err != nil {
		return sessionOutcome{err: err}
	}

	var writeMu sync.Mutex
	writeJSON := func(wctx context.Context, v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsjson.Write(wctx, conn, v)
	}

	if *sessionID != "" && *lastSeq > 0 {
		resume := map[string]any{
			"op": wsOpResume,
			"d": map[string]any{
				"token":      "QQBot " + tok,
				"session_id": *sessionID,
				"seq":        *lastSeq,
			},
		}
		if err := writeJSON(ctx, resume); err != nil {
			return sessionOutcome{err: fmt.Errorf("send resume: %w", err)}
		}
	} else {
		identify := map[string]any{
			"op": wsOpIdentify,
			"d": map[string]any{
				"token":   "QQBot " + tok,
				"intents": IntentGroupAndC2C,
				"shard":   []int{0, 1},
				"properties": map[string]string{
					"$os":      runtime.GOOS,
					"$browser": "hyperbot",
					"$device":  "hyperbot",
				},
			},
		}
		if err := writeJSON(ctx, identify); err != nil {
			return sessionOutcome{err: fmt.Errorf("send identify: %w", err)}
		}
	}

	var seqAtomic atomic.Int64
	seqAtomic.Store(*lastSeq)
	hbCtx, hbCancel := context.WithCancel(ctx)
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				var d any
				if s := seqAtomic.Load(); s > 0 {
					d = s
				}
				if err := writeJSON(hbCtx, map[string]any{"op": wsOpHeartbeat, "d": d}); err != nil {
					if hbCtx.Err() == nil {
						c.logf("qqbot[%s]: heartbeat write failed: %v", c.id, err)
					}
					return
				}
			}
		}
	}()
	defer func() {
		hbCancel()
		<-hbDone
	}()

	for {
		var p wsPayload
		if err := wsjson.Read(ctx, conn, &p); err != nil {
			if ctx.Err() != nil {
				return sessionOutcome{}
			}
			return classifyCloseError(c.id, err, func() { c.tokens.invalidate(tok) })
		}
		if p.S != nil && *p.S > 0 {
			*lastSeq = *p.S
			seqAtomic.Store(*p.S)
		}

		switch p.Op {
		case wsOpDispatch:
			switch p.T {
			case "READY":
				var r wsReady
				if err := json.Unmarshal(p.D, &r); err == nil {
					*sessionID = r.SessionID
					resetBackoff()
					c.logf("qqbot[%s]: connected as %s (id=%s)", c.id, r.User.Username, r.User.ID)
					if c.onReady != nil {
						c.onReady(r.User.ID, r.User.Username)
					}
				}
			case "RESUMED":
				resetBackoff()
				c.logf("qqbot[%s]: session resumed", c.id)
			case "C2C_MESSAGE_CREATE":
				msg, ok := c.parseC2CEvent(p.D)
				if !ok {
					continue
				}
				c.limiter.observeInbound(msg.MessageID, msg.Timestamp)
				dispatchWG.Add(1)
				go func(in gateway.InboundMessage) {
					defer dispatchWG.Done()
					onMessage(ctx, in)
				}(msg)
			}
		case wsOpReconnect:
			return sessionOutcome{err: errors.New("server requested reconnect"), clearSession: false}
		case wsOpInvalidSession:
			return sessionOutcome{err: errors.New("invalid session"), clearSession: true}
		case wsOpHeartbeatACK:
		}
	}
}

func classifyCloseError(channelID string, err error, invalidateToken func()) sessionOutcome {
	status := websocket.CloseStatus(err)
	switch status {
	case 4014:
		return sessionOutcome{fatalErr: fmt.Errorf("qqbot[%s]: unauthorized intents (close 4014)", channelID)}
	case 4914:
		return sessionOutcome{fatalErr: fmt.Errorf("qqbot[%s]: bot is delisted/sandbox-only (close 4914)", channelID)}
	case 4915:
		return sessionOutcome{fatalErr: fmt.Errorf("qqbot[%s]: bot is banned (close 4915)", channelID)}
	case 4008, 4009:
		return sessionOutcome{err: err, clearSession: false}
	case 4006, 4007:
		invalidateToken()
		return sessionOutcome{err: err, clearSession: true}
	default:
		if status == 4004 {
			invalidateToken()
		}
		return sessionOutcome{err: err, clearSession: true}
	}
}

func (c *Channel) parseC2CEvent(raw json.RawMessage) (gateway.InboundMessage, bool) {
	var ev qqC2CEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		c.logf("qqbot[%s]: decode C2C_MESSAGE_CREATE failed: %v", c.id, err)
		return gateway.InboundMessage{}, false
	}
	if ev.Author.Bot {
		return gateway.InboundMessage{}, false
	}
	peerID := strings.TrimSpace(ev.Author.UserOpenID)
	if peerID == "" {
		peerID = strings.TrimSpace(ev.Author.ID)
	}
	if peerID == "" {
		return gateway.InboundMessage{}, false
	}

	var parts []string
	if ev.MessageType == 103 && len(ev.MsgElements) > 0 {
		for _, q := range collectQuotedText(ev.MsgElements) {
			parts = append(parts, "[Quoted: "+q+"]")
		}
	}
	if content := strings.TrimSpace(ev.Content); content != "" {
		parts = append(parts, content)
	}

	var atts []gateway.InboundAttachment
	for _, a := range ev.Attachments {
		atts = append(atts, gateway.InboundAttachment{
			URL:          a.URL,
			Filename:     a.Filename,
			ContentType:  a.ContentType,
			Size:         a.Size,
			ASRReferText: a.ASRReferText,
		})
	}

	ts := time.Now()
	if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(ev.Timestamp)); err == nil {
		ts = parsed
	}

	return gateway.InboundMessage{
		ChannelID:   c.id,
		Platform:    PlatformName,
		ChatType:    gateway.ChatTypeC2C,
		PeerID:      peerID,
		SenderID:    peerID,
		MessageID:   strings.TrimSpace(ev.ID),
		Text:        strings.Join(parts, "\n"),
		Attachments: atts,
		Timestamp:   ts,
	}, true
}

func collectQuotedText(elems []qqMsgElement) []string {
	var out []string
	for _, el := range elems {
		if txt := strings.TrimSpace(el.Content); txt != "" {
			out = append(out, txt)
		}
		if len(el.MsgElements) > 0 {
			out = append(out, collectQuotedText(el.MsgElements)...)
		}
	}
	return out
}
