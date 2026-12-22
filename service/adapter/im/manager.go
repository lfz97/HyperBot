package im

import (
	"context"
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

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/logx"
)

const (
	maxMessageDedupeEntries = 2048
	sendTimeout             = 30 * time.Second
	mediaSendTimeout        = 10 * time.Minute
	typingTimeout           = 5 * time.Second
	typingDuration          = 60 * time.Second
	promptTimeLayout        = "2006-01-02 15:04:05"
)

var builtinCommands = []Command{
	{Command: "/goal", Description: "启动目标任务（/goal <目标>）"},
	{Command: "/stop", Description: "中断当前运行并清空排队"},
	{Command: "/reload", Description: "重载当前 Agent 配置"},
	{Command: "/help", Description: "查看可用指令"},
}

func formatHelpText() string {
	lines := make([]string, 0, len(builtinCommands)+1)
	lines = append(lines, "可用指令:")
	for _, cmd := range builtinCommands {
		lines = append(lines, fmt.Sprintf("%s - %s", cmd.Command, cmd.Description))
	}
	return strings.Join(lines, "\n")
}

func senderIDLabel(platform string) string {
	if strings.EqualFold(strings.TrimSpace(platform), api.IMPlatformQQ) {
		return "user_openid"
	}
	return "user_id"
}

type boundChannel struct {
	ch         Channel
	agentID    string
	allowUsers map[string]struct{}
	allowAll   bool
}

type replyBinding struct {
	ChannelID    string
	ChatType     string
	PeerID       string
	ReplyToMsgID string
	UpdatedAt    time.Time
}

type turnTracker struct {
	Key           api.SessionKey
	LastFinalText string
	LastErrorText string
	SentByTool    bool
}

// Manager 管理监听模式下挂载的 IM 渠道、会话路由、入站去重、持久化回邮表与兜底回复状态。
// 锁序约束：allowRefreshMu / bindingsMu -> mu；mu 为叶锁，绝不在持有 mu 时调用 Port、渠道网络发送、HTTP 下载或触盘 I/O。
type Manager struct {
	port            adapter.Port
	channels        map[string]*boundChannel
	boundAgents     map[string][]string
	configPath      string
	inboxDir        string
	bindingsPath    string
	parseAllowUsers func(data []byte) (map[string][]string, error)
	httpClient      *http.Client
	retryBase       time.Duration

	allowRefreshMu sync.Mutex
	bindingsMu     sync.Mutex
	hasConfigStat  bool
	lastConfigMod  time.Time
	lastConfigSize int64

	mu            sync.Mutex
	now           func() time.Time
	replyBindings map[api.SessionKey]replyBinding
	turns         map[string]*turnTracker
	dedupeOrder   []string
	dedupeSet     map[string]struct{}
}

// NewManager 构造并校验一个跨平台 IM 适配器实例。
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.Port == nil {
		return nil, fmt.Errorf("IM manager requires a non-nil adapter port")
	}
	if len(opts.Bindings) == 0 {
		return nil, fmt.Errorf("at least one IM channel binding is required")
	}

	channels := make(map[string]*boundChannel, len(opts.Bindings))
	agentSet := make(map[string]map[string]struct{})
	for _, b := range opts.Bindings {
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
		if !opts.Port.HasAgent(agentID) {
			return nil, fmt.Errorf("IM channel %q: agent %q not found", chID, agentID)
		}
		allow, allowAll := ParseAllowUsers(b.AllowUsers)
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

	configPath := strings.TrimSpace(opts.ConfigPath)
	var hasConfigStat bool
	var lastConfigMod time.Time
	var lastConfigSize int64
	if configPath != "" {
		if info, err := os.Stat(configPath); err == nil {
			hasConfigStat = true
			lastConfigMod = info.ModTime()
			lastConfigSize = info.Size()
		}
	}

	rawInboxDir := strings.TrimSpace(opts.InboxDir)
	inboxDir := rawInboxDir
	if inboxDir == "" {
		inboxDir = filepath.Join(os.TempDir(), "hyperbot-im-inbox")
	}
	bindingsPath := strings.TrimSpace(opts.BindingsPath)
	if bindingsPath == "" && rawInboxDir != "" {
		bindingsPath = filepath.Join(rawInboxDir, DefaultBindingsFile)
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = newDownloadHTTPClient()
	}
	retryBase := opts.RetryBase
	if retryBase <= 0 {
		retryBase = attachmentRetryBase
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	m := &Manager{
		port:            opts.Port,
		channels:        channels,
		boundAgents:     boundAgents,
		configPath:      configPath,
		inboxDir:        inboxDir,
		bindingsPath:    bindingsPath,
		parseAllowUsers: opts.ParseAllowUsers,
		httpClient:      httpClient,
		retryBase:       retryBase,
		now:             nowFn,
		hasConfigStat:   hasConfigStat,
		lastConfigMod:   lastConfigMod,
		lastConfigSize:  lastConfigSize,
		replyBindings:   make(map[api.SessionKey]replyBinding),
		turns:           make(map[string]*turnTracker),
		dedupeSet:       make(map[string]struct{}),
	}
	m.loadPersistedBindings()
	return m, nil
}

var (
	_ adapter.Adapter     = (*Manager)(nil)
	_ api.OutboundHandler = (*Manager)(nil)
)

// Name 返回适配器名称。
func (m *Manager) Name() string { return "im" }

// CanDeliver 纯内存判定当前是否存在指向 key 且渠道仍存活的回邮绑定，供推理前动态过滤 send_message 工具。
func (m *Manager) CanDeliver(key api.SessionKey) bool {
	if m == nil {
		return false
	}
	key = key.Normalize()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" {
		return false
	}
	m.mu.Lock()
	binding, ok := m.replyBindings[key]
	hasChan := ok && m.channels[binding.ChannelID] != nil
	m.mu.Unlock()
	return hasChan
}

// Attach 将 IM 适配器订阅到 Port 的事件与出站管道，返回幂等注销函数。
func (m *Manager) Attach() func() {
	unsubEv := m.port.SubscribeEvents(m.handleEvent)
	unsubOut := m.port.RegisterOutboundHandler(m)
	var once sync.Once
	return func() {
		once.Do(func() {
			unsubOut()
			unsubEv()
		})
	}
}

// ChannelsForAgent 返回绑定到指定 Agent 的运行时渠道 ID 列表副本。
func (m *Manager) ChannelsForAgent(agentID string) []string {
	if m == nil {
		return nil
	}
	return slices.Clone(m.boundAgents[strings.TrimSpace(agentID)])
}

// InboxDir 返回入站附件与磁盘引用索引目录路径。
func (m *Manager) InboxDir() string {
	if m == nil {
		return ""
	}
	return m.inboxDir
}

// SetNow 覆盖内部时钟函数（用于单测固定时间戳）；传 nil 时恢复 time.Now。
func (m *Manager) SetNow(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	m.mu.Lock()
	m.now = fn
	m.mu.Unlock()
}

func (m *Manager) nowTime() time.Time {
	m.mu.Lock()
	fn := m.now
	m.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// Run 挂载事件监听与出站处理器并启动全部已挂载渠道的长连接循环，阻塞至 ctx 取消或任一渠道返回致命错误。
func (m *Manager) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	detach := m.Attach()
	defer detach()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ids := slices.Sorted(maps.Keys(m.channels))
	errCh := make(chan error, len(ids))
	var wg sync.WaitGroup
	for _, id := range ids {
		bc := m.channels[id]
		wg.Add(1)
		go func(channelID string, ch Channel) {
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
		if reg, ok := bc.ch.(CommandRegistrar); ok {
			wg.Add(1)
			go func(channelID string, r CommandRegistrar) {
				defer wg.Done()
				syncCtx, syncCancel := context.WithTimeout(runCtx, sendTimeout)
				defer syncCancel()
				if err := r.SyncCommands(syncCtx, slices.Clone(builtinCommands)); err != nil && runCtx.Err() == nil {
					logx.Adapter().Warnf("im command sync failed: channel=%s err=%v", channelID, err)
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

func (m *Manager) markSeenLocked(dedupeKey string) bool {
	if _, exists := m.dedupeSet[dedupeKey]; exists {
		return false
	}
	if len(m.dedupeOrder) >= maxMessageDedupeEntries {
		oldest := m.dedupeOrder[0]
		m.dedupeOrder = m.dedupeOrder[1:]
		delete(m.dedupeSet, oldest)
	}
	m.dedupeOrder = append(m.dedupeOrder, dedupeKey)
	m.dedupeSet[dedupeKey] = struct{}{}
	return true
}

func (m *Manager) refreshAllowUsersIfChanged() {
	if m.configPath == "" || m.parseAllowUsers == nil {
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
		logx.Adapter().Warnf("im allow_users hot-reload read failed (%s): %v", m.configPath, err)
		return
	}
	parsed, err := m.parseAllowUsers(data)
	if err != nil {
		logx.Adapter().Warnf("im allow_users hot-reload skipped (invalid %s): %v", m.configPath, err)
		return
	}

	type allowEntry struct {
		allow    map[string]struct{}
		allowAll bool
	}
	updates := make(map[string]allowEntry, len(parsed))
	for chID, list := range parsed {
		chID = strings.TrimSpace(chID)
		if chID == "" {
			continue
		}
		allow, allowAll := ParseAllowUsers(list)
		updates[chID] = allowEntry{allow: allow, allowAll: allowAll}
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
	logx.Adapter().Infof("im allow_users hot-reloaded from %s", m.configPath)
}

func (m *Manager) isSenderAllowed(bc *boundChannel, senderID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bc.allowAll {
		return true
	}
	_, allowed := bc.allowUsers[senderID]
	return allowed
}

func (m *Manager) handleInbound(ctx context.Context, msg InboundMessage) {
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

	binding := replyBinding{
		ChannelID:    msg.ChannelID,
		ChatType:     msg.ChatType,
		PeerID:       msg.PeerID,
		ReplyToMsgID: msg.MessageID,
		UpdatedAt:    time.Now(),
	}

	m.refreshAllowUsersIfChanged()
	if !m.isSenderAllowed(bc, msg.SenderID) {
		platform := strings.TrimSpace(bc.ch.Platform())
		if platform == "" {
			platform = strings.TrimSpace(msg.Platform)
		}
		logx.Adapter().Warnf("im inbound rejected: channel=%s sender=%s not in allow_users", msg.ChannelID, msg.SenderID)
		m.sendText(ctx, bc.ch, binding, fmt.Sprintf(
			"当前用户未在 allow_users 白名单中，你的 %s 为：\n%s\n请将其加入 gateway.json 对应渠道的 allow_users（保存后立即生效，无需重启）。",
			senderIDLabel(platform),
			msg.SenderID,
		))
		return
	}

	logx.Adapter().Infof("im inbound: channel=%s peer=%s msg_id=%s ref_id=%s has_quote=%t text_runes=%d attachments=%d",
		msg.ChannelID, msg.PeerID, msg.MessageID, msg.RefID, msg.Quote != nil, len([]rune(msg.Text)), len(msg.Attachments))

	key := (api.SessionKey{
		AgentID:   bc.agentID,
		UserID:    msg.ChannelID + ":" + msg.SenderID,
		SessionID: msg.ChannelID + ":" + msg.PeerID,
	}).Normalize()

	m.mu.Lock()
	prev, existed := m.replyBindings[key]
	routeChanged := !existed ||
		prev.ChannelID != binding.ChannelID ||
		prev.ChatType != binding.ChatType ||
		prev.PeerID != binding.PeerID
	m.replyBindings[key] = binding
	m.mu.Unlock()
	if routeChanged {
		if err := m.persistBindings(); err != nil {
			logx.Adapter().Warnf("im persist reply bindings failed: %v", err)
		}
	}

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

	_, queued, ok := m.port.Submit(key, prompt)
	if !ok {
		m.sendText(ctx, bc.ch, binding, "当前会话忙碌或排队已满，请稍后再试或发送 /stop 中断。")
		return
	}
	if queued {
		m.sendText(ctx, bc.ch, binding, QueuedNoticeText)
		return
	}

	if tc, ok := bc.ch.(TypingChannel); ok {
		peerID := msg.PeerID
		replyMsgID := msg.MessageID
		typingSeconds := int(typingDuration / time.Second)
		go func() {
			typingCtx, cancel := context.WithTimeout(ctx, typingTimeout)
			defer cancel()
			if err := tc.NotifyTyping(typingCtx, peerID, replyMsgID, typingSeconds); err != nil {
				logx.Adapter().Debugf("im typing notify failed: channel=%s err=%v", msg.ChannelID, err)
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

func (m *Manager) handleSlashCommand(
	ctx context.Context,
	bc *boundChannel,
	key api.SessionKey,
	binding replyBinding,
	trimmed string,
	hasAttachments bool,
) (handled bool, rewrittenText string) {
	if isGoal, objective := parseGoalCommand(trimmed); isGoal {
		if objective == "" {
			m.sendText(ctx, bc.ch, binding, "用法: /goal <目标>")
			return true, ""
		}
		if err := m.port.StartGoal(key, objective); err != nil {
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
		m.sendText(ctx, bc.ch, binding, formatHelpText())
		return true, ""

	case "/stop":
		if len(fields) != 1 {
			return false, ""
		}
		recalled, interrupted := m.port.InterruptAndDrainQueued(key)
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
		if err := m.port.Reload(key.AgentID); err != nil {
			m.sendText(ctx, bc.ch, binding, "重载失败: "+err.Error())
			return true, ""
		}
		m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已重载 Agent %s 配置。", key.AgentID))
		return true, ""
	}
	return false, ""
}

func (m *Manager) channelFetcher(channelID string) AttachmentFetcher {
	bc := m.channels[channelID]
	if bc == nil {
		return nil
	}
	fetcher, _ := bc.ch.(AttachmentFetcher)
	return fetcher
}

func (m *Manager) buildPrompt(ctx context.Context, msg InboundMessage) string {
	var parts []string
	fetcher := m.channelFetcher(msg.ChannelID)
	canFetch := func(att InboundAttachment) bool {
		return strings.TrimSpace(att.URL) != "" || (fetcher != nil && strings.TrimSpace(att.FileID) != "")
	}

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
			qDir := RefDirPath(m.inboxDir, msg.ChannelID, msg.Quote.RefID)
			useFixed := qDir != ""
			if !useFixed {
				qDir = m.inboxDir
			}
			for i, qatt := range msg.Quote.Attachments {
				if canFetch(qatt) {
					fixedName := ""
					if useFixed {
						fixedName = fmt.Sprintf("%02d-%s", i+1, sanitizeAttachmentName(qatt.Filename, i))
					}
					savedPath, size, err := downloadAttachmentStreaming(ctx, m.httpClient, fetcher, qatt, i, qDir, fixedName, m.retryBase)
					if err != nil {
						logx.Adapter().Warnf("im quoted attachment download failed: channel=%s idx=%d err=%v", msg.ChannelID, i, err)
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
	directDir := RefDirPath(m.inboxDir, msg.ChannelID, msg.RefID)
	useDirectFixed := directDir != ""
	if !useDirectFixed {
		directDir = m.inboxDir
	}
	for i, att := range msg.Attachments {
		if canFetch(att) {
			fixedName := ""
			if useDirectFixed {
				fixedName = fmt.Sprintf("%02d-%s", i+1, sanitizeAttachmentName(att.Filename, i))
			}
			savedPath, size, err := downloadAttachmentStreaming(ctx, m.httpClient, fetcher, att, i, directDir, fixedName, m.retryBase)
			if err != nil {
				logx.Adapter().Warnf("im attachment download failed: channel=%s idx=%d err=%v", msg.ChannelID, i, err)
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
	return fmt.Sprintf("[IM %s] %s", m.nowTime().Format(promptTimeLayout), body)
}

func (m *Manager) sendText(ctx context.Context, ch Channel, binding replyBinding, text string) {
	if ch == nil || strings.TrimSpace(text) == "" {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if _, err := ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         text,
	}); err != nil {
		logx.Adapter().Warnf("im send failed: channel=%s peer=%s err=%v", binding.ChannelID, binding.PeerID, err)
	}
}

func (m *Manager) handleEvent(_ context.Context, ev api.GatewayEvent) {
	switch ev.Type {
	case api.EventRecord:
		if ev.Record != nil {
			m.onRecord(ev.SessionKey, ev.RequestID, *ev.Record)
		}
	case api.EventSteerConsumed:
		m.onSteerConsumed(ev.SessionKey, ev.RequestID)
	case api.EventTurnFinish:
		if ev.TurnFinish != nil {
			m.onTurnFinish(ev.SessionKey, ev.RequestID, ev.TurnFinish.Cancelled, ev.TurnFinish.ErrText)
		}
	}
}

func (m *Manager) Deliver(ctx context.Context, ev api.GatewayEvent) (api.OutboundResult, error) {
	if ev.Type != api.EventOutbound || ev.Outbound == nil {
		return api.OutboundResult{Handled: false}, nil
	}
	key := ev.SessionKey.Normalize()
	reqID := strings.TrimSpace(ev.RequestID)

	m.mu.Lock()
	binding, ok := m.replyBindings[key]
	var bc *boundChannel
	if ok {
		bc = m.channels[binding.ChannelID]
	}
	m.mu.Unlock()
	if !ok || bc == nil {
		return api.OutboundResult{Handled: false}, nil
	}

	text := strings.TrimSpace(ev.Outbound.Text)
	filePath := strings.TrimSpace(ev.Outbound.FilePath)
	mediaType := strings.ToLower(strings.TrimSpace(ev.Outbound.MediaType))

	timeout := sendTimeout
	if filePath != "" {
		timeout = mediaSendTimeout
	}
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := bc.ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         text,
		FilePath:     filePath,
		MediaType:    mediaType,
	})
	if err != nil {
		return api.OutboundResult{}, fmt.Errorf("send to IM channel %q: %w", binding.ChannelID, err)
	}

	if reqID != "" {
		m.mu.Lock()
		tracker := m.turns[reqID]
		if tracker == nil {
			tracker = &turnTracker{Key: key}
			m.turns[reqID] = tracker
		}
		tracker.SentByTool = true
		m.mu.Unlock()
	}

	if filePath != "" {
		mediaRef := strings.TrimSpace(res.MediaRefID)
		if mediaRef == "" {
			mediaRef = strings.TrimSpace(res.RefID)
		}
		if mediaRef != "" {
			if err := recordOutboundFileRef(m.inboxDir, binding.ChannelID, mediaRef, filePath); err != nil {
				logx.Adapter().Warnf("im outbound file ref record failed: channel=%s ref=%s err=%v", binding.ChannelID, mediaRef, err)
			}
		}
	}

	return api.OutboundResult{
		Handled:   true,
		Channel:   binding.ChannelID,
		MessageID: res.MessageID,
	}, nil
}

func (m *Manager) onRecord(key api.SessionKey, reqID string, rec api.Record) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	key = key.Normalize()
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, bound := m.replyBindings[key]; !bound {
		return
	}
	tracker := m.turns[reqID]
	if tracker == nil {
		tracker = &turnTracker{Key: key}
		m.turns[reqID] = tracker
	}
	if rec.Type == api.RecMessage && rec.Msg != nil && rec.Msg.Role == "assistant" && len(rec.Msg.ToolCalls) == 0 {
		if txt := strings.TrimSpace(rec.Msg.Content); txt != "" {
			tracker.LastFinalText = txt
		}
	}
	if rec.Type == api.RecError {
		if txt := strings.TrimSpace(rec.Text); txt != "" {
			tracker.LastErrorText = txt
		}
	}
}

func (m *Manager) onSteerConsumed(key api.SessionKey, reqID string) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	key = key.Normalize()
	m.mu.Lock()
	if tracker := m.turns[reqID]; tracker != nil && tracker.Key == key {
		tracker.SentByTool = false
		tracker.LastFinalText = ""
	}
	m.mu.Unlock()
}

func (m *Manager) onTurnFinish(key api.SessionKey, reqID string, cancelled bool, errText string) {
	reqID = strings.TrimSpace(reqID)
	key = key.Normalize()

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

	sendCtx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	if _, err := bc.ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         fallback,
	}); err != nil {
		logx.Adapter().Warnf("im fallback send failed: channel=%s peer=%s req=%s err=%v",
			binding.ChannelID, binding.PeerID, reqID, err)
	}
}
