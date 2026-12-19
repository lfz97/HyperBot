package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"

	"github.com/google/uuid"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	ChatTypeC2C   = "c2c"
	ChatTypeGroup = "group"

	DefaultIMInboxFolder      = "im_inbox"
	maxIMMessageDedupeEntries = 2048
	maxInboundAttachmentBytes = 20 * 1024 * 1024
	imSendTimeout             = 30 * time.Second
	imTypingTimeout           = 5 * time.Second
	imTypingDuration          = 60 * time.Second
	imProgressNoticeText      = "正在处理中，请稍等…"
	imQueuedNoticeText        = "消息已入队，请稍等。"
)

// InboundAttachment 描述入站 IM 消息携带的单个附件元数据。
type InboundAttachment struct {
	URL          string
	Filename     string
	ContentType  string
	Size         int64
	ASRReferText string
}

// InboundMessage 描述归一化后的跨平台入站 IM 消息。
type InboundMessage struct {
	ChannelID   string
	Platform    string
	ChatType    string
	PeerID      string
	SenderID    string
	MessageID   string
	Text        string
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
	MessageID string
}

// IMChannel 定义网关消费单个 IM 渠道长连接与出站发送的统一契约。
type IMChannel interface {
	ID() string
	Platform() string
	Start(ctx context.Context, onMessage func(context.Context, InboundMessage)) error
	Send(ctx context.Context, msg OutboundMessage) (SendResult, error)
}

// IMTypingChannel 是 IMChannel 的可选扩展接口，用于在处理耗时轮次时发送“正在输入”通知。
type IMTypingChannel interface {
	NotifyTyping(ctx context.Context, peerID, replyToMsgID string, seconds int) error
}

// IMCommand 描述网关内置且可同步到 IM 平台（如指令面板/快捷命令列表）的斜杠指令元数据。
type IMCommand struct {
	Command     string
	Description string
}

// IMCommandRegistrar 是 IMChannel 的可选扩展接口，用于在监听模式启动时将网关斜杠指令同步到平台侧。
type IMCommandRegistrar interface {
	SyncCommands(ctx context.Context, commands []IMCommand) error
}

var builtinIMCommands = []IMCommand{
	{Command: "/stop", Description: "中断当前运行并清空排队"},
	{Command: "/reload", Description: "重载当前 Agent 配置"},
	{Command: "/reload all", Description: "重载全部 Agent 配置"},
	{Command: "/help", Description: "查看可用指令"},
}

func formatIMHelpText() string {
	lines := make([]string, 0, len(builtinIMCommands)+1)
	lines = append(lines, "可用指令:")
	for _, cmd := range builtinIMCommands {
		lines = append(lines, fmt.Sprintf("%s - %s", cmd.Command, cmd.Description))
	}
	return strings.Join(lines, "\n")
}

// ChannelBinding 描述单个 IM 渠道实例到目标 Agent 与白名单用户的绑定关系。
type ChannelBinding struct {
	Channel    IMChannel
	AgentID    string
	AllowUsers []string
}

type boundChannel struct {
	ch         IMChannel
	agentID    string
	allowUsers map[string]struct{}
	allowAll   bool
}

type imReplyBinding struct {
	ChannelID    string
	ChatType     string
	PeerID       string
	ReplyToMsgID string
	UpdatedAt    time.Time
}

type imTurnTracker struct {
	Key            api.SessionKey
	LastFinalText  string
	LastErrorText  string
	SentByTool     bool
	ProgressSent   bool
	progressCancel context.CancelFunc
}

// imManager 管理监听模式下挂载的 IM 渠道、会话路由、入站去重、回邮表与兜底回复状态。
// 锁序约束：allowRefreshMu -> mu；mu 为叶锁，绝不在持有 mu 时调用 Gateway、渠道网络发送、HTTP 下载或触盘 I/O。
type imManager struct {
	g             *Gateway
	channels      map[string]*boundChannel
	boundAgents   map[string][]string
	configPath    string
	inboxDir      string
	httpClient    *http.Client
	progressDelay time.Duration

	allowRefreshMu sync.Mutex
	hasConfigStat  bool
	lastConfigMod  time.Time
	lastConfigSize int64

	bgWG sync.WaitGroup

	mu            sync.Mutex
	running       bool
	runCtx        context.Context
	replyBindings map[api.SessionKey]imReplyBinding
	turns         map[string]*imTurnTracker
	dedupeOrder   []string
	dedupeSet     map[string]struct{}
}

func parseAllowUsers(list []string) (map[string]struct{}, bool) {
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

func newIMManager(g *Gateway, bindings []ChannelBinding, cfg *GatewayConfig) (*imManager, error) {
	if len(bindings) == 0 {
		return nil, fmt.Errorf("at least one IM channel binding is required")
	}

	channels := make(map[string]*boundChannel, len(bindings))
	agentSet := make(map[string]map[string]struct{})
	for _, b := range bindings {
		if b.Channel == nil {
			return nil, fmt.Errorf("IM channel binding has nil channel")
		}
		chID := strings.TrimSpace(b.Channel.ID())
		if chID == "" {
			return nil, fmt.Errorf("IM channel ID is required")
		}
		if _, dup := channels[chID]; dup {
			return nil, fmt.Errorf("duplicate IM channel ID %q", chID)
		}
		agentID := strings.TrimSpace(b.AgentID)
		if agentID == "" {
			return nil, fmt.Errorf("IM channel %q: agent id is required", chID)
		}
		if cfg == nil {
			return nil, fmt.Errorf("IM channel %q: gateway config is not loaded", chID)
		}
		if _, ok := cfg.Agents[agentID]; !ok {
			return nil, fmt.Errorf("IM channel %q: agent %q not found", chID, agentID)
		}
		allow, allowAll := parseAllowUsers(b.AllowUsers)
		channels[chID] = &boundChannel{
			ch:         b.Channel,
			agentID:    agentID,
			allowUsers: allow,
			allowAll:   allowAll,
		}
		if agentSet[agentID] == nil {
			agentSet[agentID] = make(map[string]struct{})
		}
		agentSet[agentID][chID] = struct{}{}
	}

	boundAgents := make(map[string][]string, len(agentSet))
	for agentID, set := range agentSet {
		boundAgents[agentID] = slices.Sorted(maps.Keys(set))
	}

	var configPath string
	var hasConfigStat bool
	var lastConfigMod time.Time
	var lastConfigSize int64
	inboxDir := filepath.Join(os.TempDir(), "hyperbot-im-inbox")
	if g.store != nil {
		opts := g.store.Options()
		configPath = strings.TrimSpace(opts.ConfigPath)
		if configPath == "" && strings.TrimSpace(opts.ConfigDir) != "" {
			configPath = filepath.Join(strings.TrimSpace(opts.ConfigDir), DefaultConfigFile)
		}
		if configPath != "" {
			if info, err := os.Stat(configPath); err == nil {
				hasConfigStat = true
				lastConfigMod = info.ModTime()
				lastConfigSize = info.Size()
			}
		}
		if outDir := strings.TrimSpace(opts.OutputDir); outDir != "" {
			inboxDir = filepath.Join(outDir, DefaultIMInboxFolder)
		}
	}

	return &imManager{
		g:              g,
		channels:       channels,
		boundAgents:    boundAgents,
		configPath:     configPath,
		inboxDir:       inboxDir,
		httpClient:     &http.Client{Timeout: imSendTimeout},
		progressDelay:  imTypingDuration,
		hasConfigStat:  hasConfigStat,
		lastConfigMod:  lastConfigMod,
		lastConfigSize: lastConfigSize,
		replyBindings:  make(map[api.SessionKey]imReplyBinding),
		turns:          make(map[string]*imTurnTracker),
		dedupeSet:      make(map[string]struct{}),
	}, nil
}

// AttachChannels 在监听模式下挂载一个或多个 IM 渠道实例并激活按 Agent 的动态工具/提示词注入。
func (g *Gateway) AttachChannels(bindings []ChannelBinding) error {
	if err := g.requireReady("attach channels", false); err != nil {
		return err
	}
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	cfg := g.catalog
	g.mu.Unlock()

	mgr, err := newIMManager(g, bindings, cfg)
	if err != nil {
		return err
	}

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	g.im = mgr
	g.mu.Unlock()
	return nil
}

// RunChannels 启动全部已挂载的 IM 渠道监听并阻塞至 ctx 取消或任一渠道返回致命错误。
func (g *Gateway) RunChannels(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	g.mu.Lock()
	mgr := g.im
	g.mu.Unlock()
	if mgr == nil || len(mgr.channels) == 0 {
		return fmt.Errorf("no IM channels attached")
	}
	return mgr.run(ctx)
}

func (g *Gateway) imManager() *imManager {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.im
}

func (g *Gateway) imChannelsForAgent(agentID string) []string {
	mgr := g.imManager()
	if mgr == nil {
		return nil
	}
	return mgr.channelsForAgent(agentID)
}

func (g *Gateway) notifyIMRecord(key api.SessionKey, reqID string, rec engine.Record) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.onRecord(key, reqID, rec)
}

func (g *Gateway) notifyIMTurnFinish(key api.SessionKey, reqID string, cancelled bool, errText string) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.onTurnFinish(key, reqID, cancelled, errText)
}

func (g *Gateway) notifyIMSteerConsumed(key api.SessionKey, reqID string) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.onSteerConsumed(key, reqID)
}

func (g *Gateway) notifyIMTurnStart(key api.SessionKey, reqID string) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.onTurnStart(key, reqID)
}

func (m *imManager) channelsForAgent(agentID string) []string {
	return slices.Clone(m.boundAgents[strings.TrimSpace(agentID)])
}

func (m *imManager) run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	m.mu.Lock()
	m.running = true
	m.runCtx = runCtx
	m.mu.Unlock()

	ids := slices.Sorted(maps.Keys(m.channels))
	errCh := make(chan error, len(ids))
	var wg sync.WaitGroup
	for _, id := range ids {
		bc := m.channels[id]
		wg.Add(1)
		go func(channelID string, ch IMChannel) {
			defer wg.Done()
			err := ch.Start(runCtx, func(msgCtx context.Context, msg InboundMessage) {
				if strings.TrimSpace(msg.ChannelID) == "" {
					msg.ChannelID = channelID
				}
				m.handleInbound(msgCtx, msg)
			})
			if err != nil && runCtx.Err() == nil {
				errCh <- fmt.Errorf("channel %q: %w", channelID, err)
				cancel()
			}
		}(id, bc.ch)
		if reg, ok := bc.ch.(IMCommandRegistrar); ok {
			wg.Add(1)
			go func(channelID string, r IMCommandRegistrar) {
				defer wg.Done()
				syncCtx, syncCancel := context.WithTimeout(runCtx, imSendTimeout)
				defer syncCancel()
				if err := r.SyncCommands(syncCtx, slices.Clone(builtinIMCommands)); err != nil && runCtx.Err() == nil {
					log.Default.Warnf("im command sync failed: channel=%s err=%v", channelID, err)
				}
			}(id, reg)
		}
	}

	var firstErr error
	select {
	case err := <-errCh:
		firstErr = err
	case <-ctx.Done():
	}
	cancel()
	wg.Wait()

	m.mu.Lock()
	m.running = false
	m.runCtx = nil
	cancels := make([]context.CancelFunc, 0, len(m.turns))
	for _, tr := range m.turns {
		if tr.progressCancel != nil {
			cancels = append(cancels, tr.progressCancel)
			tr.progressCancel = nil
		}
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	m.bgWG.Wait()
	return firstErr
}

func (m *imManager) markSeenLocked(dedupeKey string) bool {
	if _, exists := m.dedupeSet[dedupeKey]; exists {
		return false
	}
	if len(m.dedupeOrder) >= maxIMMessageDedupeEntries {
		oldest := m.dedupeOrder[0]
		m.dedupeOrder = m.dedupeOrder[1:]
		delete(m.dedupeSet, oldest)
	}
	m.dedupeOrder = append(m.dedupeOrder, dedupeKey)
	m.dedupeSet[dedupeKey] = struct{}{}
	return true
}

func (m *imManager) refreshAllowUsersIfChanged() {
	if m.configPath == "" {
		return
	}
	m.allowRefreshMu.Lock()
	defer m.allowRefreshMu.Unlock()

	info, err := os.Stat(m.configPath)
	if err != nil {
		return
	}
	if m.hasConfigStat && info.ModTime().Equal(m.lastConfigMod) && info.Size() == m.lastConfigSize {
		return
	}

	data, err := os.ReadFile(m.configPath)
	if err != nil {
		log.Default.Warnf("im allow_users hot-reload read failed (%s): %v", DefaultConfigFile, err)
		return
	}
	var partial struct {
		Channels ChannelsConfig `json:"channels"`
	}
	if err := json.Unmarshal(data, &partial); err != nil {
		log.Default.Warnf("im allow_users hot-reload skipped (invalid %s): %v", DefaultConfigFile, err)
		return
	}

	type allowEntry struct {
		allow    map[string]struct{}
		allowAll bool
	}
	updates := make(map[string]allowEntry, len(partial.Channels.QQ))
	for _, ch := range partial.Channels.QQ {
		appID := strings.TrimSpace(ch.AppID)
		if appID == "" {
			continue
		}
		allow, allowAll := parseAllowUsers(ch.AllowUsers)
		updates["qq:"+appID] = allowEntry{allow: allow, allowAll: allowAll}
	}

	m.mu.Lock()
	for chID, entry := range updates {
		if bc := m.channels[chID]; bc != nil {
			bc.allowUsers = entry.allow
			bc.allowAll = entry.allowAll
		}
	}
	m.mu.Unlock()

	m.lastConfigMod = info.ModTime()
	m.lastConfigSize = info.Size()
	m.hasConfigStat = true
	log.Default.Infof("im allow_users hot-reloaded from %s", m.configPath)
}

func (m *imManager) isSenderAllowed(bc *boundChannel, senderID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bc.allowAll {
		return true
	}
	_, allowed := bc.allowUsers[senderID]
	return allowed
}

func (m *imManager) handleInbound(ctx context.Context, msg InboundMessage) {
	msg.ChannelID = strings.TrimSpace(msg.ChannelID)
	msg.ChatType = strings.TrimSpace(msg.ChatType)
	if msg.ChatType == "" {
		msg.ChatType = ChatTypeC2C
	}
	msg.PeerID = strings.TrimSpace(msg.PeerID)
	msg.SenderID = strings.TrimSpace(msg.SenderID)
	if msg.SenderID == "" {
		msg.SenderID = msg.PeerID
	}
	msg.MessageID = strings.TrimSpace(msg.MessageID)
	if msg.PeerID == "" {
		return
	}

	bc := m.channels[msg.ChannelID]
	if bc == nil {
		return
	}

	if msg.MessageID != "" {
		dedupeKey := msg.ChannelID + ":" + msg.MessageID
		m.mu.Lock()
		fresh := m.markSeenLocked(dedupeKey)
		m.mu.Unlock()
		if !fresh {
			return
		}
	}

	binding := imReplyBinding{
		ChannelID:    msg.ChannelID,
		ChatType:     msg.ChatType,
		PeerID:       msg.PeerID,
		ReplyToMsgID: msg.MessageID,
		UpdatedAt:    time.Now(),
	}

	m.refreshAllowUsersIfChanged()
	if !m.isSenderAllowed(bc, msg.SenderID) {
		log.Default.Warnf("im inbound rejected: channel=%s sender=%s not in allow_users", msg.ChannelID, msg.SenderID)
		m.sendText(ctx, bc.ch, binding, fmt.Sprintf(
			"当前用户未在 allow_users 白名单中，你的 user_openid 为：\n%s\n请将其加入 gateway.json 对应渠道的 allow_users（保存后立即生效，无需重启）。",
			msg.SenderID,
		))
		return
	}

	log.Default.Infof("im inbound: channel=%s peer=%s msg_id=%s text_runes=%d attachments=%d",
		msg.ChannelID, msg.PeerID, msg.MessageID, len([]rune(msg.Text)), len(msg.Attachments))

	key := (api.SessionKey{
		AgentID:   bc.agentID,
		UserID:    msg.ChannelID + ":" + msg.SenderID,
		SessionID: msg.ChannelID + ":" + msg.PeerID,
	}).Normalize()

	m.mu.Lock()
	m.replyBindings[key] = binding
	m.mu.Unlock()

	if len(msg.Attachments) == 0 && strings.HasPrefix(strings.TrimSpace(msg.Text), "/") {
		if m.handleSlashCommand(ctx, bc, key, binding, strings.TrimSpace(msg.Text)) {
			return
		}
	}

	prompt := m.buildPrompt(ctx, msg)
	if prompt == "" {
		return
	}

	reqID, queued, ok := m.g.submit(key, prompt)
	if !ok {
		m.sendText(ctx, bc.ch, binding, "当前会话忙碌或排队已满，请稍后再试或发送 /stop 中断。")
		return
	}
	if queued {
		m.resetProgressTimer(reqID)
		m.sendText(ctx, bc.ch, binding, imQueuedNoticeText)
		return
	}

	if tc, ok := bc.ch.(IMTypingChannel); ok {
		peerID := msg.PeerID
		replyMsgID := msg.MessageID
		typingSeconds := int(imTypingDuration / time.Second)
		go func() {
			typingCtx, cancel := context.WithTimeout(ctx, imTypingTimeout)
			defer cancel()
			if err := tc.NotifyTyping(typingCtx, peerID, replyMsgID, typingSeconds); err != nil {
				log.Default.Debugf("im typing notify failed: channel=%s err=%v", msg.ChannelID, err)
			}
		}()
	}
}

func (m *imManager) handleSlashCommand(
	ctx context.Context,
	bc *boundChannel,
	key api.SessionKey,
	binding imReplyBinding,
	trimmed string,
) bool {
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false
	}
	switch strings.ToLower(fields[0]) {
	case "/help", "/", "/?":
		if len(fields) != 1 {
			return false
		}
		m.sendText(ctx, bc.ch, binding, formatIMHelpText())
		return true

	case "/stop":
		if len(fields) != 1 {
			return false
		}
		recalled, interrupted := m.g.InterruptAndDrainQueued(key)
		switch {
		case interrupted && len(recalled) > 0:
			m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已中断当前运行，并清空 %d 条排队消息。", len(recalled)))
		case interrupted:
			m.sendText(ctx, bc.ch, binding, "已发送中断信号。")
		case len(recalled) > 0:
			m.sendText(ctx, bc.ch, binding, fmt.Sprintf("当前无在途运行，已清空 %d 条排队消息。", len(recalled)))
		default:
			m.sendText(ctx, bc.ch, binding, "当前没有正在运行的任务。")
		}
		return true

	case "/reload":
		var target string
		switch {
		case len(fields) == 1:
			target = key.AgentID
		case len(fields) == 2 && strings.EqualFold(fields[1], "all"):
			target = ""
		default:
			m.sendText(ctx, bc.ch, binding, "用法: /reload 或 /reload all")
			return true
		}
		if err := m.g.Reload(target); err != nil {
			m.sendText(ctx, bc.ch, binding, "重载失败: "+err.Error())
			return true
		}
		if target == "" {
			m.sendText(ctx, bc.ch, binding, "已重载全部 Agent 配置。")
		} else {
			m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已重载 Agent %s 配置。", target))
		}
		return true
	}
	return false
}

func (m *imManager) buildPrompt(ctx context.Context, msg InboundMessage) string {
	var parts []string
	if text := strings.TrimSpace(msg.Text); text != "" {
		parts = append(parts, text)
	}
	for i, att := range msg.Attachments {
		if strings.TrimSpace(att.URL) != "" {
			savedPath, size, err := m.downloadAttachment(ctx, att, i)
			if err != nil {
				log.Default.Warnf("im attachment download failed: channel=%s idx=%d err=%v", msg.ChannelID, i, err)
				parts = append(parts, fmt.Sprintf("[Attachment download failed (%s): %v]", sanitizeAttachmentName(att.Filename, i), err))
			} else {
				ct := strings.TrimSpace(att.ContentType)
				if ct == "" {
					ct = "application/octet-stream"
				}
				parts = append(parts, fmt.Sprintf("[Attachment saved locally: %s (%s, %d bytes) — use view_image (for images) or read_file to inspect]", savedPath, ct, size))
			}
		}
		if asr := strings.TrimSpace(att.ASRReferText); asr != "" {
			parts = append(parts, fmt.Sprintf("[Voice transcript: %s]", asr))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func (m *imManager) downloadAttachment(ctx context.Context, att InboundAttachment, idx int) (string, int64, error) {
	rawURL := strings.TrimSpace(att.URL)
	if strings.HasPrefix(rawURL, "//") {
		rawURL = "https:" + rawURL
	}
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return "", 0, fmt.Errorf("unsupported attachment URL scheme")
	}

	reqCtx, cancel := context.WithTimeout(ctx, imSendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxInboundAttachmentBytes+1))
	if err != nil {
		return "", 0, err
	}
	if len(data) > maxInboundAttachmentBytes {
		return "", 0, fmt.Errorf("exceeds %d MB limit", maxInboundAttachmentBytes/(1024*1024))
	}

	if err := os.MkdirAll(m.inboxDir, 0o755); err != nil {
		return "", 0, err
	}
	fileName := fmt.Sprintf("%s-%s-%s",
		time.Now().Format("20060102-150405"),
		shortID(uuid.NewString()),
		sanitizeAttachmentName(att.Filename, idx),
	)
	target := filepath.Join(m.inboxDir, fileName)
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return "", 0, err
	}
	if abs, err := filepath.Abs(target); err == nil {
		target = abs
	}
	return target, int64(len(data)), nil
}

func sanitizeAttachmentName(raw string, idx int) string {
	name := filepath.Base(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	if name == "" || name == "." || name == "/" || name == ".." {
		return fmt.Sprintf("attachment_%d", idx+1)
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	cleaned := strings.Trim(b.String(), "._")
	if cleaned == "" {
		return fmt.Sprintf("attachment_%d", idx+1)
	}
	return cleaned
}

func (m *imManager) sendText(ctx context.Context, ch IMChannel, binding imReplyBinding, text string) {
	if ch == nil || strings.TrimSpace(text) == "" {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, imSendTimeout)
	defer cancel()
	if _, err := ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         text,
	}); err != nil {
		log.Default.Warnf("im send failed: channel=%s peer=%s err=%v", binding.ChannelID, binding.PeerID, err)
	}
}

func (m *imManager) startProgressTimerLocked(reqID string, tracker *imTurnTracker) context.CancelFunc {
	prevCancel := tracker.progressCancel
	tracker.progressCancel = nil
	if !m.running || m.runCtx == nil || m.runCtx.Err() != nil || m.progressDelay <= 0 {
		return prevCancel
	}
	timerCtx, timerCancel := context.WithCancel(m.runCtx)
	tracker.progressCancel = timerCancel
	delay := m.progressDelay
	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		defer timerCancel()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timerCtx.Done():
			return
		case <-timer.C:
		}
		m.sendProgressNotice(timerCtx, reqID, tracker)
	}()
	return prevCancel
}

func (m *imManager) sendProgressNotice(ctx context.Context, reqID string, tracker *imTurnTracker) {
	m.mu.Lock()
	cur := m.turns[reqID]
	if cur != tracker || cur.SentByTool || cur.ProgressSent || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	binding, hasBinding := m.replyBindings[cur.Key]
	var bc *boundChannel
	if hasBinding {
		bc = m.channels[binding.ChannelID]
	}
	if !hasBinding || bc == nil {
		m.mu.Unlock()
		return
	}
	cur.ProgressSent = true
	cur.progressCancel = nil
	m.mu.Unlock()

	m.sendText(ctx, bc.ch, binding, imProgressNoticeText)
}

func (m *imManager) onTurnStart(key api.SessionKey, reqID string) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	var prevCancel context.CancelFunc
	m.mu.Lock()
	if _, bound := m.replyBindings[key]; !bound {
		m.mu.Unlock()
		return
	}
	tracker := m.turns[reqID]
	if tracker == nil {
		tracker = &imTurnTracker{Key: key}
		m.turns[reqID] = tracker
	}
	if !tracker.SentByTool && !tracker.ProgressSent {
		prevCancel = m.startProgressTimerLocked(reqID, tracker)
	}
	m.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

func (m *imManager) resetProgressTimer(reqID string) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	var prevCancel context.CancelFunc
	m.mu.Lock()
	if tracker := m.turns[reqID]; tracker != nil && !tracker.SentByTool && !tracker.ProgressSent {
		prevCancel = m.startProgressTimerLocked(reqID, tracker)
	}
	m.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

func (m *imManager) onRecord(key api.SessionKey, reqID string, rec engine.Record) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, bound := m.replyBindings[key]; !bound {
		return
	}
	tracker := m.turns[reqID]
	if tracker == nil {
		tracker = &imTurnTracker{Key: key}
		m.turns[reqID] = tracker
	}
	if rec.Type == engine.RecMessage && rec.Msg != nil && rec.Msg.Role == model.RoleAssistant && len(rec.Msg.ToolCalls) == 0 {
		if txt := strings.TrimSpace(rec.Msg.Content); txt != "" {
			tracker.LastFinalText = txt
		}
	}
	if rec.Type == engine.RecError {
		if txt := strings.TrimSpace(rec.Text); txt != "" {
			tracker.LastErrorText = txt
		}
	}
}

func (m *imManager) onSteerConsumed(key api.SessionKey, reqID string) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	var prevCancel context.CancelFunc
	m.mu.Lock()
	if tracker := m.turns[reqID]; tracker != nil && tracker.Key == key {
		tracker.SentByTool = false
		tracker.LastFinalText = ""
		tracker.ProgressSent = false
		prevCancel = m.startProgressTimerLocked(reqID, tracker)
	}
	m.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

func (m *imManager) onTurnFinish(key api.SessionKey, reqID string, cancelled bool, errText string) {
	reqID = strings.TrimSpace(reqID)

	var cancelProgress context.CancelFunc
	m.mu.Lock()
	tracker := m.turns[reqID]
	if tracker != nil {
		cancelProgress = tracker.progressCancel
		tracker.progressCancel = nil
	}
	delete(m.turns, reqID)
	binding, hasBinding := m.replyBindings[key]
	var bc *boundChannel
	if hasBinding {
		bc = m.channels[binding.ChannelID]
	}
	m.mu.Unlock()

	if cancelProgress != nil {
		cancelProgress()
	}

	if !hasBinding || bc == nil || cancelled {
		return
	}

	var fallback string
	switch {
	case strings.TrimSpace(errText) != "":
		fallback = "执行失败: " + strings.TrimSpace(errText)
	case tracker != nil && tracker.LastErrorText != "" && !tracker.SentByTool:
		fallback = "执行失败: " + tracker.LastErrorText
	case tracker != nil && !tracker.SentByTool && tracker.LastFinalText != "":
		fallback = tracker.LastFinalText
	}
	if fallback == "" {
		return
	}

	sendCtx, cancel := context.WithTimeout(context.Background(), imSendTimeout)
	defer cancel()
	if _, err := bc.ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         fallback,
	}); err != nil {
		log.Default.Warnf("im fallback send failed: channel=%s peer=%s req=%s err=%v",
			binding.ChannelID, binding.PeerID, reqID, err)
	}
}
