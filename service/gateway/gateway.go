package gateway

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

	catalog *GatewayConfig
	agents  map[string]*agentSlot
	retired []retiredEngine

	rooms map[SessionKey]*sessionRoom

	bootState    string
	startupOK    bool
	fatal        *Fatal
	globalNotice engine.Notice

	wg        sync.WaitGroup
	closeOnce sync.Once
}

var _ Engine = (*engine.Engine)(nil)

// agentSlot 持有单个 Agent 的运行实例、元信息与惰性启动状态（受 Gateway.mu 保护）。
type agentSlot struct {
	eng         Engine
	info        engine.RuntimeInfo
	gen         uint64
	starting    *agentStartFlight
	startFailed string
}

// retiredEngine 是已被替换或移除、但可能仍有在途 turn 的旧实例，等该 Agent 全部房间空闲后回收。
type retiredEngine struct {
	eng     Engine
	agentID string
}

// agentStartFlight 表示单个 Agent 正在进行中的惰性启动调用，供同 Agent 并发请求共享等待结果。
type agentStartFlight struct {
	done chan struct{}
	eng  Engine
	err  error
}

// newEngine 为每个主 Agent 注入宿主工具与内置运维技能，再经工厂构造实例。
func (g *Gateway) newEngine(agentID string) Engine {
	return g.factory(agentID, EngineOptions{
		HostTools:     g.hostTools(agentID),
		BuiltinSkills: hostBuiltinSkills,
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
		rooms:           make(map[SessionKey]*sessionRoom),
		bootState:       BootBooting,
		globalNotice:    engine.Notice{Kind: engine.NoticeNone},
	}
	g.hub = newEventHub(g)
	return g
}

func (g *Gateway) nextVersion() uint64 {
	return g.ver.Add(1)
}

// Init 经 ConfigStore.Bootstrap 完成配置加载与目录扫描：
// 缺失或核心模型参数未配时置 BootConfigNeeded 等待 /config；就绪时登记有效 Agent 清单，Engine 实例按需惰性启动。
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
		g.bootState = BootConfigNeeded
		g.mu.Unlock()
		return nil
	}
	notices := append([]engine.Notice(nil), g.initialNotices...)
	if len(res.Warnings) > 0 {
		notices = append(notices, agentIgnoredNotice(res.Warnings))
	}
	return g.loadAgents(res.Config, notices)
}

func sortedAgentIDs(items map[string]AgentConfig) []string {
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func shutdownEngines(engines []Engine) {
	for _, eng := range engines {
		if eng == nil {
			continue
		}
		eng.SetSink(nil)
		eng.Shutdown()
	}
}

// loadAgents 只登记有效 Agent 清单并初始化可观测性，不在启动期预拉起 Engine 实例；
// 真正使用或切换到某个 Agent 时再通过 ensureAgent 单飞惰性启动；无 Agent 时允许进入 Ready 由客户端引导创建。
func (g *Gateway) loadAgents(cfg *GatewayConfig, baseNotices []engine.Notice) error {
	if cfg == nil {
		return fmt.Errorf("gateway config is nil")
	}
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
		if slot == nil {
			continue
		}
		slot.gen++
		slot.startFailed = ""
	}
	// 会话 ID 由客户端生成：启动通知先落全局槽位，客户端建房间时继承
	for _, n := range notices {
		g.applyGlobalNoticeLocked(n)
	}
	g.startupOK = true
	g.bootState = BootReady
	g.mu.Unlock()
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
			if slot != nil && slot.eng != nil {
				allEngines = append(allEngines, slot.eng)
			}
		}
		for _, r := range g.retired {
			if r.eng != nil {
				allEngines = append(allEngines, r.eng)
			}
		}
		g.retired = nil
		for key, room := range g.rooms {
			agentEng := g.activeEngineLocked(key.AgentID)
			room.mu.Lock()
			if room.activeReqID != "" {
				eng := room.activeEng
				if eng == nil {
					eng = agentEng
				}
				targets = append(targets, cancelTarget{
					eng:    eng,
					reqID:  room.activeReqID,
					cancel: room.activeCancel,
				})
			}
			room.mu.Unlock()
		}
		g.mu.Unlock()

		if g.hub != nil {
			g.hub.close()
		}
		if cancel != nil {
			cancel()
		}
		for _, eng := range allEngines {
			eng.SetSink(nil)
		}
		for _, target := range targets {
			if target.cancel != nil {
				target.cancel()
			}
			if target.eng != nil && target.reqID != "" {
				target.eng.Cancel(target.reqID)
			}
		}

		waitWithTimeout(&g.wg, turnShutdownTimeout)
		for _, eng := range allEngines {
			eng.Shutdown()
		}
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
	if g.agents == nil {
		g.agents = make(map[string]*agentSlot)
	}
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

func (g *Gateway) pruneAgentSlotLocked(agentID string) {
	slot := g.agents[agentID]
	if slot != nil && slot.eng == nil && slot.starting == nil && !g.hasConfiguredAgentLocked(agentID) {
		delete(g.agents, agentID)
	}
}

// startAgentFlightLocked 在持有 g.mu 时查表或拉起单飞惰性启动；仅当已就绪或正在启动时返回对应引用。
func (g *Gateway) startAgentFlightLocked(agentID string, notifyOnErr bool) (Engine, *agentStartFlight, error) {
	if g.closing {
		return nil, nil, fmt.Errorf("gateway is closing")
	}
	if slot := g.agents[agentID]; slot != nil {
		if slot.eng != nil {
			return slot.eng, nil, nil
		}
		if slot.starting != nil {
			return nil, slot.starting, nil
		}
	}
	if !g.hasConfiguredAgentLocked(agentID) {
		return nil, nil, engine.ErrEngineNotReady
	}
	cfg := g.catalog.Clone()
	slot := g.getOrCreateAgentSlotLocked(agentID)
	gen := slot.gen
	fl := &agentStartFlight{done: make(chan struct{})}
	slot.starting = fl
	g.wg.Add(1)
	go g.runStartFlight(agentID, fl, cfg, gen, notifyOnErr)
	return nil, fl, nil
}

// ensureAgent 按 agentID 单飞惰性启动（或复用已启动/进行中的）Engine 实例。
func (g *Gateway) ensureAgent(ctx context.Context, agentID string) (Engine, error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
	eng, fl, err := g.startAgentFlightLocked(agentID, false)
	g.mu.Unlock()
	if err != nil || eng != nil {
		return eng, err
	}
	select {
	case <-fl.done:
		return fl.eng, fl.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *Gateway) runStartFlight(agentID string, fl *agentStartFlight, cfg *GatewayConfig, gen uint64, notifyOnErr bool) {
	defer g.wg.Done()

	var eng Engine
	var info engine.RuntimeInfo
	var notices []engine.Notice
	var finalErr error

	storeOpts := g.store.Options()
	for {
		engCfg, err := cfg.ResolveAgentConfig(agentID, storeOpts)
		if err != nil {
			finalErr = err
			break
		}
		eng = g.newEngine(agentID)
		if eng == nil {
			finalErr = fmt.Errorf("engine factory returned nil for agent %q", agentID)
			break
		}
		eng.SetSink(g.hub.agentSink(agentID))
		info, notices, err = eng.Start(g.closeCtx, engCfg)
		if err != nil {
			eng.SetSink(nil)
			eng.Shutdown()
			eng = nil
			g.mu.Lock()
			slot := g.agents[agentID]
			if !g.closing && slot != nil && slot.gen != gen && g.hasConfiguredAgentLocked(agentID) {
				cfg = g.catalog.Clone()
				gen = slot.gen
				g.mu.Unlock()
				continue
			}
			g.mu.Unlock()
			finalErr = fmt.Errorf("start agent %q: %w", agentID, err)
			break
		}

		g.mu.Lock()
		if g.closing {
			if slot := g.agents[agentID]; slot != nil && slot.starting == fl {
				slot.starting = nil
			}
			fl.err = fmt.Errorf("gateway is closing")
			close(fl.done)
			g.mu.Unlock()
			eng.SetSink(nil)
			eng.Shutdown()
			return
		}
		slot := g.agents[agentID]
		if slot == nil || slot.gen != gen {
			if !g.hasConfiguredAgentLocked(agentID) {
				if slot != nil && slot.starting == fl {
					slot.starting = nil
				}
				g.pruneAgentSlotLocked(agentID)
				fl.err = fmt.Errorf("agent %q not found", agentID)
				close(fl.done)
				g.mu.Unlock()
				eng.SetSink(nil)
				eng.Shutdown()
				return
			}
			cfg = g.catalog.Clone()
			gen = g.getOrCreateAgentSlotLocked(agentID).gen
			g.mu.Unlock()
			eng.SetSink(nil)
			eng.Shutdown()
			eng = nil
			continue
		}
		slot.eng = eng
		slot.info = info
		slot.startFailed = ""
		if slot.starting == fl {
			slot.starting = nil
		}
		for _, n := range notices {
			g.applyGlobalNoticeLocked(n)
		}
		fl.eng = eng
		close(fl.done)
		g.mu.Unlock()
		return
	}

	g.mu.Lock()
	slot := g.agents[agentID]
	if slot != nil && slot.starting == fl {
		slot.starting = nil
	}
	if !g.closing && slot != nil && slot.gen == gen && g.hasConfiguredAgentLocked(agentID) {
		slot.startFailed = finalErr.Error()
		if notifyOnErr {
			g.applyGlobalNoticeLocked(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "agent_start_failed",
				Params: map[string]string{"id": agentID, "err": finalErr.Error()},
			})
		}
	}
	g.pruneAgentSlotLocked(agentID)
	fl.err = finalErr
	close(fl.done)
	g.mu.Unlock()
}

func (g *Gateway) normalizeKey(key SessionKey) SessionKey {
	return normalizeSessionKey(key)
}

func normalizeSessionKey(key SessionKey) SessionKey {
	key.AgentID = strings.TrimSpace(key.AgentID)
	key.UserID = strings.TrimSpace(key.UserID)
	key.SessionID = strings.TrimSpace(key.SessionID)
	return key
}

// keyOf 把裸字符串寻址参数收敛成会话键。
func keyOf(agentID, userID, sessionID string) SessionKey {
	return SessionKey{AgentID: agentID, UserID: userID, SessionID: sessionID}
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

func (g *Gateway) room(key SessionKey) *sessionRoom {
	key = normalizeSessionKey(key)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rooms[key]
}

// newRoomLocked 建房间并继承全局通知，保证首屏启动通知在房间建立后仍可见。调用方须持 g.mu。
func (g *Gateway) newRoomLocked(key SessionKey) *sessionRoom {
	room := newSessionRoom(g.nextVersion())
	if g.globalNotice.Kind != engine.NoticeNone {
		room.notice = g.globalNotice
	}
	g.rooms[key] = room
	return room
}

func (g *Gateway) getOrCreateRoom(key SessionKey) *sessionRoom {
	key = normalizeSessionKey(key)
	g.mu.Lock()
	defer g.mu.Unlock()
	if room := g.rooms[key]; room != nil {
		return room
	}
	return g.newRoomLocked(key)
}

func (g *Gateway) applyGlobalNoticeLocked(n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	if n.Kind == engine.NoticeNone && n.Source != "" {
		if g.globalNotice.Source == n.Source {
			g.globalNotice = engine.Notice{Kind: engine.NoticeNone, SetAt: n.SetAt}
		}
		return
	}
	g.globalNotice = n
}

// setGlobalNotice 写入进程级通知槽位（无会话归属的启动/配置通知）。
func (g *Gateway) setGlobalNotice(n engine.Notice) {
	g.mu.Lock()
	g.applyGlobalNoticeLocked(n)
	g.mu.Unlock()
}

// noticeForKey 把通知投递到目标房间；无会话键时落全局槽位。
func (g *Gateway) noticeForKey(key SessionKey, n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	if strings.TrimSpace(key.SessionID) == "" {
		g.setGlobalNotice(n)
		return
	}
	g.getOrCreateRoom(key).applyNotice(n)
}
