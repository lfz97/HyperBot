package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/logx"
)

const (
	turnShutdownTimeout      = 2 * time.Second
	DefaultRoomIdleTTL       = 2 * time.Hour
	defaultRoomSweepInterval = 5 * time.Minute
)

// IMChannelLister 是可选的只读 IM 渠道摘要提供者（通常由 boot/serve.go 注入 im.Store.IMChannels），
// 供主 Agent 只读查询已配置的 IM 渠道与绑定关系（不含密钥），同时保持 gateway 零 adapter 依赖。
type IMChannelLister func(agentID string) []api.IMChannelSummary

// BeforeAgentDeleteHook 是可选的删除 Agent 前置守卫（如检查 IM 路由或计划任务引用），返回 error 时阻止删除。
type BeforeAgentDeleteHook func(agentID string) error

// Options 描述构建 Gateway 所需的配置存储、多 Agent 引擎工厂与进程级初始化回调。
type Options struct {
	Store             *ConfigStore
	EngineFactory     EngineFactory
	ToolPool          *toolsets.ToolPool
	InitialNotices    []api.Notice
	OnObservability   func(config.Observability) []api.Notice
	Schedule          api.ScheduleService
	IMChannels        IMChannelLister
	BeforeAgentDelete BeforeAgentDeleteHook
	RoomIdleTTL       time.Duration // 空闲 sessionRoom 回收阈值，<=0 默认 DefaultRoomIdleTTL
}

// Gateway 管理网关配置文件、多 Agent 引擎实例、多会话内存房间及并发控制。
// 锁序约束：reloadMu -> mu -> room.mu -> bus.mu。绝不在持有 mu、room.mu 或 bus.mu 时调用 Engine、同步回调或触盘 I/O。
type Gateway struct {
	store             *ConfigStore
	factory           EngineFactory
	tools             *toolsets.ToolPool
	hub               *eventHub
	initialNotices    []api.Notice
	onObservability   func(config.Observability) []api.Notice
	schedule          api.ScheduleService
	imChannels        IMChannelLister
	beforeAgentDelete BeforeAgentDeleteHook
	roomIdleTTL       time.Duration

	closeCtx context.Context
	cancel   context.CancelFunc

	reloadMu sync.Mutex
	mu       sync.Mutex
	closing  bool

	catalogGen     uint64
	catalog        *GatewayConfig // 发布后只读的不可变目录快照，仅整指针替换
	agents         map[string]*agentSlot
	mutatingAgents map[string]int // 正在执行 DB 写入/驱逐/删除的 Agent 计数，阻止并发启动新 turn
	deletingAgents map[string]int // 正在执行删除流程的 Agent 计数，阻止并发绑定 IM 渠道

	rooms map[api.SessionKey]*sessionRoom

	ready        bool
	globalNotice noticeSlot
	bus          *eventBus

	wg        sync.WaitGroup
	sweepOnce sync.Once
	closeOnce sync.Once
}

var _ Engine = (*engine.Engine)(nil)

// SetIMChannelLister 注入外围只读 IM 渠道摘要提供者（通常在 boot.Serve 组装期调用），供主 Agent 查询渠道与绑定状态。
func (g *Gateway) SetIMChannelLister(fn IMChannelLister) {
	g.mu.Lock()
	g.imChannels = fn
	g.mu.Unlock()
}

// SetBeforeAgentDelete 注入删除 Agent 前的引用守卫回调（如检查 IM 路由或计划任务引用）。
func (g *Gateway) SetBeforeAgentDelete(fn BeforeAgentDeleteHook) {
	g.mu.Lock()
	g.beforeAgentDelete = fn
	g.mu.Unlock()
}

func (g *Gateway) beforeAgentDeleteHook() BeforeAgentDeleteHook {
	g.mu.Lock()
	fn := g.beforeAgentDelete
	g.mu.Unlock()
	return fn
}

func (g *Gateway) imChannelLister() IMChannelLister {
	g.mu.Lock()
	fn := g.imChannels
	g.mu.Unlock()
	return fn
}

// agentSlot 持有单个 Agent 的运行实例、元信息与惰性启动状态（受 Gateway.mu 保护）。
type agentSlot struct {
	eng         Engine
	info        engine.RuntimeInfo
	starting    chan struct{} // 惰性 Start 进行中非 nil，结束后关闭唤醒等待方
	startErr    error
	startFailed bool // 抑制 StartupInfo 轮询失败重入
}

// newEngine 为每个主 Agent 注入宿主工具、通用出站发送工具、定时任务工具及内置运维技能，再经工厂构造实例。
func (g *Gateway) newEngine(agentID string, leased toolsets.AgentTools) Engine {
	tools := append(g.hostTools(agentID), g.outboundTools(agentID)...)
	tools = append(tools, g.scheduleTools(agentID)...)
	return g.factory(agentID, EngineOptions{
		HostTools:     tools,
		BuiltinSkills: hostBuiltinSkills,
		ToolFilter:    g.outboundToolFilter(agentID),
		ToolGuard:     g.toolGuard(agentID),
		BorrowedTools: leased,
	})
}

// New 构造 Gateway 实例，尚未探测配置或启动任何 Agent。
func New(opts Options) *Gateway {
	factory := opts.EngineFactory
	if factory == nil {
		factory = func(_ string, eo EngineOptions) Engine {
			return engine.New(
				engine.WithHostTools(eo.HostTools...),
				engine.WithBuiltinSkills(eo.BuiltinSkills),
				engine.WithToolFilter(eo.ToolFilter),
				engine.WithToolGuard(eo.ToolGuard),
				engine.WithBorrowedTools(eo.BorrowedTools),
			)
		}
	}
	toolPool := opts.ToolPool
	if toolPool == nil {
		toolPool = toolsets.NewPool()
	}
	roomIdleTTL := opts.RoomIdleTTL
	if roomIdleTTL <= 0 {
		roomIdleTTL = DefaultRoomIdleTTL
	}
	closeCtx, cancel := context.WithCancel(context.Background())
	g := &Gateway{
		store:             opts.Store,
		factory:           factory,
		tools:             toolPool,
		initialNotices:    append([]api.Notice(nil), opts.InitialNotices...),
		onObservability:   opts.OnObservability,
		schedule:          opts.Schedule,
		imChannels:        opts.IMChannels,
		beforeAgentDelete: opts.BeforeAgentDelete,
		roomIdleTTL:       roomIdleTTL,
		closeCtx:          closeCtx,
		cancel:            cancel,
		agents:            make(map[string]*agentSlot),
		mutatingAgents:    make(map[string]int),
		deletingAgents:    make(map[string]int),
		rooms:             make(map[api.SessionKey]*sessionRoom),
		globalNotice:      noticeSlot{current: engine.Notice{Kind: engine.NoticeNone}},
		bus:               newEventBus(),
	}
	g.hub = newEventHub(g)
	return g
}

func (g *Gateway) enqueueEventLocked(ev api.GatewayEvent) func() {
	if g.bus == nil {
		return nil
	}
	_, dispatch := g.bus.Enqueue(ev)
	return dispatch
}

// HasAgent 判断指定 Agent 是否已在当前目录配置中注册且未处于删除流程中。
func (g *Gateway) HasAgent(agentID string) bool {
	agentID = strings.TrimSpace(agentID)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hasConfiguredAgentLocked(agentID) && g.deletingAgents[agentID] == 0
}

// SubscribeEvents 注册统一网关事件监听器，返回幂等注销函数。
func (g *Gateway) SubscribeEvents(handler func(context.Context, api.GatewayEvent)) func() {
	return g.bus.SubscribeEvents(handler)
}

// SubscribeStream 订阅网关实时事件流（供 SSE 等长连接消费），userID 非空时仅投递该用户与全局事件。
func (g *Gateway) SubscribeStream(userID string, buf int) (<-chan api.GatewayEvent, func()) {
	return g.bus.SubscribeStream(userID, buf)
}

// RegisterOutboundHandler 注册渠道无关的出站消息处理器（如 IM Adapter），返回幂等注销函数。
func (g *Gateway) RegisterOutboundHandler(handler api.OutboundHandler) func() {
	return g.bus.RegisterOutboundHandler(handler)
}

// CanDeliver 判断当前是否已注册能够向指定会话投递的出站适配器。
func (g *Gateway) CanDeliver(key api.SessionKey) bool {
	return g.bus.CanDeliver(key)
}

// SessionSnapshot 原子返回指定会话房间的水合只读快照，并携带与事件流严格线性化的 Seq。
func (g *Gateway) SessionSnapshot(key api.SessionKey) api.SessionSnapshot {
	key = key.Normalize()
	g.mu.Lock()
	room := g.rooms[key]
	global := toAPINotice(g.globalNotice.current)
	if room == nil {
		seq := g.bus.CurrentSeq()
		g.mu.Unlock()
		return api.SessionSnapshot{
			Seq:          seq,
			Notice:       global,
			GlobalNotice: global,
		}
	}
	room.mu.Lock()
	room.touchLocked(time.Now())
	seq := g.bus.CurrentSeq()
	snap := api.SessionSnapshot{
		Seq:          seq,
		Records:      slices.Clone(room.records),
		RunState:     api.RunState{Running: room.activeReqID != ""},
		Notice:       toAPINotice(room.notice.current),
		GlobalNotice: global,
		Todos:        room.todosSnapshotLocked(),
		Queued:       slices.Clone(room.queued),
		Deferred:     len(room.deferred),
	}
	room.mu.Unlock()
	g.mu.Unlock()
	if global.SetAt.After(snap.Notice.SetAt) {
		snap.Notice = global
	}
	return snap
}

func (g *Gateway) startRoomSweeper() {
	if g.roomIdleTTL <= 0 {
		return
	}
	g.sweepOnce.Do(func() {
		g.mu.Lock()
		if g.closing {
			g.mu.Unlock()
			return
		}
		g.wg.Add(1)
		g.mu.Unlock()

		interval := defaultRoomSweepInterval
		if half := g.roomIdleTTL / 2; half < interval {
			interval = half
		}
		if interval < 10*time.Millisecond {
			interval = 10 * time.Millisecond
		}
		go func() {
			defer g.wg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-g.closeCtx.Done():
					return
				case now := <-ticker.C:
					g.evictIdleRooms(now)
				}
			}
		}()
	})
}

// evictIdleRooms 回收空闲超过 roomIdleTTL 且无在途运行/操作/排队输入的内存房间；
// 持久化历史完整保留在 session.db 中，按需通过 /resume 重新水合。
func (g *Gateway) evictIdleRooms(now time.Time) int {
	if g.roomIdleTTL <= 0 {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	evicted := 0
	g.mu.Lock()
	for key, room := range g.rooms {
		room.mu.Lock()
		idle := room.activeReqID == "" &&
			!room.sessionOp &&
			len(room.queued) == 0 &&
			len(room.inflightSteer) == 0 &&
			len(room.deferred) == 0 &&
			!room.lastActive.IsZero() &&
			now.Sub(room.lastActive) >= g.roomIdleTTL
		room.mu.Unlock()
		if idle {
			delete(g.rooms, key)
			evicted++
		}
	}
	g.mu.Unlock()
	if evicted > 0 {
		logx.Gateway().Infof("evicted idle session rooms: count=%d ttl=%s", evicted, g.roomIdleTTL)
	}
	return evicted
}

// Init 经 ConfigStore.LoadOrInit 打开 gateway/gateway.db 与可选 observability.json，随后直接进入就绪态；
// 无模型时以空模型池就绪，存在可用模型且 agents 表为空时自动插入默认 main Agent，Engine 实例按需惰性启动。
func (g *Gateway) Init() error {
	if g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}
	cfg, err := g.store.LoadOrInit()
	if err != nil {
		logx.Gateway().Errorf("gateway bootstrap failed: %v", err)
		return err
	}
	g.startRoomSweeper()
	notices := make([]engine.Notice, 0, len(g.initialNotices))
	for _, n := range g.initialNotices {
		notices = append(notices, fromAPINotice(n))
	}
	return g.loadAgents(cfg, notices)
}

func sortedAgentIDs(items map[string]AgentConfig) []string {
	return slices.Sorted(maps.Keys(items))
}

func shutdownEngines(engines []Engine) {
	for _, eng := range engines {
		eng.SetSink(nil)
		eng.Shutdown()
	}
}

// loadAgents 只登记有效 Agent 清单并初始化可观测性，不在启动期预拉起 Engine 实例；
// 真正使用或切换到某个 Agent 时再通过 ensureAgent 单飞惰性启动。
func (g *Gateway) loadAgents(cfg *GatewayConfig, baseNotices []engine.Notice) error {
	notices := append([]engine.Notice(nil), baseNotices...)
	if g.onObservability != nil {
		for _, n := range g.onObservability(cfg.Observability) {
			notices = append(notices, fromAPINotice(n))
		}
	}

	var batch eventBatch
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	g.catalogGen++
	g.catalog = cfg.Clone()
	for _, slot := range g.agents {
		slot.startFailed = false
	}
	// 会话 ID 由客户端生成：启动通知先落全局槽位，客户端建房间时继承
	for _, n := range notices {
		g.applyGlobalNoticeLocked(n)
	}
	g.ready = true
	if len(notices) > 0 {
		lastNotice := toAPINotice(g.globalNotice.current)
		batch.add(g.enqueueEventLocked(api.GatewayEvent{Type: api.EventNotice, Notice: &lastNotice}))
	}
	batch.add(g.enqueueEventLocked(api.GatewayEvent{Type: api.EventCatalog}))
	g.mu.Unlock()
	batch.dispatch()
	logx.Gateway().Infof("gateway ready: agents=%v models=%d has_models=%t",
		sortedAgentIDs(cfg.Agents), len(cfg.Models), HasValidModels(cfg))
	return nil
}

// Close 幂等停机：摘除回调、取消全部在途运行并关闭所有 Agent 引擎与底层配置库。
func (g *Gateway) Close() {
	g.closeOnce.Do(func() {
		type cancelTarget struct {
			eng    Engine
			reqID  string
			cancel context.CancelFunc
		}
		var targets []cancelTarget
		var allEngines []Engine

		g.mu.Lock()
		g.closing = true
		cancel := g.cancel
		for _, slot := range g.agents {
			if slot.eng != nil {
				allEngines = append(allEngines, slot.eng)
			}
		}
		for key, room := range g.rooms {
			eng := g.activeEngineLocked(key.AgentID)
			room.mu.Lock()
			if room.activeReqID != "" {
				room.markCancellingLocked()
				targets = append(targets, cancelTarget{
					eng:    eng,
					reqID:  room.activeReqID,
					cancel: room.activeCancel,
				})
			}
			room.mu.Unlock()
		}
		g.mu.Unlock()

		logx.Gateway().Infof("gateway closing: engines=%d active_turns=%d", len(allEngines), len(targets))

		g.hub.close()
		cancel()
		for _, eng := range allEngines {
			eng.SetSink(nil)
		}
		for _, target := range targets {
			target.cancel()
			if target.eng != nil {
				target.eng.Cancel(target.reqID)
			}
		}

		waitWithTimeout(&g.wg, turnShutdownTimeout)
		for _, eng := range allEngines {
			eng.Shutdown()
		}
		if g.tools != nil {
			g.tools.Close()
		}
		g.bus.Close()
		if g.store != nil {
			_ = g.store.Close()
		}
		logx.Gateway().Infof("gateway closed")
	})
}

func waitWithTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

func (g *Gateway) hasConfiguredAgentLocked(agentID string) bool {
	if agentID == "" || g.catalog == nil {
		return false
	}
	_, ok := g.catalog.Agents[agentID]
	return ok
}

// agentModelReadyLocked 检查目标 Agent 所引用的模型预设是否已配置有效核心参数（非空且非占位 APIKey）。
func (g *Gateway) agentModelReadyLocked(agentID string) bool {
	if agentID == "" || g.catalog == nil {
		return false
	}
	ag, ok := g.catalog.Agents[agentID]
	if !ok {
		return false
	}
	m, ok := g.catalog.Models[ag.modelPreset()]
	return ok && IsCoreModelConfigured(m)
}

func (g *Gateway) hasConfiguredAgent(agentID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hasConfiguredAgentLocked(agentID)
}

func (g *Gateway) getOrCreateAgentSlotLocked(agentID string) *agentSlot {
	if slot := g.agents[agentID]; slot != nil {
		return slot
	}
	slot := &agentSlot{}
	g.agents[agentID] = slot
	return slot
}

func (g *Gateway) activeEngineLocked(agentID string) Engine {
	if slot := g.agents[agentID]; slot != nil {
		return slot.eng
	}
	return nil
}

// triggerStartLocked 在持有 g.mu 时返回就绪实例或拉起/复用惰性启动；调用方须持 g.mu。
func (g *Gateway) triggerStartLocked(agentID string, notifyOnErr bool) (Engine, *agentSlot, chan struct{}, error) {
	if g.closing {
		return nil, nil, nil, fmt.Errorf("gateway is closing")
	}
	if slot := g.agents[agentID]; slot != nil {
		if slot.eng != nil {
			return slot.eng, slot, nil, nil
		}
		if slot.starting != nil {
			return nil, slot, slot.starting, nil
		}
	}
	if !g.hasConfiguredAgentLocked(agentID) {
		return nil, nil, nil, engine.ErrEngineNotReady
	}
	cfg := g.catalog
	startGen := g.catalogGen
	slot := g.getOrCreateAgentSlotLocked(agentID)
	done := make(chan struct{})
	slot.starting = done
	slot.startErr = nil
	g.wg.Add(1)
	go g.startAgentAsync(agentID, slot, done, cfg, startGen, notifyOnErr)
	return nil, slot, done, nil
}

// ensureAgent 按 agentID 惰性启动（或复用已启动/进行中的）Engine 实例。
func (g *Gateway) ensureAgent(ctx context.Context, agentID string) (Engine, error) {
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return nil, fmt.Errorf("gateway is closing")
	}
	if eng := g.activeEngineLocked(agentID); eng != nil {
		g.mu.Unlock()
		return eng, nil
	}
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	eng, slot, done, err := g.triggerStartLocked(agentID, false)
	g.mu.Unlock()
	if err != nil || eng != nil {
		return eng, err
	}
	select {
	case <-done:
		g.mu.Lock()
		resEng, resErr := slot.eng, slot.startErr
		g.mu.Unlock()
		return resEng, resErr
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *Gateway) startAgentAsync(agentID string, slot *agentSlot, done chan struct{}, cfg *GatewayConfig, startGen uint64, notifyOnErr bool) {
	defer g.wg.Done()

	var eng Engine
	var info engine.RuntimeInfo
	var notices []engine.Notice
	var startErr error
	var staleAcquire bool

	engCfg, err := cfg.ResolveAgentConfig(agentID, g.store.Options())
	if err != nil {
		startErr = err
	} else {
		var leased toolsets.AgentTools
		if g.tools != nil {
			leased, err = g.tools.Acquire(startGen, agentID, engCfg.WorkDir, engCfg.OutputDir, cfg.ResolveAgentMCPs(agentID))
			if err != nil {
				if errors.Is(err, toolsets.ErrStaleGeneration) || errors.Is(err, toolsets.ErrPoolClosed) {
					staleAcquire = true
				} else {
					startErr = fmt.Errorf("acquire tools for agent %q: %w", agentID, err)
				}
			}
		}
		if startErr == nil && !staleAcquire {
			eng = g.newEngine(agentID, leased)
			if eng == nil {
				startErr = fmt.Errorf("engine factory returned nil for agent %q", agentID)
			} else {
				eng.SetSink(g.hub.agentSink(agentID))
				info, notices, err = eng.Start(g.closeCtx, engCfg)
				if err != nil {
					eng.SetSink(nil)
					eng.Shutdown()
					eng = nil
					startErr = fmt.Errorf("start agent %q: %w", agentID, err)
				}
			}
		}
	}

	var discard Engine
	var batch eventBatch
	g.mu.Lock()
	if staleAcquire {
		slot.startErr = fmt.Errorf("agent %q not available", agentID)
		slot.starting = nil
		if g.agents[agentID] == slot && !g.hasConfiguredAgentLocked(agentID) {
			delete(g.agents, agentID)
		}
	} else if startErr != nil {
		slot.startErr = startErr
		slot.startFailed = true
		slot.starting = nil
		if g.agents[agentID] == slot {
			if !g.hasConfiguredAgentLocked(agentID) {
				delete(g.agents, agentID)
			} else if notifyOnErr && !g.closing {
				n := engine.Notice{
					Kind:   engine.NoticeWarning,
					Code:   api.NoticeCodeAgentStartFailed,
					Params: map[string]string{api.NoticeParamAgentID: agentID, "err": startErr.Error()},
				}
				g.applyGlobalNoticeLocked(n)
				an := toAPINotice(g.globalNotice.current)
				batch.add(g.enqueueEventLocked(api.GatewayEvent{Type: api.EventNotice, Notice: &an}))
			}
		}
	} else if g.closing || g.agents[agentID] != slot || !g.hasConfiguredAgentLocked(agentID) {
		slot.startErr = fmt.Errorf("agent %q not available", agentID)
		slot.starting = nil
		if g.agents[agentID] == slot && !g.hasConfiguredAgentLocked(agentID) {
			delete(g.agents, agentID)
		}
		discard = eng
	} else {
		slot.eng = eng
		slot.info = info
		slot.startFailed = false
		slot.starting = nil
		batch.add(g.enqueueEventLocked(api.GatewayEvent{Type: api.EventCatalog}))
		for _, n := range notices {
			g.applyGlobalNoticeLocked(n)
			an := toAPINotice(g.globalNotice.current)
			batch.add(g.enqueueEventLocked(api.GatewayEvent{Type: api.EventNotice, Notice: &an}))
		}
	}
	close(done)
	g.mu.Unlock()

	if startErr != nil {
		logx.Gateway().Warnf("lazy start agent failed: agent=%s err=%v", agentID, startErr)
	} else if !staleAcquire && discard == nil {
		logx.Gateway().Infof("lazy start agent ready: agent=%s model=%s mcp=%d skills=%d",
			agentID, info.Model, info.MCP, info.Skills)
	}

	batch.dispatch()

	if discard != nil {
		discard.SetSink(nil)
		discard.Shutdown()
	}
}

func (g *Gateway) isClosing() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closing
}

// engineFor 返回指定 Agent 的引擎实例（不存在返回 nil）。
func (g *Gateway) engineFor(agentID string) Engine {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.activeEngineLocked(agentID)
}

func (g *Gateway) room(key api.SessionKey) *sessionRoom {
	return g.roomNormalized(key.Normalize())
}

func (g *Gateway) roomNormalized(key api.SessionKey) *sessionRoom {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rooms[key]
}

// newRoomLocked 建房间并继承全局通知，保证首屏启动通知在房间建立后仍可见。调用方须持 g.mu。
func (g *Gateway) newRoomLocked(key api.SessionKey) *sessionRoom {
	room := newSessionRoom()
	if g.globalNotice.current.Kind != engine.NoticeNone {
		room.notice = g.globalNotice
	}
	g.rooms[key] = room
	return room
}

func (g *Gateway) getOrCreateRoom(key api.SessionKey) *sessionRoom {
	g.mu.Lock()
	defer g.mu.Unlock()
	if room := g.rooms[key]; room != nil {
		return room
	}
	return g.newRoomLocked(key)
}

func (g *Gateway) applyGlobalNoticeLocked(n engine.Notice) {
	g.globalNotice.apply(n)
}

func fromAPINotice(n api.Notice) engine.Notice {
	return engine.Notice{
		Kind:   n.Kind,
		Code:   n.Code,
		Params: maps.Clone(n.Params),
		SetAt:  n.SetAt,
	}
}

// PublishNotice 允许外围宿主组件（如适配器配置存储）通过网关全局通知槽位与事件总线广播通知。
func (g *Gateway) PublishNotice(n api.Notice) {
	g.setGlobalNotice(fromAPINotice(n))
}

// setGlobalNotice 写入进程级通知槽位（无会话归属的启动/配置通知）。
func (g *Gateway) setGlobalNotice(n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	g.mu.Lock()
	g.applyGlobalNoticeLocked(n)
	applied := toAPINotice(g.globalNotice.current)
	dispatch := g.enqueueEventLocked(api.GatewayEvent{
		Type:   api.EventNotice,
		Notice: &applied,
	})
	g.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
}

// noticeForKey 把通知投递到目标房间（调用方须已归一化 key）；无会话键时落全局槽位。
func (g *Gateway) noticeForKey(key api.SessionKey, n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	if key.SessionID == "" {
		g.setGlobalNotice(n)
		return
	}
	room := g.getOrCreateRoom(key)
	room.mu.Lock()
	room.applyNoticeLocked(n)
	applied := toAPINotice(room.notice.current)
	dispatch := g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventNotice,
		SessionKey: key,
		Notice:     &applied,
	})
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
}
