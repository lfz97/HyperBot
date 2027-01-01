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
	"github.com/hashicorp/golang-lru/v2/expirable"
	dtclient "github.com/open-dingtalk/dingtalk-stream-sdk-go/client"
	dtlogger "github.com/open-dingtalk/dingtalk-stream-sdk-go/logger"
	dtpayload "github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"golang.org/x/sync/singleflight"
)

const (
	defaultInitReconnectDelay = time.Second
	defaultMaxReconnectDelay  = 30 * time.Second
	defaultStreamOpenTimeout  = 15 * time.Second
	defaultKeepAliveIdle      = 120 * time.Second
	streamWorkerLimit         = 8
	webhookExpiryMargin       = 10 * time.Second
	defaultWebhookTTL         = 10 * time.Minute
	tokenRefreshMargin        = 60 * time.Second
)

type sdkLogTarget struct {
	id     uint64
	logf   func(format string, args ...any)
	secret string
}

type sdkLoggerBridge struct {
	mu      sync.RWMutex
	nextID  uint64
	targets []sdkLogTarget
}

var globalSDKLogger = &sdkLoggerBridge{}

func init() {
	dtlogger.SetLogger(globalSDKLogger)
}

func (l *sdkLoggerBridge) register(logf func(format string, args ...any), secret string) func() {
	l.mu.Lock()
	l.nextID++
	id := l.nextID
	l.targets = append(l.targets, sdkLogTarget{id: id, logf: logf, secret: secret})
	l.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			for i, t := range l.targets {
				if t.id == id {
					l.targets = append(l.targets[:i], l.targets[i+1:]...)
					break
				}
			}
			l.mu.Unlock()
		})
	}
}

func (l *sdkLoggerBridge) emit(level, format string, args ...any) {
	l.mu.RLock()
	var sink func(string, ...any)
	var secrets []string
	for _, t := range l.targets {
		if sink == nil && t.logf != nil {
			sink = t.logf
		}
		if t.secret != "" {
			secrets = append(secrets, t.secret)
		}
	}
	l.mu.RUnlock()

	if sink == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	for _, s := range secrets {
		msg = strings.ReplaceAll(msg, s, "<redacted>")
	}
	sink("dingtalk[sdk]: %s: %s", level, msg)
}

// Debugf 刻意置空：上游 SDK 在 Debugf 中会打印包含 clientSecret 的原始 HTTP 请求体。
func (l *sdkLoggerBridge) Debugf(string, ...interface{}) {}

func (l *sdkLoggerBridge) Infof(format string, args ...interface{}) {
	l.emit("info", format, args...)
}

func (l *sdkLoggerBridge) Warningf(format string, args ...interface{}) {
	l.emit("warn", format, args...)
}

func (l *sdkLoggerBridge) Errorf(format string, args ...interface{}) {
	l.emit("error", format, args...)
}

// Fatalf 仅记录日志并脱敏，绝不调用 os.Exit 终止整个守护进程。
func (l *sdkLoggerBridge) Fatalf(format string, args ...interface{}) {
	l.emit("fatal", format, args...)
}

type webhookKey struct {
	chatType string
	peerID   string
}

type sessionWebhookEntry struct {
	URL       string
	ExpiresAt time.Time
}

// Channel 基于官方 dingtalk-stream-sdk-go 长连接与轻量 OpenAPI 实现企业内部机器人单/群聊消息与富媒体收发。
type Channel struct {
	id                 string
	clientID           string
	clientSecret       string
	robotCode          string
	apiBaseURL         string
	oapiBaseURL        string
	customBaseURL      bool
	httpClient         *http.Client
	logf               func(format string, args ...any)
	onReady            func(clientID string)
	now                func() time.Time
	maxSessionWebhooks int

	keepAliveIdle         time.Duration
	initialReconnectDelay time.Duration
	maxReconnectDelay     time.Duration

	tokenMu        sync.Mutex
	tokenFlight    singleflight.Group
	accessToken    string
	tokenExpiresAt time.Time

	sessionWebhooks *expirable.LRU[webhookKey, sessionWebhookEntry]

	readyMu   sync.RWMutex
	readyHook func()
}

var (
	_ im.Channel           = (*Channel)(nil)
	_ im.DirectChannel     = (*Channel)(nil)
	_ im.GroupChannel      = (*Channel)(nil)
	_ im.AttachmentFetcher = (*Channel)(nil)
	_ im.SenderIDLabeler   = (*Channel)(nil)
	_ im.ReadyHook         = (*Channel)(nil)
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
		logf:                  logf,
		onReady:               cfg.OnReady,
		now:                   nowFn,
		maxSessionWebhooks:    DefaultMaxSessionWebhooks,
		keepAliveIdle:         defaultKeepAliveIdle,
		initialReconnectDelay: defaultInitReconnectDelay,
		maxReconnectDelay:     defaultMaxReconnectDelay,
		sessionWebhooks:       expirable.NewLRU[webhookKey, sessionWebhookEntry](DefaultMaxSessionWebhooks, nil, defaultWebhookTTL),
	}, nil
}

func (c *Channel) ID() string            { return c.id }
func (c *Channel) Platform() string      { return PlatformName }
func (c *Channel) SenderIDLabel() string { return "staff_id" }

// SetOnReady 注册渠道建连就绪回调（线程安全，供 im.Manager 触发上线通知）。
func (c *Channel) SetOnReady(fn func()) {
	c.readyMu.Lock()
	c.readyHook = fn
	c.readyMu.Unlock()
}

func (c *Channel) notifyReady() {
	c.readyMu.RLock()
	fn := c.readyHook
	c.readyMu.RUnlock()
	if fn != nil {
		fn()
	}
}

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

func isFatalStreamAuthError(err error) bool {
	if err == nil {
		return false
	}
	if isFatalAuthError(err) {
		return true
	}
	raw := strings.TrimSpace(err.Error())
	var env struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(raw), &env) == nil && env.Code != "" {
		code := strings.ToLower(strings.TrimSpace(env.Code))
		if strings.Contains(code, "invalidclient") ||
			strings.Contains(code, "invalidauthentication") ||
			strings.Contains(code, "authenticationfailed") ||
			strings.Contains(code, "unauthorized") ||
			strings.Contains(code, "invalidappkey") ||
			strings.Contains(code, "forbidden") {
			return true
		}
	}
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "invalidclient") ||
		strings.Contains(lower, "invalidauthentication") ||
		strings.Contains(lower, "authenticationfailed") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "invalidappkey") ||
		strings.Contains(lower, "forbidden")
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

// Start 通过官方 dingtalk-stream-sdk-go 持续维护钉钉 Stream WebSocket 长连接、主动心跳保活、自动重连并分发入站消息。
func (c *Channel) Start(ctx context.Context, onMessage func(context.Context, im.InboundMessage)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if onMessage == nil {
		onMessage = func(context.Context, im.InboundMessage) {}
	}

	unregister := globalSDKLogger.register(c.logf, c.clientSecret)
	defer unregister()

	var (
		dispatchMu sync.Mutex
		stopping   bool
		wg         sync.WaitGroup
		sem        = make(chan struct{}, streamWorkerLimit)
	)

	cli := dtclient.NewStreamClient(
		dtclient.WithAppCredential(dtclient.NewAppCredentialConfig(c.clientID, c.clientSecret)),
		dtclient.WithOpenApiHost(c.apiBaseURL),
		dtclient.WithAutoReconnect(true),
		dtclient.WithKeepAlive(c.keepAliveIdle),
		dtclient.WithMaxPendingHandlers(streamWorkerLimit),
	)
	// 注册原始 CALLBACK 帧处理而非 RegisterChatBotCallbackRouter：
	// 上游 chatbot.BotCallbackDataModel 缺少 isReplyMsg/repliedMsg 字段，且无法保留 content 原始 JSON。
	cli.RegisterCallbackRouter(dtpayload.BotMessageCallbackTopic, func(_ context.Context, df *dtpayload.DataFrame) (*dtpayload.DataFrameResponse, error) {
		ack := dtpayload.NewSuccessDataFrameResponse()
		ack.SetData("{}")
		if df == nil {
			return ack, nil
		}
		msg, wh, ok := parseCallbackMessage(c.id, []byte(df.Data), c.now())
		if !ok {
			return ack, nil
		}
		if wh.URL != "" {
			c.cacheSessionWebhook(webhookKey{chatType: msg.ChatType, peerID: msg.PeerID}, wh)
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return ack, nil
		}
		dispatchMu.Lock()
		if stopping || ctx.Err() != nil {
			dispatchMu.Unlock()
			<-sem
			return ack, nil
		}
		wg.Add(1)
		dispatchMu.Unlock()

		go func(in im.InboundMessage) {
			defer wg.Done()
			defer func() { <-sem }()
			onMessage(ctx, in)
		}(msg)
		return ack, nil
	})

	delay := c.initialReconnectDelay
	if delay <= 0 {
		delay = defaultInitReconnectDelay
	}
	maxDelay := c.maxReconnectDelay
	if maxDelay < delay {
		maxDelay = defaultMaxReconnectDelay
	}

	for {
		if ctx.Err() != nil {
			return nil
		}

		startCtx, startCancel := context.WithTimeout(ctx, defaultStreamOpenTimeout)
		err := cli.Start(startCtx)
		startCancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		redacted := c.redactErr(err)
		if isFatalStreamAuthError(err) {
			return fmt.Errorf("dingtalk[%s]: authentication failed (%w)", c.id, redacted)
		}
		c.logf("dingtalk[%s]: stream open failed (%v), retrying in %s", c.id, redacted, delay)
		if !c.sleepBackoff(ctx, delay) {
			return nil
		}
		delay = min(delay*2, maxDelay)
	}

	c.logf("dingtalk[%s]: stream connected (client_id=%s)", c.id, c.clientID)
	if c.onReady != nil {
		c.onReady(c.clientID)
	}
	if ctx.Err() == nil {
		c.notifyReady()
	}

	<-ctx.Done()
	cli.Close()
	dispatchMu.Lock()
	stopping = true
	dispatchMu.Unlock()
	wg.Wait()
	return nil
}
