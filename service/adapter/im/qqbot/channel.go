package qqbot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"HyperBot/service/adapter/im"

	qqapi "github.com/ProgramCX/GoQQBot/pkg/api"
	qqrobot "github.com/ProgramCX/GoQQBot/pkg/api/robot"
	qqconfig "github.com/ProgramCX/GoQQBot/pkg/config"
	"github.com/ProgramCX/GoQQBot/pkg/goqqrobot"
	qqmsg "github.com/ProgramCX/GoQQBot/pkg/message"
	qqtypes "github.com/ProgramCX/GoQQBot/shared/types"
)

const (
	qqAPIHost             = "api.bot.qq.com"
	maxQuoteElementDepth  = 8
	botPoolWorkers        = 8
	botPoolQueueSize      = 128
	botShutdownTimeout    = 10 * time.Second
	defaultReadyGrace     = 2 * time.Second
	readyProbeInitBackoff = 500 * time.Millisecond
	readyProbeMaxBackoff  = 10 * time.Second
)

// Channel 基于 GoQQBot SDK 实现 QQ 官方机器人 WebSocket 长连接与 OpenAPI v2 单聊消息收发。
type Channel struct {
	id             string
	appID          string
	appSecret      string
	httpClient     *http.Client
	apiClient      *qqapi.Client
	robotClient    *qqrobot.Client
	limiter        *passiveLimiter
	logf           func(format string, args ...any)
	onReady        func(botID, username string)
	wsConfig       qqconfig.WebSocket
	readyGrace     time.Duration
	readyProbeInit time.Duration
	readyProbeMax  time.Duration

	readyMu   sync.RWMutex
	readyHook func()
}

var (
	_ im.Channel          = (*Channel)(nil)
	_ im.DirectChannel    = (*Channel)(nil)
	_ im.TypingChannel    = (*Channel)(nil)
	_ im.CommandRegistrar = (*Channel)(nil)
	_ im.ReadyHook        = (*Channel)(nil)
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
		httpClient = newDefaultHTTPClient()
	}

	if baseURL != DefaultBaseURL {
		target, err := url.Parse(baseURL)
		if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
			return nil, fmt.Errorf("qqbot[%s]: invalid base_url %q", id, cfg.BaseURL)
		}
		cloned := *httpClient
		base := cloned.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		cloned.Transport = &baseURLRewriteTransport{
			base:   base,
			target: target,
		}
		httpClient = &cloned
	}

	logf := cfg.Logger
	if logf == nil {
		logf = func(string, ...any) {}
	}

	apiClient := qqapi.NewClient(appID, appSecret, qqapi.WithHTTPClient(httpClient))
	robotClient := qqrobot.NewClient(apiClient)

	return &Channel{
		id:          id,
		appID:       appID,
		appSecret:   appSecret,
		httpClient:  httpClient,
		apiClient:   apiClient,
		robotClient: robotClient,
		limiter:     newPassiveLimiter(),
		logf:        logf,
		onReady:     cfg.OnReady,
	}, nil
}

func (c *Channel) ID() string       { return c.id }
func (c *Channel) Platform() string { return PlatformName }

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

func newDefaultHTTPClient() *http.Client {
	// Timeout stays 0 so large multipart uploads are bounded by caller ctx instead of a fixed 30s cap.
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

type baseURLRewriteTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (t *baseURLRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || req.URL.Host != qqAPIHost {
		return t.base.RoundTrip(req)
	}
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = t.target.Scheme
	cloned.URL.Host = t.target.Host
	cloned.Host = t.target.Host
	if prefix := strings.TrimRight(t.target.Path, "/"); prefix != "" {
		if cloned.URL.Path == "" {
			cloned.URL.Path = prefix
		} else if strings.HasPrefix(cloned.URL.Path, "/") {
			cloned.URL.Path = prefix + cloned.URL.Path
		} else {
			cloned.URL.Path = prefix + "/" + cloned.URL.Path
		}
		if cloned.URL.RawPath != "" {
			rawPrefix := strings.TrimRight(t.target.EscapedPath(), "/")
			if strings.HasPrefix(cloned.URL.RawPath, "/") {
				cloned.URL.RawPath = rawPrefix + cloned.URL.RawPath
			} else {
				cloned.URL.RawPath = rawPrefix + "/" + cloned.URL.RawPath
			}
		}
	}
	return t.base.RoundTrip(cloned)
}

// Start 运行 GoQQBot WebSocket 接收主循环并自动重连，直至 ctx 取消或遇到不可恢复错误。
func (c *Channel) Start(ctx context.Context, onMessage func(context.Context, im.InboundMessage)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if onMessage == nil {
		onMessage = func(context.Context, im.InboundMessage) {}
	}

	botCfg := qqconfig.Config{
		Bot: qqconfig.Bot{
			AppId:     c.appID,
			AppSecret: c.appSecret,
		},
		Connection: qqconfig.Connection{
			Mode:      "websocket",
			WebSocket: c.wsConfig,
		},
		Runtime: qqconfig.Runtime{
			Pool: qqconfig.ServerPool{
				Workers:   botPoolWorkers,
				QueueSize: botPoolQueueSize,
			},
			ShutdownTimeout: botShutdownTimeout,
		},
	}

	bot, err := goqqrobot.NewWithConfig(
		botCfg,
		nil,
		goqqrobot.WithAPIClient(c.apiClient),
		goqqrobot.WithLogger(newLogfLogger(c.id, c.logf)),
		goqqrobot.WithErrorHandler(func(_ *qqtypes.Context, err error) {
			c.logf("qqbot[%s]: event error: %v", c.id, err)
		}),
	)
	if err != nil {
		return fmt.Errorf("qqbot[%s]: init bot: %w", c.id, err)
	}

	// Do not register OnCommand so slash commands pass through to OnMessage untouched for Gateway handling.
	bot.OnMessage(qqmsg.C2C_MESSAGE_CREATE, func(evCtx *qqtypes.Context) error {
		if evCtx == nil || evCtx.Payload == nil {
			return nil
		}
		rec, err := qqmsg.DecodeReceived(qqmsg.C2C_MESSAGE_CREATE, evCtx.Payload.D)
		if err != nil {
			c.logf("qqbot[%s]: decode C2C_MESSAGE_CREATE failed: %v", c.id, err)
			return nil
		}
		msg, ok := c.convertC2CReceived(rec)
		if !ok {
			return nil
		}
		c.limiter.observeInbound(msg.MessageID, msg.Timestamp)
		onMessage(evCtx.RequestContext(), msg)
		return nil
	})

	profileCtx, cancelProfile := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var profile *qqrobot.Profile
		err := c.withAuthRetry(profileCtx, func() error {
			profile = nil
			var callErr error
			profile, callErr = c.robotClient.GetProfile(profileCtx)
			if profile != nil {
				return nil
			}
			return callErr
		})
		if err != nil {
			if profileCtx.Err() == nil {
				c.logf("qqbot[%s]: profile lookup failed: %v", c.id, err)
			}
			return
		}
		if profile == nil {
			return
		}
		c.logf("qqbot[%s]: connected as %s (id=%s)", c.id, profile.Username, profile.ID)
		if c.onReady != nil {
			c.onReady(profile.ID, profile.Username)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.waitGatewayAndNotifyReady(profileCtx)
	}()
	defer func() {
		cancelProfile()
		wg.Wait()
	}()

	err = bot.Run(ctx)
	if ctx.Err() != nil && (err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return nil
	}
	return err
}

func (c *Channel) waitGatewayAndNotifyReady(ctx context.Context) {
	delay := c.readyProbeInit
	if delay <= 0 {
		delay = readyProbeInitBackoff
	}
	maxDelay := c.readyProbeMax
	if maxDelay <= 0 {
		maxDelay = readyProbeMaxBackoff
	}
	if maxDelay < delay {
		maxDelay = delay
	}
	grace := c.readyGrace
	if grace <= 0 {
		grace = defaultReadyGrace
	}

	for ctx.Err() == nil {
		var endpoint string
		err := c.withAuthRetry(ctx, func() error {
			endpoint = ""
			var callErr error
			endpoint, callErr = c.apiClient.Gateway(ctx)
			if strings.TrimSpace(endpoint) != "" {
				return nil
			}
			return callErr
		})
		if ctx.Err() != nil {
			return
		}
		if err == nil && strings.TrimSpace(endpoint) != "" {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, maxDelay)
	}

	timer := time.NewTimer(grace)
	select {
	case <-ctx.Done():
		timer.Stop()
		return
	case <-timer.C:
	}
	if ctx.Err() == nil {
		c.notifyReady()
	}
}

func (c *Channel) convertC2CReceived(rec *qqmsg.Received) (im.InboundMessage, bool) {
	if rec == nil || rec.Author.Bot {
		return im.InboundMessage{}, false
	}
	peerID := strings.TrimSpace(rec.SenderID())
	if peerID == "" {
		return im.InboundMessage{}, false
	}

	refID := strings.TrimSpace(rec.MessageScene.MessageIndex())
	quotedRefID := strings.TrimSpace(rec.MessageScene.ReferencedIndex())

	var qTexts []string
	var qAtts []im.InboundAttachment
	if len(rec.MsgElements) > 0 {
		collectQuotedElements(rec.MsgElements, 1, &quotedRefID, &qTexts, &qAtts)
	}

	var quote *im.InboundQuote
	if quotedRefID != "" || len(qTexts) > 0 || len(qAtts) > 0 {
		quote = &im.InboundQuote{
			RefID:       quotedRefID,
			Text:        strings.Join(qTexts, "\n"),
			Attachments: qAtts,
		}
	}

	var atts []im.InboundAttachment
	for _, a := range rec.Attachments {
		atts = append(atts, convertQQAttachment(a))
	}

	ts := time.Now()
	if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(rec.Timestamp)); err == nil {
		ts = parsed
	}

	return im.InboundMessage{
		ChannelID:   c.id,
		Platform:    PlatformName,
		ChatType:    im.ChatTypeC2C,
		PeerID:      peerID,
		SenderID:    peerID,
		MessageID:   strings.TrimSpace(rec.ID),
		RefID:       refID,
		Text:        strings.TrimSpace(rec.Content),
		Quote:       quote,
		Attachments: atts,
		Timestamp:   ts,
	}, true
}

func collectQuotedElements(
	elems []qqmsg.MsgElement,
	depth int,
	refID *string,
	texts *[]string,
	atts *[]im.InboundAttachment,
) {
	if depth > maxQuoteElementDepth {
		return
	}
	for _, el := range elems {
		if *refID == "" {
			if idx := strings.TrimSpace(el.MessageIndex); idx != "" {
				*refID = idx
			}
		}
		if txt := strings.TrimSpace(el.Content); txt != "" {
			*texts = append(*texts, txt)
		} else if el.ARK != nil {
			if prompt := strings.TrimSpace(el.ARK.Prompt); prompt != "" {
				*texts = append(*texts, prompt)
			}
		}
		for _, a := range el.Attachments {
			*atts = append(*atts, convertQQAttachment(a))
		}
		if len(el.MsgElements) > 0 {
			collectQuotedElements(el.MsgElements, depth+1, refID, texts, atts)
		}
	}
}

func convertQQAttachment(a qqmsg.ReceivedAttachment) im.InboundAttachment {
	attURL := strings.TrimSpace(a.URL)
	if attURL == "" {
		attURL = strings.TrimSpace(a.VoiceWAVURL)
	}
	return im.InboundAttachment{
		URL:          attURL,
		Filename:     a.Filename,
		ContentType:  string(a.ContentType),
		Size:         a.Size,
		ASRReferText: a.ASRReferText,
	}
}

type logfWriter struct {
	channelID string
	logf      func(format string, args ...any)
}

func (w logfWriter) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\r\n")
	if msg != "" {
		w.logf("qqbot[%s]: %s", w.channelID, msg)
	}
	return len(p), nil
}

func newLogfLogger(channelID string, logf func(format string, args ...any)) *slog.Logger {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	handler := slog.NewTextHandler(logfWriter{channelID: channelID, logf: logf}, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})
	return slog.New(handler)
}
