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
	{Command: "/new", Description: "开启新会话（保留长期记忆）"},
	{Command: "/goal", Description: "启动目标任务（/goal <目标>）"},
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

type turnTracker struct {
	Key           api.SessionKey
	LastFinalText string
	LastErrorText string
	SentByTool    bool
}

// Manager 管理监听模式下挂载的 IM 渠道、静态入站路由、动态会话回邮表、入站去重与兜底回复状态。
// 锁序约束：allowRefreshMu -> mu；routes 自有独立锁序（persistMu -> routes.mu）；mu 为叶锁，绝不在持有 mu 时调用 Port、onSessionRotate、routes、网络发送、HTTP 下载或触盘 I/O。
type Manager struct {
	port            adapter.Port
	channels        map[string]*boundChannel
	router          *routeResolver
	routes          *routeStore
	configPath      string
	inboxDir        string
	httpClient      *http.Client
	retryBase       time.Duration
	onSessionRotate func(oldKey, newKey api.SessionKey) (int, error)

	allowRefreshMu sync.Mutex
	hasConfigStat  bool
	lastConfigMod  time.Time
	lastConfigSize int64

	mu          sync.Mutex
	now         func() time.Time
	turns       map[string]*turnTracker
	dedupeOrder []string
	dedupeSet   map[string]struct{}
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

	routes := newRouteStore(bindingsPath)
	routes.Load(func(agentID string, conv ConversationKey) bool {
		bc := channels[conv.ChannelID]
		return bc != nil && bc.supportsChatType(conv.ChatType) && router.Allows(agentID, conv)
	})

	return &Manager{
		port:            opts.Port,
		channels:        channels,
		router:          router,
		routes:          routes,
		configPath:      configPath,
		inboxDir:        inboxDir,
		httpClient:      httpClient,
		retryBase:       retryBase,
		onSessionRotate: opts.OnSessionRotate,
		now:             nowFn,
		hasConfigStat:   hasConfigStat,
		lastConfigMod:   lastConfigMod,
		lastConfigSize:  lastConfigSize,
		turns:           make(map[string]*turnTracker),
		dedupeSet:       make(map[string]struct{}),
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
