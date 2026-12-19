package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"HyperBot/service/api"
	"HyperBot/service/engine"

	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	ChatTypeC2C   = "c2c"
	ChatTypeGroup = "group"

	DefaultIMInboxFolder      = "im_inbox"
	maxIMMessageDedupeEntries = 2048
	imSendTimeout             = 30 * time.Second
	imMediaSendTimeout        = 10 * time.Minute
	imTypingTimeout           = 5 * time.Second
	imTypingDuration          = 60 * time.Second
	imPromptTimeLayout        = "2006-01-02 15:04:05"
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
	ReplyToRefID string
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
	{Command: "/goal", Description: "启动目标任务（/goal <目标>）"},
	{Command: "/stop", Description: "中断当前运行并清空排队"},
	{Command: "/reload", Description: "重载当前 Agent 配置"},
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
	ReplyToRefID string
	UpdatedAt    time.Time
}

type imTurnTracker struct {
	Key             api.SessionKey
	ReplyToRefID    string
	LastFinalText   string
	LastErrorText   string
	SentByTool      bool
	QuotedReplySent bool
}

// imManager 管理监听模式下挂载的 IM 渠道、会话路由、入站去重、回邮表与兜底回复状态。
// 锁序约束：allowRefreshMu -> mu；mu 为叶锁，绝不在持有 mu 时调用 Gateway、渠道网络发送、HTTP 下载或触盘 I/O。
type imManager struct {
	g           *Gateway
	channels    map[string]*boundChannel
	boundAgents map[string][]string
	configPath  string
	inboxDir    string
	httpClient  *http.Client
	retryBase   time.Duration
	now         func() time.Time

	allowRefreshMu sync.Mutex
	hasConfigStat  bool
	lastConfigMod  time.Time
	lastConfigSize int64

	mu            sync.Mutex
	replyBindings map[api.SessionKey]imReplyBinding
	queuedRefIDs  map[api.SessionKey]string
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
		if _, dup := agentSet[agentID]; dup {
			return nil, fmt.Errorf("IM channel %q: agent %q is already bound to another IM channel", chID, agentID)
		}
		agentSet[agentID] = map[string]struct{}{chID: {}}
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
		httpClient:     newIMDownloadHTTPClient(),
		retryBase:      imAttachmentRetryBase,
		now:            time.Now,
		hasConfigStat:  hasConfigStat,
		lastConfigMod:  lastConfigMod,
		lastConfigSize: lastConfigSize,
		replyBindings:  make(map[api.SessionKey]imReplyBinding),
		queuedRefIDs:   make(map[api.SessionKey]string),
		turns:          make(map[string]*imTurnTracker),
		dedupeSet:      make(map[string]struct{}),
	}, nil
}

func (m *imManager) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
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

func (g *Gateway) notifyIMTurnStart(key api.SessionKey, reqID string) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.onTurnStart(key, reqID, "")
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
		Channels map[string]IMChannelConfig `json:"channels"`
	}
	if err := json.Unmarshal(data, &partial); err != nil {
		log.Default.Warnf("im allow_users hot-reload skipped (invalid %s): %v", DefaultConfigFile, err)
		return
	}

	type allowEntry struct {
		allow    map[string]struct{}
		allowAll bool
	}
	updates := make(map[string]allowEntry, len(partial.Channels))
	for _, ch := range partial.Channels {
		if strings.ToLower(strings.TrimSpace(ch.Type)) != api.IMPlatformQQ {
			continue
		}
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
	msg.RefID = strings.TrimSpace(msg.RefID)
	if msg.Quote != nil {
		q := *msg.Quote
		q.RefID = strings.TrimSpace(q.RefID)
		msg.Quote = &q
	}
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
		ReplyToRefID: msg.RefID,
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

	log.Default.Infof("im inbound: channel=%s peer=%s msg_id=%s ref_id=%s has_quote=%t text_runes=%d attachments=%d",
		msg.ChannelID, msg.PeerID, msg.MessageID, msg.RefID, msg.Quote != nil, len([]rune(msg.Text)), len(msg.Attachments))

	key := (api.SessionKey{
		AgentID:   bc.agentID,
		UserID:    msg.ChannelID + ":" + msg.SenderID,
		SessionID: msg.ChannelID + ":" + msg.PeerID,
	}).Normalize()

	m.mu.Lock()
	m.replyBindings[key] = binding
	m.mu.Unlock()

	trimmedText := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(trimmedText, "/") {
		handled, rewritten := m.handleSlashCommand(ctx, bc, key, binding, trimmedText, len(msg.Attachments) > 0)
		if handled {
			return
		}
		if rewritten != "" {
			msg.Text = rewritten
		}
	}

	prompt := m.buildPrompt(ctx, msg)
	if prompt == "" {
		return
	}

	_, queued, ok := m.g.submitWithLaunchHook(key, prompt, func(reqID string) {
		m.onTurnStart(key, reqID, msg.RefID)
	})
	if !ok {
		m.sendText(ctx, bc.ch, binding, "当前会话忙碌或排队已满，请稍后再试或发送 /stop 中断。")
		return
	}
	if queued {
		m.setQueuedRefID(key, msg.RefID)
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

func parseGoalCommand(trimmed string) (isGoal bool, objective string) {
	if len(trimmed) < 5 || !strings.EqualFold(trimmed[:5], "/goal") {
		return false, ""
	}
	if len(trimmed) == 5 {
		return true, ""
	}
	r, _ := utf8.DecodeRuneInString(trimmed[5:])
	if !unicode.IsSpace(r) {
		return false, ""
	}
	return true, strings.TrimSpace(trimmed[5:])
}

func (m *imManager) handleSlashCommand(
	ctx context.Context,
	bc *boundChannel,
	key api.SessionKey,
	binding imReplyBinding,
	trimmed string,
	hasAttachments bool,
) (handled bool, rewrittenText string) {
	if isGoal, objective := parseGoalCommand(trimmed); isGoal {
		if objective == "" {
			m.sendText(ctx, bc.ch, binding, "用法: /goal <目标>")
			return true, ""
		}
		if err := m.g.StartGoal(key, objective); err != nil {
			if err.Error() == "agent is running" {
				m.sendText(ctx, bc.ch, binding, "当前有任务正在运行，请等待完成或先发送 /stop 中断后再启动 /goal。")
			} else {
				m.sendText(ctx, bc.ch, binding, "启动目标失败: "+err.Error())
			}
			return true, ""
		}
		return false, objective
	}
	if hasAttachments {
		return false, ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false, ""
	}
	switch strings.ToLower(fields[0]) {
	case "/help", "/", "/?":
		if len(fields) != 1 {
			return false, ""
		}
		m.sendText(ctx, bc.ch, binding, formatIMHelpText())
		return true, ""

	case "/stop":
		if len(fields) != 1 {
			return false, ""
		}
		recalled, interrupted := m.g.InterruptAndDrainQueued(key)
		m.clearQueuedRefID(key)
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
		return true, ""

	case "/reload":
		if len(fields) != 1 {
			m.sendText(ctx, bc.ch, binding, "用法: /reload（IM 端仅支持重载当前 Agent 配置）")
			return true, ""
		}
		if err := m.g.Reload(key.AgentID); err != nil {
			m.sendText(ctx, bc.ch, binding, "重载失败: "+err.Error())
			return true, ""
		}
		m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已重载 Agent %s 配置。", key.AgentID))
		return true, ""
	}
	return false, ""
}

func (m *imManager) buildPrompt(ctx context.Context, msg InboundMessage) string {
	var parts []string
	if msg.Quote != nil {
		if qText := strings.TrimSpace(msg.Quote.Text); qText != "" {
			parts = append(parts, "[Quoted: "+qText+"]")
		}
		localFiles := lookupLocalRefFiles(m.inboxDir, msg.ChannelID, msg.Quote.RefID)
		if len(localFiles) > 0 && (len(msg.Quote.Attachments) == 0 || len(localFiles) >= len(msg.Quote.Attachments)) {
			for i, lf := range localFiles {
				ct := ""
				if i < len(msg.Quote.Attachments) {
					ct = strings.TrimSpace(msg.Quote.Attachments[i].ContentType)
				}
				if ct == "" {
					ct = mime.TypeByExtension(filepath.Ext(lf.Path))
				}
				if ct == "" {
					ct = "application/octet-stream"
				}
				parts = append(parts, fmt.Sprintf("[Quoted attachment (local): %s (%s, %d bytes) — use view_image (for images) or read_file to inspect]", lf.Path, ct, lf.Size))
			}
			for _, qatt := range msg.Quote.Attachments {
				if asr := strings.TrimSpace(qatt.ASRReferText); asr != "" {
					parts = append(parts, fmt.Sprintf("[Quoted voice transcript: %s]", asr))
				}
			}
		} else {
			qDir := refDirPath(m.inboxDir, msg.ChannelID, msg.Quote.RefID)
			useFixed := qDir != ""
			if !useFixed {
				qDir = m.inboxDir
			}
			for i, qatt := range msg.Quote.Attachments {
				if strings.TrimSpace(qatt.URL) != "" {
					fixedName := ""
					if useFixed {
						fixedName = fmt.Sprintf("%02d-%s", i+1, sanitizeAttachmentName(qatt.Filename, i))
					}
					savedPath, size, err := downloadAttachmentStreaming(ctx, m.httpClient, qatt, i, qDir, fixedName, m.retryBase)
					if err != nil {
						log.Default.Warnf("im quoted attachment download failed: channel=%s idx=%d err=%v", msg.ChannelID, i, err)
						parts = append(parts, fmt.Sprintf("[Quoted attachment download failed (%s): %v]", sanitizeAttachmentName(qatt.Filename, i), err))
					} else {
						ct := strings.TrimSpace(qatt.ContentType)
						if ct == "" {
							ct = "application/octet-stream"
						}
						parts = append(parts, fmt.Sprintf("[Quoted attachment saved locally: %s (%s, %d bytes) — use view_image (for images) or read_file to inspect]", savedPath, ct, size))
					}
				}
				if asr := strings.TrimSpace(qatt.ASRReferText); asr != "" {
					parts = append(parts, fmt.Sprintf("[Quoted voice transcript: %s]", asr))
				}
			}
		}
	}
	if text := strings.TrimSpace(msg.Text); text != "" {
		parts = append(parts, text)
	}
	directDir := refDirPath(m.inboxDir, msg.ChannelID, msg.RefID)
	useDirectFixed := directDir != ""
	if !useDirectFixed {
		directDir = m.inboxDir
	}
	for i, att := range msg.Attachments {
		if strings.TrimSpace(att.URL) != "" {
			fixedName := ""
			if useDirectFixed {
				fixedName = fmt.Sprintf("%02d-%s", i+1, sanitizeAttachmentName(att.Filename, i))
			}
			savedPath, size, err := downloadAttachmentStreaming(ctx, m.httpClient, att, i, directDir, fixedName, m.retryBase)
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
	body := strings.TrimSpace(strings.Join(parts, "\n"))
	if body == "" {
		return ""
	}
	return fmt.Sprintf("[IM %s] %s", m.nowTime().Format(imPromptTimeLayout), body)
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
		ReplyToRefID: binding.ReplyToRefID,
		Text:         text,
	}); err != nil {
		log.Default.Warnf("im send failed: channel=%s peer=%s err=%v", binding.ChannelID, binding.PeerID, err)
	}
}

func (m *imManager) setQueuedRefID(key api.SessionKey, refID string) {
	m.mu.Lock()
	refID = strings.TrimSpace(refID)
	if refID == "" {
		delete(m.queuedRefIDs, key)
	} else {
		m.queuedRefIDs[key] = refID
	}
	m.mu.Unlock()
}

func (m *imManager) clearQueuedRefID(key api.SessionKey) {
	m.mu.Lock()
	delete(m.queuedRefIDs, key)
	m.mu.Unlock()
}

func (m *imManager) onTurnStart(key api.SessionKey, reqID, explicitRefID string) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, bound := m.replyBindings[key]; !bound {
		return
	}
	refID := strings.TrimSpace(explicitRefID)
	if refID == "" {
		if qRef, ok := m.queuedRefIDs[key]; ok {
			refID = strings.TrimSpace(qRef)
			delete(m.queuedRefIDs, key)
		} else {
			refID = strings.TrimSpace(m.replyBindings[key].ReplyToRefID)
		}
	}
	tracker := m.turns[reqID]
	if tracker == nil {
		tracker = &imTurnTracker{Key: key}
		m.turns[reqID] = tracker
	}
	if tracker.ReplyToRefID == "" {
		tracker.ReplyToRefID = refID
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
		tracker.QuotedReplySent = false
		if qRef, ok := m.queuedRefIDs[key]; ok {
			tracker.ReplyToRefID = strings.TrimSpace(qRef)
			delete(m.queuedRefIDs, key)
		} else {
			tracker.ReplyToRefID = strings.TrimSpace(m.replyBindings[key].ReplyToRefID)
		}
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
	var replyRefID string
	if tracker != nil {
		if !tracker.QuotedReplySent {
			replyRefID = tracker.ReplyToRefID
		}
	} else if hasBinding {
		replyRefID = binding.ReplyToRefID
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
		ReplyToRefID: replyRefID,
		Text:         fallback,
	}); err != nil {
		log.Default.Warnf("im fallback send failed: channel=%s peer=%s req=%s err=%v",
			binding.ChannelID, binding.PeerID, reqID, err)
	}
}
