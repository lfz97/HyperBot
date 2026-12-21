package gateway

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
)

const turnShutdownTimeout = 2 * time.Second

// Options 描述构建 Gateway 所需的配置存储、多 Agent 引擎工厂与进程级初始化回调。
type Options struct {
	Store           *ConfigStore
	EngineFactory   EngineFactory
	InitialNotices  []engine.Notice
	OnObservability func(config.Observability) []engine.Notice
}

// Gateway 管理网关配置文件、多 Agent 引擎实例、多会话内存房间及并发控制。
// 锁序约束：reloadMu -> mu -> room.mu。绝不在持有 mu 或 room.mu 时调用 Engine 或触盘 I/O。
type Gateway struct {
	store           *ConfigStore
	factory         EngineFactory
	hub             *eventHub
	initialNotices  []engine.Notice
	onObservability func(config.Observability) []engine.Notice
	ver             atomic.Uint64

	closeCtx context.Context
	cancel   context.CancelFunc

	reloadMu sync.Mutex
	mu       sync.Mutex
	closing  bool

	catalog *GatewayConfig // 发布后只读的不可变目录快照，仅整指针替换
	agents  map[string]*agentSlot

	rooms map[api.SessionKey]*sessionRoom

	bootState    string
	globalNotice noticeSlot
	bus          *eventBus

	wg        sync.WaitGroup
	closeOnce sync.Once
}

var _ Engine = (*engine.Engine)(nil)

// agentSlot 持有单个 Agent 的运行实例、元信息与惰性启动状态（受 Gateway.mu 保护）。
type agentSlot struct {
	eng         Engine
	info        engine.RuntimeInfo
	starting    chan struct{} // 惰性 Start 进行中非 nil，结束后关闭唤醒等待方
	startErr    error
	startFailed bool // 抑制 StartupInfo 每 30ms 轮询失败重入
}

// newEngine 为每个主 Agent 注入宿主工具与通用出站发送工具及内置运维技能，再经工厂构造实例。
func (g *Gateway) newEngine(agentID string) Engine {
	tools := append(g.hostTools(agentID), g.outboundTools(agentID)...)
	return g.factory(agentID, EngineOptions{
		HostTools:     tools,
		BuiltinSkills: hostBuiltinSkills,
		ToolFilter:    g.outboundToolFilter(agentID),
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
			)
		}
	}
	closeCtx, cancel := context.WithCancel(context.Background())
	g := &Gateway{
		store:           opts.Store,
		factory:         factory,
		initialNotices:  append([]engine.Notice(nil), opts.InitialNotices...),
		onObservability: opts.OnObservability,
		closeCtx:        closeCtx,
		cancel:          cancel,
		agents:          make(map[string]*agentSlot),
		rooms:           make(map[api.SessionKey]*sessionRoom),
		bootState:       api.BootBooting,
		globalNotice:    noticeSlot{current: engine.Notice{Kind: engine.NoticeNone}},
		bus:             newEventBus(),
	}
	g.hub = newEventHub(g)
	return g
}

func (g *Gateway) publishEvent(ev api.GatewayEvent) {
	if g.bus != nil {
		g.bus.Publish(ev)
	}
}

// HasAgent 判断指定 Agent 是否已在当前目录配置中注册。
func (g *Gateway) HasAgent(agentID string) bool {
	return g.hasConfiguredAgent(strings.TrimSpace(agentID))
}

// SubscribeEvents 注册统一网关事件监听器，返回幂等注销函数。
func (g *Gateway) SubscribeEvents(handler func(context.Context, api.GatewayEvent)) func() {
	return g.bus.SubscribeEvents(handler)
}

// SubscribeStream 订阅网关实时事件流（供 SSE 等长连接消费），返回只读通道与幂等注销函数。
func (g *Gateway) SubscribeStream(buf int) (<-chan api.GatewayEvent, func()) {
	return g.bus.SubscribeStream(buf)
}

// RegisterOutboundHandler 注册渠道无关的出站消息处理器（如 IM Adapter），返回幂等注销函数。
func (g *Gateway) RegisterOutboundHandler(handler api.OutboundHandler) func() {
	return g.bus.RegisterOutboundHandler(handler)
}

// CanDeliver 判断当前是否已注册能够向指定会话投递的出站适配器。
func (g *Gateway) CanDeliver(key api.SessionKey) bool {
	return g.bus.CanDeliver(key)
}

// SessionSnapshot 原子返回指定会话房间的水合只读快照。
func (g *Gateway) SessionSnapshot(key api.SessionKey) api.SessionSnapshot {
	key = key.Normalize()
	g.mu.Lock()
	room := g.rooms[key]
	global := toAPINotice(g.globalNotice.current)
	g.mu.Unlock()
	if room == nil {
		return api.SessionSnapshot{
			Notice:       global,
			GlobalNotice: global,
		}
	}
	room.mu.Lock()
	snap := api.SessionSnapshot{
		Version:      room.version,
		Records:      slices.Clone(room.records),
		RunState:     api.RunState{Running: room.activeReqID != ""},
		Notice:       toAPINotice(room.notice.current),
		GlobalNotice: global,
		Todos:        room.todosSnapshotLocked(),
		Queued:       slices.Clone(room.queued),
	}
	room.mu.Unlock()
	if global.SetAt.After(snap.Notice.SetAt) {
		snap.Notice = global
	}
	return snap
}

func (g *Gateway) nextVersion() uint64 {
	return g.ver.Add(1)
}

// Init 经 ConfigStore.Bootstrap 完成配置加载与目录扫描：
// 缺失或核心模型参数未配时置 BootConfigNeeded 等待首启配置；就绪时登记有效 Agent 清单，Engine 实例按需惰性启动。
func (g *Gateway) Init() error {
	if g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}
	res, err := g.store.Bootstrap()
	if err != nil {
		return err
	}
	if res.NeedsConfig {
		g.mu.Lock()
		for _, n := range g.initialNotices {
			g.applyGlobalNoticeLocked(n)
		}
		g.bootState = api.BootConfigNeeded
		hasNotice := len(g.initialNotices) > 0
		notice := toAPINotice(g.globalNotice.current)
		g.mu.Unlock()
		if hasNotice {
			g.publishEvent(api.GatewayEvent{Type: api.EventNotice, Notice: &notice})
		}
		g.publishEvent(api.GatewayEvent{Type: api.EventCatalog})
		return nil
	}
	notices := append([]engine.Notice(nil), g.initialNotices...)
	if len(res.Warnings) > 0 {
		notices = append(notices, agentIgnoredNotice(res.Warnings))
	}
	return g.loadAgents(res.Config, notices)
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
// 真正使用或切换到某个 Agent 时再通过 ensureAgent 单飞惰性启动；无 Agent 时允许进入 Ready 由客户端引导创建。
func (g *Gateway) loadAgents(cfg *GatewayConfig, baseNotices []engine.Notice) error {
	notices := append([]engine.Notice(nil), baseNotices...)
	if g.onObservability != nil {
		notices = append(notices, g.onObservability(cfg.Observability)...)
	}

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	g.catalog = cfg.Clone()
	for _, slot := range g.agents {
		slot.startFailed = false
	}
	// 会话 ID 由客户端生成：启动通知先落全局槽位，客户端建房间时继承
	for _, n := range notices {
		g.applyGlobalNoticeLocked(n)
	}
	g.bootState = api.BootReady
	hasNotice := len(notices) > 0
	lastNotice := toAPINotice(g.globalNotice.current)
	g.mu.Unlock()
	if hasNotice {
		g.publishEvent(api.GatewayEvent{Type: api.EventNotice, Notice: &lastNotice})
	}
	g.publishEvent(api.GatewayEvent{Type: api.EventCatalog})
	return nil
}

// Close 幂等停机：摘除回调、取消全部在途运行并关闭所有 Agent 引擎。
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
				targets = append(targets, cancelTarget{
					eng:    eng,
					reqID:  room.activeReqID,
					cancel: room.activeCancel,
				})
			}
			room.mu.Unlock()
		}
		g.mu.Unlock()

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
		g.bus.Close()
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
	slot := g.getOrCreateAgentSlotLocked(agentID)
	done := make(chan struct{})
	slot.starting = done
	slot.startErr = nil
	g.wg.Add(1)
	go g.startAgentAsync(agentID, slot, done, cfg, notifyOnErr)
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

func (g *Gateway) startAgentAsync(agentID string, slot *agentSlot, done chan struct{}, cfg *GatewayConfig, notifyOnErr bool) {
	defer g.wg.Done()

	var eng Engine
	var info engine.RuntimeInfo
	var notices []engine.Notice
	var startErr error

	engCfg, err := cfg.ResolveAgentConfig(agentID, g.store.Options())
	if err != nil {
		startErr = err
	} else {
		eng = g.newEngine(agentID)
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

	var discard Engine
	var publishNotices []api.Notice
	var publishCatalog bool
	g.mu.Lock()
	if startErr != nil {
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
					Params: map[string]string{"id": agentID, "err": startErr.Error()},
				}
				g.applyGlobalNoticeLocked(n)
				publishNotices = append(publishNotices, toAPINotice(g.globalNotice.current))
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
		publishCatalog = true
		for _, n := range notices {
			g.applyGlobalNoticeLocked(n)
			publishNotices = append(publishNotices, toAPINotice(g.globalNotice.current))
		}
	}
	close(done)
	g.mu.Unlock()

	if publishCatalog {
		g.publishEvent(api.GatewayEvent{Type: api.EventCatalog})
	}
	for i := range publishNotices {
		n := publishNotices[i]
		g.publishEvent(api.GatewayEvent{Type: api.EventNotice, Notice: &n})
	}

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
	room := newSessionRoom(g.nextVersion())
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

// setGlobalNotice 写入进程级通知槽位（无会话归属的启动/配置通知）。
func (g *Gateway) setGlobalNotice(n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	g.mu.Lock()
	g.applyGlobalNoticeLocked(n)
	applied := toAPINotice(g.globalNotice.current)
	g.mu.Unlock()
	g.publishEvent(api.GatewayEvent{
		Type:   api.EventNotice,
		Notice: &applied,
	})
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
	room.mu.Unlock()
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventNotice,
		SessionKey: key,
		Notice:     &applied,
	})
}
