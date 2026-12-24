package dingtalk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"HyperBot/service/adapter/im"
	"github.com/gorilla/websocket"
)

const (
	defaultInitReconnectDelay = time.Second
	defaultMaxReconnectDelay  = 30 * time.Second
	defaultStreamOpenTimeout  = 15 * time.Second
	defaultWriteTimeout       = 10 * time.Second
	streamWorkerLimit         = 8
	webhookExpiryMargin       = 10 * time.Second
	defaultWebhookTTL         = 10 * time.Minute
	tokenRefreshMargin        = 60 * time.Second
)

var errStreamReconnect = errors.New("dingtalk stream reconnect requested")

type webhookKey struct {
	chatType string
	peerID   string
}

type sessionWebhookEntry struct {
	URL       string
	ExpiresAt time.Time
}

// Channel 基于钉钉 Stream WebSocket 协议与 OpenAPI 实现企业内部机器人单/群聊消息与富媒体收发。
type Channel struct {
	id                 string
	clientID           string
	clientSecret       string
	robotCode          string
	apiBaseURL         string
	oapiBaseURL        string
	customBaseURL      bool
	httpClient         *http.Client
	dialer             *websocket.Dialer
	logf               func(format string, args ...any)
	onReady            func(clientID string)
	now                func() time.Time
	maxSessionWebhooks int

	initialReconnectDelay time.Duration
	maxReconnectDelay     time.Duration

	tokenMu        sync.Mutex
	accessToken    string
	tokenExpiresAt time.Time

	webhookMu       sync.RWMutex
	sessionWebhooks map[webhookKey]sessionWebhookEntry
}

var (
	_ im.Channel           = (*Channel)(nil)
	_ im.DirectChannel     = (*Channel)(nil)
	_ im.GroupChannel      = (*Channel)(nil)
	_ im.AttachmentFetcher = (*Channel)(nil)
	_ im.SenderIDLabeler   = (*Channel)(nil)
)

func validateBaseURL(raw, field string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid %s %q", field, raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// New 构造并校验一个钉钉机器人 Stream 模式渠道实例。
func New(cfg Config) (*Channel, error) {
	id := strings.TrimSpace(cfg.ID)
	if id == "" {
		return nil, fmt.Errorf("dingtalk channel id is required")
	}
	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		return nil, fmt.Errorf("dingtalk[%s]: client_id is required", id)
	}
	if strings.ContainsAny(clientID, " \t\r\n") {
		return nil, fmt.Errorf("dingtalk[%s]: client_id must not contain whitespace", id)
	}
	clientSecret := strings.TrimSpace(cfg.ClientSecret)
	if clientSecret == "" {
		return nil, fmt.Errorf("dingtalk[%s]: client_secret is required", id)
	}
	robotCode := strings.TrimSpace(cfg.RobotCode)
	if robotCode == "" {
		return nil, fmt.Errorf("dingtalk[%s]: robot_code is required", id)
	}
	if strings.ContainsAny(robotCode, " \t\r\n") {
		return nil, fmt.Errorf("dingtalk[%s]: robot_code must not contain whitespace", id)
	}

	customBaseURL := false
	apiBaseURL := DefaultAPIBaseURL
	if raw := strings.TrimSpace(cfg.APIBaseURL); raw != "" {
		validated, err := validateBaseURL(raw, "api_base_url")
		if err != nil {
			return nil, fmt.Errorf("dingtalk[%s]: %w", id, err)
		}
		apiBaseURL = validated
		customBaseURL = true
	}
	oapiBaseURL := DefaultOAPIBaseURL
	if raw := strings.TrimSpace(cfg.OAPIBaseURL); raw != "" {
		validated, err := validateBaseURL(raw, "oapi_base_url")
		if err != nil {
			return nil, fmt.Errorf("dingtalk[%s]: %w", id, err)
		}
		oapiBaseURL = validated
		customBaseURL = true
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout:   30 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 15 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
			// 大文件流式上传/下载统一由请求级 context 控制超时。
			Timeout: 0,
		}
	}

	dialer := cfg.Dialer
	if dialer == nil {
		dialer = &websocket.Dialer{
			Proxy:            http.ProxyFromEnvironment,
			HandshakeTimeout: 15 * time.Second,
		}
	}
	logf := cfg.Logger
	if logf == nil {
		logf = func(string, ...any) {}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Channel{
		id:                    id,
		clientID:              clientID,
		clientSecret:          clientSecret,
		robotCode:             robotCode,
		apiBaseURL:            apiBaseURL,
		oapiBaseURL:           oapiBaseURL,
		customBaseURL:         customBaseURL,
		httpClient:            httpClient,
		dialer:                dialer,
		logf:                  logf,
		onReady:               cfg.OnReady,
		now:                   nowFn,
		maxSessionWebhooks:    DefaultMaxSessionWebhooks,
		initialReconnectDelay: defaultInitReconnectDelay,
		maxReconnectDelay:     defaultMaxReconnectDelay,
		sessionWebhooks:       make(map[webhookKey]sessionWebhookEntry),
	}, nil
}

func (c *Channel) ID() string            { return c.id }
func (c *Channel) Platform() string      { return PlatformName }
func (c *Channel) SenderIDLabel() string { return "staff_id" }

func (c *Channel) redactSecret(s string) string {
	if s == "" {
		return s
	}
	if c.clientSecret != "" {
		s = strings.ReplaceAll(s, c.clientSecret, "<redacted>")
	}
	c.tokenMu.Lock()
	tok := c.accessToken
	c.tokenMu.Unlock()
	if tok != "" {
		s = strings.ReplaceAll(s, tok, "<redacted>")
	}
	return s
}

func (c *Channel) redactErr(err error) error {
	if err == nil {
		return nil
	}
	redacted := c.redactSecret(err.Error())
	if redacted == err.Error() {
		return err
	}
	return errors.New(redacted)
}

func (c *Channel) sleepBackoff(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Start 持续维护钉钉 Stream WebSocket 长连接、响应心跳与 ACK 并分发入站消息，直至 ctx 取消或首连鉴权失败。
func (c *Channel) Start(ctx context.Context, onMessage func(context.Context, im.InboundMessage)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if onMessage == nil {
		onMessage = func(context.Context, im.InboundMessage) {}
	}

	delay := c.initialReconnectDelay
	connectedOnce := false
	for {
		if ctx.Err() != nil {
			return nil
		}

		openCtx, openCancel := context.WithTimeout(ctx, defaultStreamOpenTimeout)
		endpoint, ticket, err := c.openStreamConnection(openCtx)
		openCancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !connectedOnce && isFatalAuthError(err) {
				return fmt.Errorf("dingtalk[%s]: authentication failed (%w)", c.id, err)
			}
			c.logf("dingtalk[%s]: stream open failed (%v), retrying in %s", c.id, err, delay)
			if !c.sleepBackoff(ctx, delay) {
				return nil
			}
			delay = min(delay*2, c.maxReconnectDelay)
			continue
		}

		wsURL, err := buildStreamWSURL(endpoint, ticket)
		if err != nil {
			return fmt.Errorf("dingtalk[%s]: invalid stream endpoint: %w", c.id, err)
		}

		conn, _, err := c.dialer.DialContext(ctx, wsURL, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			c.logf("dingtalk[%s]: stream dial failed (%v), retrying in %s", c.id, c.redactErr(err), delay)
			if !c.sleepBackoff(ctx, delay) {
				return nil
			}
			delay = min(delay*2, c.maxReconnectDelay)
			continue
		}

		if !connectedOnce {
			connectedOnce = true
			c.logf("dingtalk[%s]: stream connected (client_id=%s)", c.id, c.clientID)
			if c.onReady != nil {
				c.onReady(c.clientID)
			}
		} else {
			c.logf("dingtalk[%s]: stream reconnected", c.id)
		}
		delay = c.initialReconnectDelay

		connErr := c.serveStreamConn(ctx, conn, onMessage)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(connErr, errStreamReconnect) {
			c.logf("dingtalk[%s]: server requested disconnect, reconnecting immediately", c.id)
			continue
		}
		if connErr != nil {
			c.logf("dingtalk[%s]: stream disconnected (%v), retrying in %s", c.id, c.redactErr(connErr), delay)
		}
		if !c.sleepBackoff(ctx, delay) {
			return nil
		}
		delay = min(delay*2, c.maxReconnectDelay)
	}
}

func (c *Channel) serveStreamConn(
	ctx context.Context,
	conn *websocket.Conn,
	onMessage func(context.Context, im.InboundMessage),
) error {
	connCtx, cancelConn := context.WithCancel(ctx)
	var writeMu sync.Mutex
	var closeOnce sync.Once
	closeConn := func() {
		closeOnce.Do(func() {
			_ = conn.Close()
		})
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-connCtx.Done():
			closeConn()
		case <-done:
		}
	}()

	var wg sync.WaitGroup
	sem := make(chan struct{}, streamWorkerLimit)
	defer func() {
		cancelConn()
		close(done)
		closeConn()
		wg.Wait()
	}()

	writeResp := func(resp streamResponse) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(defaultWriteTimeout))
		return conn.WriteJSON(resp)
	}

	ackFrame := func(msgID, data string) {
		if data == "" {
			data = "{}"
		}
		if err := writeResp(streamResponse{
			Code: http.StatusOK,
			Headers: map[string]string{
				"contentType": "application/json",
				"messageId":   msgID,
			},
			Message: "OK",
			Data:    data,
		}); err != nil {
			c.logf("dingtalk[%s]: stream ack write failed (msg_id=%s): %v", c.id, msgID, c.redactErr(err))
		}
	}

	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}

		var frame streamFrame
		if err := json.Unmarshal(payload, &frame); err != nil {
			c.logf("dingtalk[%s]: ignore malformed stream frame: %v", c.id, err)
			continue
		}

		switch strings.ToUpper(strings.TrimSpace(frame.Type)) {
		case "SYSTEM":
			switch strings.ToLower(strings.TrimSpace(frame.Headers.Topic)) {
			case "ping":
				ackFrame(frame.Headers.MessageID, frame.Data)
			case "disconnect":
				return errStreamReconnect
			}
		case "CALLBACK":
			// 立即回 200 ACK，防止耗时的媒体下载或模型推理触发钉钉重投。
			ackFrame(frame.Headers.MessageID, "{}")
			if strings.TrimSpace(frame.Headers.Topic) != streamBotTopic {
				continue
			}
			msg, wh, ok := parseCallbackMessage(c.id, []byte(frame.Data), c.now())
			if !ok {
				continue
			}
			if wh.URL != "" {
				c.cacheSessionWebhook(webhookKey{chatType: msg.ChatType, peerID: msg.PeerID}, wh)
			}
			select {
			case sem <- struct{}{}:
			case <-connCtx.Done():
				return nil
			}
			wg.Add(1)
			go func(in im.InboundMessage) {
				defer wg.Done()
				defer func() { <-sem }()
				onMessage(ctx, in)
			}(msg)
		case "EVENT":
			ackFrame(frame.Headers.MessageID, "{}")
		}
	}
}
