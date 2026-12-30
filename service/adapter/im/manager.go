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
	"HyperBot/service/layout"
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

// Manager 管理监听模式下挂载的 IM 渠道、静态入站路由、动态会话回邮表、入站去重与兜底回复状态。
// 锁序约束：allowRefreshMu -> mu；replyBindings 自有独立锁序（persistMu -> replyBindings.mu）；mu 为叶锁，绝不在持有 mu 时调用 Port、onSessionRotate、replyBindings、网络发送、HTTP 下载或触盘 I/O。
type Manager struct {
	port            adapter.Port
	channels        map[string]*boundChannel
	router          *routeResolver
	replyBindings   *replyBindingStore
	configPath      string
	inboxDir        string
	httpClient       *http.Client
	retryBase        time.Duration
	restartInitDelay time.Duration
	restartMaxDelay  time.Duration
	stableRunMin     time.Duration
	onSessionRotate  func(oldKey, newKey api.SessionKey) (int, error)

	allowRefreshMu sync.Mutex
	hasConfigStat  bool
	lastConfigMod  time.Time
	lastConfigSize int64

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
			label = adapter.IMSenderIDLabel(b.Channel.Platform())
		}
		allow, allowAll := ParseAllowUsers(b.AllowUsers)
		channels[chID] = &boundChannel{
			ch:            b.Channel,
			direct:        direct,
			group:         group,
			senderIDLabel: label,
			allowUsers:    allow,
			allowAll:      allowAll,
		}
	}

	router, err := newRouteResolver(channels, opts.Bindings, opts.Routes, opts.Port.HasAgent)
	if err != nil {
		return nil, err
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
		bindingsPath = filepath.Join(rawInboxDir, layout.IMBindingsFile)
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

	replyBindings := newReplyBindingStore(bindingsPath)
	replyBindings.Load(func(agentID string, conv ConversationKey) bool {
		bc := channels[conv.ChannelID]
		return bc != nil && bc.supportsChatType(conv.ChatType) && router.Allows(agentID, conv)
	})

	dedupe, err := lru.New[string, struct{}](maxMessageDedupeEntries)
	if err != nil {
		return nil, fmt.Errorf("init IM dedupe cache: %w", err)
	}

	return &Manager{
		port:            opts.Port,
		channels:        channels,
		router:          router,
		replyBindings:   replyBindings,
		configPath:      configPath,
		inboxDir:        inboxDir,
		httpClient:       httpClient,
		retryBase:        retryBase,
		restartInitDelay: restartInitDelay,
		restartMaxDelay:  restartMaxDelay,
		stableRunMin:     stableRunMin,
		onSessionRotate:  opts.OnSessionRotate,
		now:             nowFn,
		hasConfigStat:   hasConfigStat,
		lastConfigMod:   lastConfigMod,
		lastConfigSize:  lastConfigSize,
		turns:           make(map[string]*turnTracker),
		dedupe:          dedupe,
	}, nil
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

// ChannelsForAgent 返回绑定到指定 Agent 的运行时渠道 ID 列表副本。
func (m *Manager) ChannelsForAgent(agentID string) []string {
	if m == nil {
		return nil
	}
	return m.router.channelsForAgent(agentID)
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
		ch := bc.ch
		wg.Add(1)
		go m.runChannelSupervised(ctx, &wg, channelID, ch)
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

func (m *Manager) runChannelSupervised(ctx context.Context, wg *sync.WaitGroup, channelID string, ch Channel) {
	defer wg.Done()
	delay := m.restartInitDelay
	for ctx.Err() == nil {
		started := time.Now()
		err := m.runChannelOnceSafe(ctx, channelID, ch)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= m.stableRunMin {
			delay = m.restartInitDelay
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

func (m *Manager) refreshAllowUsersIfChanged() {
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
		logx.Adapter().Warnf("im allow_users hot-reload read failed (%s): %v", m.configPath, err)
		return
	}
	parsed, err := adapter.ParseIMAllowUsers(data)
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
