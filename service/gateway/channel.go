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

	DefaultIMSessionsFile     = "im_sessions.json"
	DefaultIMInboxFolder      = "im_inbox"
	maxIMMessageDedupeEntries = 2048
	maxInboundAttachmentBytes = 20 * 1024 * 1024
	imSendTimeout             = 30 * time.Second
	imTypingTimeout           = 5 * time.Second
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
}

type imReplyBinding struct {
	ChannelID    string
	ChatType     string
	PeerID       string
	ReplyToMsgID string
	UpdatedAt    time.Time
}

type imTurnTracker struct {
	Key           api.SessionKey
	LastFinalText string
	LastErrorText string
	SentByTool    bool
}

// imManager 管理监听模式下挂载的 IM 渠道、会话路由、入站去重、回邮表与兜底回复状态。
// 锁序约束：persistMu -> mu；mu 为叶锁，绝不在持有 mu 时调用 Gateway、渠道网络发送、HTTP 下载或触盘 I/O。
type imManager struct {
	g            *Gateway
	channels     map[string]*boundChannel
	boundAgents  map[string][]string
	sessionsPath string
	inboxDir     string
	httpClient   *http.Client

	persistMu sync.Mutex

	mu            sync.Mutex
	sessions      map[string]string
	replyBindings map[api.SessionKey]imReplyBinding
	turns         map[string]*imTurnTracker
	dedupeOrder   []string
	dedupeSet     map[string]struct{}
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
		allow := make(map[string]struct{}, len(b.AllowUsers))
		for _, u := range b.AllowUsers {
			if u = strings.TrimSpace(u); u != "" {
				allow[u] = struct{}{}
			}
		}
		channels[chID] = &boundChannel{
			ch:         b.Channel,
			agentID:    agentID,
			allowUsers: allow,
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

	var sessionsPath string
	inboxDir := filepath.Join(os.TempDir(), "hyperbot-im-inbox")
	if g.store != nil {
		opts := g.store.Options()
		configDir := strings.TrimSpace(opts.ConfigDir)
		if configDir == "" && strings.TrimSpace(opts.ConfigPath) != "" {
			configDir = filepath.Dir(opts.ConfigPath)
		}
		if configDir != "" {
			sessionsPath = filepath.Join(configDir, DefaultIMSessionsFile)
		}
		if outDir := strings.TrimSpace(opts.OutputDir); outDir != "" {
			inboxDir = filepath.Join(outDir, DefaultIMInboxFolder)
		}
	}

	sessions, err := loadIMSessions(sessionsPath)
	if err != nil {
		return nil, err
	}

	return &imManager{
		g:             g,
		channels:      channels,
		boundAgents:   boundAgents,
		sessionsPath:  sessionsPath,
		inboxDir:      inboxDir,
		httpClient:    &http.Client{Timeout: imSendTimeout},
		sessions:      sessions,
		replyBindings: make(map[api.SessionKey]imReplyBinding),
		turns:         make(map[string]*imTurnTracker),
		dedupeSet:     make(map[string]struct{}),
	}, nil
}

func loadIMSessions(path string) (map[string]string, error) {
	sessions := make(map[string]string)
	if strings.TrimSpace(path) == "" {
		return sessions, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return sessions, nil
		}
		return nil, fmt.Errorf("read %s: %w", DefaultIMSessionsFile, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return sessions, nil
	}
	if err := json.Unmarshal(data, &sessions); err != nil {
		return nil, fmt.Errorf("parse %s: %w", DefaultIMSessionsFile, err)
	}
	if sessions == nil {
		sessions = make(map[string]string)
	}
	return sessions, nil
}

func (m *imManager) persistSessions() error {
	if strings.TrimSpace(m.sessionsPath) == "" {
		return nil
	}
	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	m.mu.Lock()
	snap := maps.Clone(m.sessions)
	m.mu.Unlock()

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", DefaultIMSessionsFile, err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(m.sessionsPath), 0o755); err != nil {
		return fmt.Errorf("create dir for %s: %w", DefaultIMSessionsFile, err)
	}
	return writeFileAtomic(m.sessionsPath, data, 0o600)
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

func (m *imManager) channelsForAgent(agentID string) []string {
	return slices.Clone(m.boundAgents[strings.TrimSpace(agentID)])
}

func (m *imManager) run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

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
	}

	var firstErr error
	select {
	case err := <-errCh:
		firstErr = err
	case <-ctx.Done():
	}
	cancel()
	wg.Wait()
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

func (m *imManager) sessionMapKey(channelID, peerID string) string {
	return channelID + ":" + peerID
}

func (m *imManager) getOrCreateSessionID(channelID, peerID string) (string, bool) {
	mapKey := m.sessionMapKey(channelID, peerID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if sid := strings.TrimSpace(m.sessions[mapKey]); sid != "" {
		return sid, false
	}
	sid := uuid.NewString()
	m.sessions[mapKey] = sid
	return sid, true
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

	if len(bc.allowUsers) > 0 {
		if _, allowed := bc.allowUsers[msg.SenderID]; !allowed {
			log.Default.Warnf("im inbound dropped: channel=%s sender=%s not in allow_users", msg.ChannelID, msg.SenderID)
			return
		}
	}

	log.Default.Infof("im inbound: channel=%s peer=%s msg_id=%s text_runes=%d attachments=%d",
		msg.ChannelID, msg.PeerID, msg.MessageID, len([]rune(msg.Text)), len(msg.Attachments))

	sessionID, created := m.getOrCreateSessionID(msg.ChannelID, msg.PeerID)
	if created {
		if err := m.persistSessions(); err != nil {
			log.Default.Warnf("im persist sessions failed: %v", err)
		}
	}

	key := (api.SessionKey{
		AgentID:   bc.agentID,
		UserID:    msg.ChannelID + ":" + msg.SenderID,
		SessionID: sessionID,
	}).Normalize()

	binding := imReplyBinding{
		ChannelID:    msg.ChannelID,
		ChatType:     msg.ChatType,
		PeerID:       msg.PeerID,
		ReplyToMsgID: msg.MessageID,
		UpdatedAt:    time.Now(),
	}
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

	if tc, ok := bc.ch.(IMTypingChannel); ok {
		peerID := msg.PeerID
		replyMsgID := msg.MessageID
		go func() {
			typingCtx, cancel := context.WithTimeout(context.Background(), imTypingTimeout)
			defer cancel()
			if err := tc.NotifyTyping(typingCtx, peerID, replyMsgID, 60); err != nil {
				log.Default.Debugf("im typing notify failed: channel=%s err=%v", msg.ChannelID, err)
			}
		}()
	}

	reqID, ok := m.g.Submit(key, prompt)
	if !ok {
		m.sendText(ctx, bc.ch, binding, "当前会话忙碌或排队已满，请稍后再试或发送 /stop 中断。")
		return
	}

	m.mu.Lock()
	if _, exists := m.turns[reqID]; !exists {
		m.turns[reqID] = &imTurnTracker{Key: key}
	}
	m.mu.Unlock()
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
	case "/help":
		if len(fields) != 1 {
			return false
		}
		m.sendText(ctx, bc.ch, binding, "可用指令:\n/new - 开启新会话\n/stop - 中断当前运行并清空排队\n/reload - 重载当前 Agent 配置\n/reload all - 重载全部 Agent 配置\n/help - 查看帮助")
		return true

	case "/new":
		if len(fields) != 1 {
			return false
		}
		if m.g.RunState(key).Running {
			m.sendText(ctx, bc.ch, binding, "当前会话正在运行，请先发送 /stop 或等待完成后再执行 /new。")
			return true
		}
		newSID := uuid.NewString()
		newKey := (api.SessionKey{
			AgentID:   key.AgentID,
			UserID:    key.UserID,
			SessionID: newSID,
		}).Normalize()
		if !m.g.NewSession(newKey) {
			m.sendText(ctx, bc.ch, binding, "开启新会话失败，请稍后重试。")
			return true
		}
		mapKey := m.sessionMapKey(binding.ChannelID, binding.PeerID)
		m.mu.Lock()
		m.sessions[mapKey] = newSID
		m.replyBindings[newKey] = binding
		m.mu.Unlock()
		if err := m.persistSessions(); err != nil {
			log.Default.Warnf("im persist sessions failed: %v", err)
		}
		m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已开启新会话 (%s)。", shortID(newSID)))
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
	m.mu.Lock()
	if tracker := m.turns[reqID]; tracker != nil && tracker.Key == key {
		tracker.SentByTool = false
		tracker.LastFinalText = ""
	}
	m.mu.Unlock()
}

func (m *imManager) onTurnFinish(key api.SessionKey, reqID string, cancelled bool, errText string) {
	reqID = strings.TrimSpace(reqID)

	m.mu.Lock()
	tracker := m.turns[reqID]
	delete(m.turns, reqID)
	binding, hasBinding := m.replyBindings[key]
	var bc *boundChannel
	if hasBinding {
		bc = m.channels[binding.ChannelID]
	}
	m.mu.Unlock()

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
