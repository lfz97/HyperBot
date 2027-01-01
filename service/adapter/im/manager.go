package im

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/logx"

	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	maxMessageDedupeEntries        = 2048
	sendTimeout                    = 30 * time.Second
	mediaSendTimeout               = 10 * time.Minute
	typingTimeout                  = 5 * time.Second
	typingDuration                 = 60 * time.Second
	defaultChannelRestartInitDelay = 1 * time.Second
	defaultChannelRestartMaxDelay  = 60 * time.Second
	defaultChannelStableRunMin     = 30 * time.Second
	promptTimeLayout               = "2006-01-02 15:04:05"
)

var builtinCommands = []Command{
	{Command: "/new", Description: "开启新会话（保留长期记忆）"},
	{Command: "/goal", Description: "启动目标任务（/goal <目标>）"},
	{Command: "/status", Description: "查看当前会话与后台任务状态"},
	{Command: "/stop", Description: "中断当前运行并清空排队"},
	{Command: "/reload", Description: "重载当前 Agent 配置"},
	{Command: "/help", Description: "查看可用指令"},
}

type boundChannel struct {
	ch            Channel
	agentID       string
	direct        DirectChannel
	group         GroupChannel
	senderIDLabel string
	allowUsers    map[string]struct{}
	allowAll      bool
}

func (bc *boundChannel) supportsChatType(chatType string) bool {
	if bc == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(chatType)) {
	case "", ChatTypeC2C:
		return bc.direct != nil
	case ChatTypeGroup:
		return bc.group != nil
	default:
		return false
	}
}

func (bc *boundChannel) send(ctx context.Context, chatType string, msg OutboundMessage) (SendResult, error) {
	if bc == nil || bc.ch == nil {
		return SendResult{}, fmt.Errorf("IM channel is nil")
	}
	switch strings.ToLower(strings.TrimSpace(chatType)) {
	case "", ChatTypeC2C:
		if bc.direct == nil {
			return SendResult{}, fmt.Errorf("IM channel %q (%s) does not support c2c messaging", bc.ch.ID(), bc.ch.Platform())
		}
		return bc.direct.SendC2C(ctx, msg)
	case ChatTypeGroup:
		if bc.group == nil {
			return SendResult{}, fmt.Errorf("IM channel %q (%s) does not support group messaging", bc.ch.ID(), bc.ch.Platform())
		}
		return bc.group.SendGroup(ctx, msg)
	default:
		return SendResult{}, fmt.Errorf("unsupported IM chat_type %q", chatType)
	}
}

type turnEventKind uint8

const (
	turnEventText turnEventKind = iota
	turnEventError
)

type turnEvent struct {
	Kind turnEventKind
	Text string
}

type turnTracker struct {
	Key        api.SessionKey
	SentByTool bool
	Events     []turnEvent
}

// Manager 管理监听模式下挂载的 IM 渠道（严格 1 Agent ↔ 1 Channel）、动态会话回邮表、入站去重与兜底回复状态。
// 锁序约束：replyBindings 自有独立锁序（persistMu -> replyBindings.mu）；mu 为叶锁，绝不在持有 mu 时调用 Port、onSessionRotate、replyBindings、网络发送、HTTP 下载或触盘 I/O。
type Manager struct {
	port             adapter.Port
	channels         map[string]*boundChannel
	replyBindings    *replyBindingStore
	notifier         *systemNotifier
	ownedStore       *Store
	inboxDir         string
	httpClient       *http.Client
	retryBase        time.Duration
	restartInitDelay time.Duration
	restartMaxDelay  time.Duration
	stableRunMin     time.Duration
	onSessionRotate  func(oldKey, newKey api.SessionKey) (int, error)

	mu     sync.Mutex
	now    func() time.Time
	turns  map[string]*turnTracker
	dedupe *lru.Cache[string, struct{}]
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
	seenAgent := make(map[string]string, len(opts.Bindings))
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
		if prevCh, dup := seenAgent[agentID]; dup {
			return nil, fmt.Errorf("IM channel %q: agent %q is already bound to channel %q", chID, agentID, prevCh)
		}
		seenAgent[agentID] = chID
		direct, _ := b.Channel.(DirectChannel)
		group, _ := b.Channel.(GroupChannel)
		if direct == nil && group == nil {
			return nil, fmt.Errorf("IM channel %q must implement DirectChannel or GroupChannel", chID)
		}
		label := strings.TrimSpace(b.SenderIDLabel)
		if label == "" {
			if lbl, ok := b.Channel.(SenderIDLabeler); ok {
				label = strings.TrimSpace(lbl.SenderIDLabel())
			}
		}
		if label == "" {
			label = SenderIDLabel(b.Channel.Platform())
		}
		allow, allowAll := ParseAllowUsers(b.AllowUsers)
		channels[chID] = &boundChannel{
			ch:            b.Channel,
			agentID:       agentID,
			direct:        direct,
			group:         group,
			senderIDLabel: label,
			allowUsers:    allow,
			allowAll:      allowAll,
		}
	}

	rawInboxDir := strings.TrimSpace(opts.InboxDir)
	inboxDir := rawInboxDir
	if inboxDir == "" {
		inboxDir = filepath.Join(os.TempDir(), "hyperbot-im-inbox")
	}

	var ownedStore *Store
	sessionStore := opts.SessionStore
	if sessionStore == nil && strings.TrimSpace(opts.DBPath) != "" {
		st, err := OpenStore(StoreOptions{DBPath: opts.DBPath})
		if err != nil {
			return nil, fmt.Errorf("open IM session store: %w", err)
		}
		ownedStore = st
		sessionStore = st
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = newDownloadHTTPClient()
	}
	retryBase := opts.RetryBase
	if retryBase <= 0 {
		retryBase = attachmentRetryBase
	}
	restartInitDelay := opts.ChannelRestartInitDelay
	if restartInitDelay <= 0 {
		restartInitDelay = defaultChannelRestartInitDelay
	}
	restartMaxDelay := opts.ChannelRestartMaxDelay
	if restartMaxDelay <= 0 {
		restartMaxDelay = defaultChannelRestartMaxDelay
	}
	if restartMaxDelay < restartInitDelay {
		restartMaxDelay = restartInitDelay
	}
	stableRunMin := opts.ChannelStableRunMin
	if stableRunMin <= 0 {
		stableRunMin = defaultChannelStableRunMin
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	replyBindings := newReplyBindingStore(sessionStore)
	replyBindings.Load(func(agentID string, conv ConversationKey) bool {
		bc := channels[conv.ChannelID]
		return bc != nil && bc.agentID == strings.TrimSpace(agentID) && bc.supportsChatType(conv.ChatType)
	})

	dedupe, err := lru.New[string, struct{}](maxMessageDedupeEntries)
	if err != nil {
		if ownedStore != nil {
			_ = ownedStore.Close()
		}
		return nil, fmt.Errorf("init IM dedupe cache: %w", err)
	}

	m := &Manager{
		port:             opts.Port,
		channels:         channels,
		replyBindings:    replyBindings,
		ownedStore:       ownedStore,
		inboxDir:         inboxDir,
		httpClient:       httpClient,
		retryBase:        retryBase,
		restartInitDelay: restartInitDelay,
		restartMaxDelay:  restartMaxDelay,
		stableRunMin:     stableRunMin,
		onSessionRotate:  opts.OnSessionRotate,
		now:              nowFn,
		turns:            make(map[string]*turnTracker),
		dedupe:           dedupe,
	}
	m.notifier = &systemNotifier{
		channels:      channels,
		replyBindings: replyBindings,
		hasAgent:      opts.Port.HasAgent,
		isAllowed:     m.isSenderAllowed,
		timeout:       sendTimeout,
	}
	return m, nil
}

var (
	_ adapter.Adapter     = (*Manager)(nil)
	_ api.OutboundHandler = (*Manager)(nil)
)

// Name 返回适配器名称。
func (m *Manager) Name() string { return "im" }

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

// InboxDir 返回入站附件与磁盘引用索引目录路径。
func (m *Manager) InboxDir() string {
	if m == nil {
		return ""
	}
	return m.inboxDir
}

func (m *Manager) nowTime() time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return time.Now()
}

// NotifyChannelC2C 向指定渠道下已知且仍在 allow_users 白名单内的全部单聊用户尽力推送一条系统消息（自动附加 [系统] 标签）。
func (m *Manager) NotifyChannelC2C(ctx context.Context, channelID, text string) {
	if m == nil || m.notifier == nil {
		return
	}
	m.notifier.BroadcastC2C(ctx, channelID, text)
}

// Run 挂载事件监听与出站处理器并独立监管全部已挂载渠道的长连接循环，阻塞至 ctx 取消。
// 单个渠道异常退出或 panic 仅在渠道内做指数退避重连，绝不级联取消其他渠道或整个 Daemon。
func (m *Manager) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	detach := m.Attach()
	defer detach()

	var wg sync.WaitGroup
	ids := slices.Sorted(maps.Keys(m.channels))
	for _, id := range ids {
		bc := m.channels[id]
		channelID := id
		agentID := bc.agentID
		ch := bc.ch
		wg.Add(1)
		go m.runChannelSupervised(ctx, &wg, channelID, agentID, ch)
		if reg, ok := bc.ch.(CommandRegistrar); ok {
			wg.Add(1)
			go func() {
				defer wg.Done()
				syncCtx, syncCancel := context.WithTimeout(ctx, sendTimeout)
				defer syncCancel()
				if err := reg.SyncCommands(syncCtx, slices.Clone(builtinCommands)); err != nil && ctx.Err() == nil {
					logx.Adapter().Warnf("im command sync failed: channel=%s err=%v", channelID, err)
				}
			}()
		}
	}
	wg.Wait()
	return nil
}

func (m *Manager) runChannelSupervised(ctx context.Context, wg *sync.WaitGroup, channelID, agentID string, ch Channel) {
	defer wg.Done()
	hook, hasHook := ch.(ReadyHook)
	if hasHook {
		defer hook.SetOnReady(nil)
	}
	delay := m.restartInitDelay
	canNotify := true
	for ctx.Err() == nil {
		attemptCtx, attemptCancel := context.WithCancel(ctx)
		var (
			notifyMu     sync.Mutex
			notifyClosed bool
			notifyOnce   sync.Once
			notified     bool
			notifyWg     sync.WaitGroup
		)
		if hasHook {
			allow := canNotify
			hook.SetOnReady(func() {
				if !allow {
					return
				}
				notifyOnce.Do(func() {
					notifyMu.Lock()
					if notifyClosed || attemptCtx.Err() != nil {
						notifyMu.Unlock()
						return
					}
					notified = true
					notifyWg.Add(1)
					notifyMu.Unlock()
					go func() {
						defer notifyWg.Done()
						defer func() {
							if r := recover(); r != nil {
								logx.Adapter().Errorf("im online notice panic recovered: channel=%s agent=%s panic=%v", channelID, agentID, r)
							}
						}()
						m.NotifyChannelC2C(attemptCtx, channelID, formatOnlineNotice(agentID))
					}()
				})
			})
		}

		started := time.Now()
		err := m.runChannelOnceSafe(attemptCtx, channelID, ch)
		attemptCancel()
		if hasHook {
			hook.SetOnReady(nil)
		}
		notifyMu.Lock()
		notifyClosed = true
		didNotify := notified
		notifyMu.Unlock()
		notifyWg.Wait()

		if ctx.Err() != nil {
			return
		}
		if didNotify {
			canNotify = false
		}
		if time.Since(started) >= m.stableRunMin {
			delay = m.restartInitDelay
			canNotify = true
		}
		if err != nil {
			logx.Adapter().Errorf("im channel exited with error (restarting in %s): channel=%s err=%v", delay, channelID, err)
		} else {
			logx.Adapter().Warnf("im channel exited unexpectedly (restarting in %s): channel=%s", delay, channelID)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, m.restartMaxDelay)
	}
}

func (m *Manager) runChannelOnceSafe(ctx context.Context, channelID string, ch Channel) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return ch.Start(ctx, func(msgCtx context.Context, msg InboundMessage) {
		if strings.TrimSpace(msg.ChannelID) == "" {
			msg.ChannelID = channelID
		}
		m.handleInbound(msgCtx, msg)
	})
}

func (m *Manager) markSeenLocked(dedupeKey string) bool {
	if m.dedupe.Contains(dedupeKey) {
		return false
	}
	m.dedupe.Add(dedupeKey, struct{}{})
	return true
}

// Close 关闭由 Manager 内部打开的 SQLite 会话存储（若外部传入 SessionStore 则不代为关闭）。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	owned := m.ownedStore
	m.ownedStore = nil
	m.mu.Unlock()
	if owned == nil {
		return nil
	}
	return owned.Close()
}

// UpdateAllowUsers 推送式热更新指定运行时渠道的 allow_users 白名单（仅在归属 agentID 一致时立即生效，线程安全）。
func (m *Manager) UpdateAllowUsers(channelID, agentID string, allowUsers []string) {
	if m == nil {
		return
	}
	channelID = strings.TrimSpace(channelID)
	agentID = strings.TrimSpace(agentID)
	if channelID == "" || agentID == "" {
		return
	}
	allow, allowAll := ParseAllowUsers(allowUsers)
	var updated bool
	m.mu.Lock()
	bc := m.channels[channelID]
	if bc != nil && bc.agentID == agentID {
		bc.allowUsers = allow
		bc.allowAll = allowAll
		updated = true
	}
	m.mu.Unlock()
	if updated {
		logx.Adapter().Infof("im allow_users hot-reloaded: channel=%s agent=%s count=%d allow_all=%t", channelID, agentID, len(allow), allowAll)
	}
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
