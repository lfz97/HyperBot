package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"HyperBot/service/adapter/im"
	tgbot "github.com/go-telegram/bot"
	tgmodels "github.com/go-telegram/bot/models"
)

const defaultSetupTimeout = 15 * time.Second

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.cancel)
	return err
}

// defaultDeadlineHTTPClient 为无显式 deadline 的请求（例如 go-telegram/bot 的 getUpdates 长轮询）补充兜底超时，
// 同时保留媒体上传/下载等请求自带的更长 context deadline。
type defaultDeadlineHTTPClient struct {
	client         *http.Client
	defaultTimeout time.Duration
}

func (d *defaultDeadlineHTTPClient) Do(req *http.Request) (*http.Response, error) {
	if _, hasDeadline := req.Context().Deadline(); hasDeadline || d.defaultTimeout <= 0 {
		return d.client.Do(req)
	}
	ctx, cancel := context.WithTimeout(req.Context(), d.defaultTimeout)
	resp, err := d.client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// Channel 基于 github.com/go-telegram/bot 实现 Telegram Bot API 长轮询接收与单聊消息/富媒体收发。
type Channel struct {
	id          string
	botToken    string
	baseURL     string
	httpClient  *http.Client
	bot         *tgbot.Bot
	pollTimeout int
	logf        func(format string, args ...any)
	onReady     func(botID, username string)

	mu          sync.RWMutex
	botUsername string
	onMessage   func(context.Context, im.InboundMessage)
	pollCancel  context.CancelFunc
	fatalErr    error
	readyHook   func()
}

var (
	_ im.Channel           = (*Channel)(nil)
	_ im.DirectChannel     = (*Channel)(nil)
	_ im.TypingChannel     = (*Channel)(nil)
	_ im.CommandRegistrar  = (*Channel)(nil)
	_ im.AttachmentFetcher = (*Channel)(nil)
	_ im.ReadyHook         = (*Channel)(nil)
)

func extractBotID(token string) string {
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

// New 构造并校验一个 Telegram Bot 渠道实例（离线构造，不发起网络请求）。
func New(cfg Config) (*Channel, error) {
	id := strings.TrimSpace(cfg.ID)
	if id == "" {
		return nil, fmt.Errorf("telegram channel id is required")
	}
	token := strings.TrimSpace(cfg.BotToken)
	if extractBotID(token) == "" {
		return nil, fmt.Errorf("telegram[%s]: bot_token must be <bot_id>:<secret>", id)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	} else {
		u, err := url.Parse(baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("telegram[%s]: invalid base_url %q", id, baseURL)
		}
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		proxyFn := http.ProxyFromEnvironment
		if rawProxy := strings.TrimSpace(cfg.Proxy); rawProxy != "" {
			pu, err := url.Parse(rawProxy)
			if err != nil || pu.Host == "" {
				return nil, fmt.Errorf("telegram[%s]: invalid proxy URL %q", id, rawProxy)
			}
			switch strings.ToLower(pu.Scheme) {
			case "http", "https", "socks5", "socks5h":
			default:
				return nil, fmt.Errorf("telegram[%s]: unsupported proxy scheme %q", id, pu.Scheme)
			}
			proxyFn = http.ProxyURL(pu)
		}
		httpClient = &http.Client{
			Transport: &http.Transport{
				Proxy: proxyFn,
				DialContext: (&net.Dialer{
					Timeout:   30 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 15 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
			// 长轮询和大文件流式传输统一由请求级 context 控制超时。
			Timeout: 0,
		}
	}

	pollTimeout := cfg.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = DefaultPollTimeout
	}
	logf := cfg.Logger
	if logf == nil {
		logf = func(string, ...any) {}
	}

	ch := &Channel{
		id:          id,
		botToken:    token,
		baseURL:     baseURL,
		httpClient:  httpClient,
		pollTimeout: pollTimeout,
		logf:        logf,
		onReady:     cfg.OnReady,
	}

	// go-telegram/bot 发送给 Telegram 的 timeout 为 int((pollTimeout - time.Second).Seconds())，故此处 +1s 保持精确语义。
	b, err := tgbot.New(
		token,
		tgbot.WithSkipGetMe(),
		tgbot.WithServerURL(baseURL),
		tgbot.WithHTTPClient(
			time.Duration(pollTimeout+1)*time.Second,
			&defaultDeadlineHTTPClient{
				client:         httpClient,
				defaultTimeout: time.Duration(pollTimeout+15) * time.Second,
			},
		),
		tgbot.WithAllowedUpdates(tgbot.AllowedUpdates{"message"}),
		tgbot.WithInitialOffset(-1),
		tgbot.WithDefaultHandler(ch.handleUpdate),
		tgbot.WithErrorsHandler(ch.handleBotError),
	)
	if err != nil {
		return nil, fmt.Errorf("telegram[%s]: init bot client: %w", id, ch.redactErr(err))
	}
	ch.bot = b
	return ch, nil
}

func (c *Channel) ID() string       { return c.id }
func (c *Channel) Platform() string { return PlatformName }

// SetOnReady 注册渠道建连就绪回调（线程安全，供 im.Manager 触发上线通知）。
func (c *Channel) SetOnReady(fn func()) {
	c.mu.Lock()
	c.readyHook = fn
	c.mu.Unlock()
}

func (c *Channel) notifyReady() {
	c.mu.RLock()
	fn := c.readyHook
	c.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (c *Channel) redactToken(s string) string {
	if c.botToken == "" || s == "" {
		return s
	}
	s = strings.ReplaceAll(s, "bot"+c.botToken, "bot<redacted>")
	s = strings.ReplaceAll(s, c.botToken, "<redacted>")
	return s
}

func (c *Channel) redactErr(err error) error {
	if err == nil {
		return nil
	}
	redacted := c.redactToken(err.Error())
	if redacted == err.Error() {
		return err
	}
	return errors.New(redacted)
}

func (c *Channel) setBotUsername(name string) {
	c.mu.Lock()
	c.botUsername = strings.TrimPrefix(strings.TrimSpace(name), "@")
	c.mu.Unlock()
}

func (c *Channel) getBotUsername() string {
	c.mu.RLock()
	name := c.botUsername
	c.mu.RUnlock()
	return name
}

func (c *Channel) handleUpdate(ctx context.Context, _ *tgbot.Bot, update *tgmodels.Update) {
	if update == nil || update.Message == nil {
		return
	}
	msg, ok := c.convertPrivateMessage(update.Message)
	if !ok {
		return
	}
	c.mu.RLock()
	handler := c.onMessage
	c.mu.RUnlock()
	if handler != nil {
		handler(ctx, msg)
	}
}

func (c *Channel) handleBotError(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, tgbot.ErrorUnauthorized) {
		var cancel context.CancelFunc
		c.mu.Lock()
		if c.fatalErr == nil {
			c.fatalErr = err
		}
		cancel = c.pollCancel
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	redacted := c.redactErr(err)
	if errors.Is(err, tgbot.ErrorConflict) {
		c.logf("telegram[%s]: polling conflict (HTTP 409 — another poller or webhook active): %v", c.id, redacted)
		return
	}
	c.logf("telegram[%s]: getUpdates error: %v", c.id, redacted)
}

// Start 执行 GetMe、DeleteWebhook 并委托 go-telegram/bot 进入长轮询主循环，直至 ctx 取消或遇到致命认证错误。
func (c *Channel) Start(ctx context.Context, onMessage func(context.Context, im.InboundMessage)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if onMessage == nil {
		onMessage = func(context.Context, im.InboundMessage) {}
	}

	setupCtx, setupCancel := context.WithTimeout(ctx, defaultSetupTimeout)
	me, err := c.bot.GetMe(setupCtx)
	setupCancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		redacted := c.redactErr(err)
		if errors.Is(err, tgbot.ErrorUnauthorized) {
			return fmt.Errorf("telegram[%s]: authentication failed (HTTP 401): %w", c.id, redacted)
		}
		if errors.Is(err, tgbot.ErrorNotFound) {
			return fmt.Errorf("telegram[%s]: authentication failed (HTTP 404): %w", c.id, redacted)
		}
		return fmt.Errorf("telegram[%s]: getMe failed: %w", c.id, redacted)
	}
	c.setBotUsername(me.Username)
	c.logf("telegram[%s]: connected as @%s (id=%d)", c.id, me.Username, me.ID)
	if c.onReady != nil {
		c.onReady(strconv.FormatInt(me.ID, 10), me.Username)
	}

	whCtx, whCancel := context.WithTimeout(ctx, defaultSetupTimeout)
	if _, err := c.bot.DeleteWebhook(whCtx, &tgbot.DeleteWebhookParams{DropPendingUpdates: false}); err != nil && ctx.Err() == nil {
		c.logf("telegram[%s]: deleteWebhook warning: %v", c.id, c.redactErr(err))
	}
	whCancel()
	if ctx.Err() != nil {
		return nil
	}

	pollCtx, pollCancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.onMessage = onMessage
	c.pollCancel = pollCancel
	c.fatalErr = nil
	c.mu.Unlock()
	defer func() {
		pollCancel()
		c.mu.Lock()
		c.onMessage = nil
		c.pollCancel = nil
		c.mu.Unlock()
	}()

	c.notifyReady()
	c.bot.Start(pollCtx)

	c.mu.RLock()
	fatalErr := c.fatalErr
	c.mu.RUnlock()
	if ctx.Err() == nil && fatalErr != nil {
		return fmt.Errorf("telegram[%s]: unauthorized during polling (HTTP 401): %w", c.id, c.redactErr(fatalErr))
	}
	return nil
}

func (c *Channel) convertPrivateMessage(m *tgmodels.Message) (im.InboundMessage, bool) {
	if m == nil || m.Chat.Type != tgmodels.ChatTypePrivate {
		return im.InboundMessage{}, false
	}
	if m.From != nil && m.From.IsBot {
		return im.InboundMessage{}, false
	}
	peerID := strconv.FormatInt(m.Chat.ID, 10)
	senderID := peerID
	if m.From != nil && m.From.ID != 0 {
		senderID = strconv.FormatInt(m.From.ID, 10)
	}
	msgID := strconv.Itoa(m.ID)

	rawText := strings.TrimSpace(m.Text)
	if rawText == "" {
		rawText = strings.TrimSpace(m.Caption)
	}
	text := stripBotCommandMention(rawText, c.getBotUsername())

	atts := extractTelegramAttachments(m)

	var quote *im.InboundQuote
	var qRefID string
	var qTexts []string
	var qAtts []im.InboundAttachment
	if m.ReplyToMessage != nil {
		qRefID = strconv.Itoa(m.ReplyToMessage.ID)
		if m.Quote != nil && strings.TrimSpace(m.Quote.Text) != "" {
			qTexts = append(qTexts, strings.TrimSpace(m.Quote.Text))
		} else {
			rt := strings.TrimSpace(m.ReplyToMessage.Text)
			if rt == "" {
				rt = strings.TrimSpace(m.ReplyToMessage.Caption)
			}
			if rt != "" {
				qTexts = append(qTexts, rt)
			}
		}
		qAtts = extractTelegramAttachments(m.ReplyToMessage)
	} else if m.Quote != nil && strings.TrimSpace(m.Quote.Text) != "" {
		qTexts = append(qTexts, strings.TrimSpace(m.Quote.Text))
	}
	if qRefID != "" || len(qTexts) > 0 || len(qAtts) > 0 {
		quote = &im.InboundQuote{
			RefID:       qRefID,
			Text:        strings.Join(qTexts, "\n"),
			Attachments: qAtts,
		}
	}

	ts := time.Now()
	if m.Date > 0 {
		ts = time.Unix(int64(m.Date), 0)
	}

	return im.InboundMessage{
		ChannelID:   c.id,
		Platform:    PlatformName,
		ChatType:    im.ChatTypeC2C,
		PeerID:      peerID,
		SenderID:    senderID,
		MessageID:   msgID,
		RefID:       msgID,
		Text:        text,
		Quote:       quote,
		Attachments: atts,
		Timestamp:   ts,
	}, true
}

func stripBotCommandMention(text, botUsername string) string {
	botUsername = strings.TrimPrefix(strings.TrimSpace(botUsername), "@")
	if !strings.HasPrefix(text, "/") || botUsername == "" {
		return text
	}
	cmdEnd := strings.IndexAny(text, " \t\r\n")
	head := text
	rest := ""
	if cmdEnd >= 0 {
		head = text[:cmdEnd]
		rest = text[cmdEnd:]
	}
	cmd, mention, hasMention := strings.Cut(head, "@")
	if !hasMention || !strings.EqualFold(mention, botUsername) {
		return text
	}
	return cmd + rest
}

func extractTelegramAttachments(m *tgmodels.Message) []im.InboundAttachment {
	if m == nil {
		return nil
	}
	var out []im.InboundAttachment
	if len(m.Photo) > 0 {
		best := m.Photo[0]
		for _, p := range m.Photo[1:] {
			if p.FileSize > best.FileSize || (p.FileSize == best.FileSize && p.Width*p.Height > best.Width*best.Height) {
				best = p
			}
		}
		if best.FileID != "" {
			out = append(out, im.InboundAttachment{
				FileID:      best.FileID,
				Filename:    "photo.jpg",
				ContentType: "image/jpeg",
				Size:        int64(best.FileSize),
			})
		}
	}
	if m.Document != nil && m.Document.FileID != "" {
		name := strings.TrimSpace(m.Document.FileName)
		if name == "" {
			name = "document"
		}
		out = append(out, im.InboundAttachment{
			FileID:      m.Document.FileID,
			Filename:    name,
			ContentType: m.Document.MimeType,
			Size:        m.Document.FileSize,
		})
	}
	if m.Voice != nil && m.Voice.FileID != "" {
		out = append(out, im.InboundAttachment{
			FileID:      m.Voice.FileID,
			Filename:    "voice.ogg",
			ContentType: firstNonEmpty(m.Voice.MimeType, "audio/ogg"),
			Size:        m.Voice.FileSize,
		})
	}
	if m.Audio != nil && m.Audio.FileID != "" {
		out = append(out, im.InboundAttachment{
			FileID:      m.Audio.FileID,
			Filename:    firstNonEmpty(m.Audio.FileName, "audio.mp3"),
			ContentType: firstNonEmpty(m.Audio.MimeType, "audio/mpeg"),
			Size:        m.Audio.FileSize,
		})
	}
	if m.Video != nil && m.Video.FileID != "" {
		out = append(out, im.InboundAttachment{
			FileID:      m.Video.FileID,
			Filename:    firstNonEmpty(m.Video.FileName, "video.mp4"),
			ContentType: firstNonEmpty(m.Video.MimeType, "video/mp4"),
			Size:        m.Video.FileSize,
		})
	}
	if m.Animation != nil && m.Animation.FileID != "" {
		out = append(out, im.InboundAttachment{
			FileID:      m.Animation.FileID,
			Filename:    firstNonEmpty(m.Animation.FileName, "animation.mp4"),
			ContentType: firstNonEmpty(m.Animation.MimeType, "video/mp4"),
			Size:        m.Animation.FileSize,
		})
	}
	if m.VideoNote != nil && m.VideoNote.FileID != "" {
		out = append(out, im.InboundAttachment{
			FileID:      m.VideoNote.FileID,
			Filename:    "video_note.mp4",
			ContentType: "video/mp4",
			Size:        int64(m.VideoNote.FileSize),
		})
	}
	if m.Sticker != nil && m.Sticker.FileID != "" {
		ext := ".webp"
		ct := "image/webp"
		if m.Sticker.IsVideo {
			ext = ".webm"
			ct = "video/webm"
		} else if m.Sticker.IsAnimated {
			ext = ".tgs"
			ct = "application/x-tgsticker"
		}
		out = append(out, im.InboundAttachment{
			FileID:      m.Sticker.FileID,
			Filename:    "sticker" + ext,
			ContentType: ct,
			Size:        int64(m.Sticker.FileSize),
		})
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}
