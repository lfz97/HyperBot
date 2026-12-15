package gateway

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"

	"github.com/google/uuid"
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

	catalog        *GatewayConfig
	agents         map[string]Engine
	agentInfos     map[string]engine.RuntimeInfo
	agentGen       map[string]uint64
	starting       map[string]*agentStartFlight
	startFailed    map[string]string
	retired        []retiredEngine
	defaultAgentID string

	rooms map[SessionKey]*sessionRoom

	bootState    string
	startupOK    bool
	fatal        *Fatal
	globalNotice engine.Notice

	wg        sync.WaitGroup
	closeOnce sync.Once
}

var _ Engine = (*engine.Engine)(nil)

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
		agents:          make(map[string]Engine),
		agentInfos:      make(map[string]engine.RuntimeInfo),
		agentGen:        make(map[string]uint64),
		starting:        make(map[string]*agentStartFlight),
		startFailed:     make(map[string]string),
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

// Init 经 ConfigStore.Bootstrap 完成配置加载、目录扫描与默认 main 补齐：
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

// loadAgents 只登记有效 Agent 清单与默认目标并初始化可观测性，不在启动期预拉起 Engine 实例；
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
	for id := range cfg.Agents {
		g.agentGen[id]++
	}
	g.startFailed = make(map[string]string)
	g.defaultAgentID = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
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
		for _, eng := range g.agents {
			if eng != nil {
				allEngines = append(allEngines, eng)
			}
		}
		for _, r := range g.retired {
			if r.eng != nil {
				allEngines = append(allEngines, r.eng)
			}
		}
		g.retired = nil
		for key, room := range g.rooms {
			agentEng := g.agents[key.AgentID]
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

// startAgentFlightLocked 在持有 g.mu 时查表或拉起单飞惰性启动；仅当已就绪或正在启动时返回对应引用。
func (g *Gateway) startAgentFlightLocked(agentID string, notifyOnErr bool) (Engine, *agentStartFlight, error) {
	if g.closing {
		return nil, nil, fmt.Errorf("gateway is closing")
	}
	if eng := g.agents[agentID]; eng != nil {
		return eng, nil, nil
	}
	if fl := g.starting[agentID]; fl != nil {
		return nil, fl, nil
	}
	if !g.hasConfiguredAgentLocked(agentID) {
		return nil, nil, engine.ErrEngineNotReady
	}
	cfg := g.catalog.Clone()
	gen := g.agentGen[agentID]
	fl := &agentStartFlight{done: make(chan struct{})}
	g.starting[agentID] = fl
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
	if eng := g.agents[agentID]; eng != nil {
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
			if !g.closing && g.agentGen[agentID] != gen && g.hasConfiguredAgentLocked(agentID) {
				cfg = g.catalog.Clone()
				gen = g.agentGen[agentID]
				g.mu.Unlock()
				continue
			}
			g.mu.Unlock()
			finalErr = fmt.Errorf("start agent %q: %w", agentID, err)
			break
		}

		g.mu.Lock()
		if g.closing {
			delete(g.starting, agentID)
			fl.err = fmt.Errorf("gateway is closing")
			close(fl.done)
			g.mu.Unlock()
			eng.SetSink(nil)
			eng.Shutdown()
			return
		}
		if g.agentGen[agentID] != gen {
			if !g.hasConfiguredAgentLocked(agentID) {
				delete(g.starting, agentID)
				fl.err = fmt.Errorf("agent %q not found", agentID)
				close(fl.done)
				g.mu.Unlock()
				eng.SetSink(nil)
				eng.Shutdown()
				return
			}
			cfg = g.catalog.Clone()
			gen = g.agentGen[agentID]
			g.mu.Unlock()
			eng.SetSink(nil)
			eng.Shutdown()
			eng = nil
			continue
		}
		g.agents[agentID] = eng
		g.agentInfos[agentID] = info
		delete(g.startFailed, agentID)
		delete(g.starting, agentID)
		for _, n := range notices {
			g.applyGlobalNoticeLocked(n)
		}
		fl.eng = eng
		close(fl.done)
		g.mu.Unlock()
		return
	}

	g.mu.Lock()
	delete(g.starting, agentID)
	if !g.closing && g.agentGen[agentID] == gen && g.hasConfiguredAgentLocked(agentID) {
		g.startFailed[agentID] = finalErr.Error()
		if notifyOnErr {
			g.applyGlobalNoticeLocked(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "agent_start_failed",
				Params: map[string]string{"id": agentID, "err": finalErr.Error()},
			})
		}
	}
	fl.err = finalErr
	close(fl.done)
	g.mu.Unlock()
}

func (g *Gateway) normalizeKey(key SessionKey) SessionKey {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.normalizeKeyLocked(key)
}

// normalizeKeyLocked 只补默认值，不持有任何前端焦点态：寻址键由客户端显式给出。
func (g *Gateway) normalizeKeyLocked(key SessionKey) SessionKey {
	key.AgentID = strings.TrimSpace(key.AgentID)
	key.UserID = strings.TrimSpace(key.UserID)
	key.SessionID = strings.TrimSpace(key.SessionID)
	if key.AgentID == "" {
		key.AgentID = g.defaultAgentID
	}
	return key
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
	return g.agents[agentID]
}

func (g *Gateway) room(key SessionKey) *sessionRoom {
	key = g.normalizeKey(key)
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
	g.mu.Lock()
	defer g.mu.Unlock()
	key = g.normalizeKeyLocked(key)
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

// --- 配置更新与显式 /reload（按 Agent 粒度隔离驱逐，在途轮次优雅退役） ---

// updateCatalogLocked 用新配置替换目录快照；被移除、显式传入 evictIDs 或 evictAll=true 命中的运行中引擎
// 转入退役队列等待各自在途轮次结束后关闭，其余未受影响的 Agent 保持原样运行。调用方须持 reloadMu。
func (g *Gateway) updateCatalogLocked(cfg *GatewayConfig, evictIDs []string, evictAll bool) error {
	if cfg == nil {
		return fmt.Errorf("gateway config is nil")
	}
	if g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}

	evict := make(map[string]bool, len(evictIDs))
	for _, id := range evictIDs {
		if id = strings.TrimSpace(id); id != "" {
			evict[id] = true
		}
	}

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}

	bumped := make(map[string]bool)
	bump := func(id string) {
		if id == "" || bumped[id] {
			return
		}
		bumped[id] = true
		g.agentGen[id]++
		delete(g.startFailed, id)
		delete(g.agentInfos, id)
	}

	var replaced []retiredEngine
	retiredSet := make(map[Engine]bool)
	for id, eng := range g.agents {
		_, stillValid := cfg.Agents[id]
		if !stillValid || evictAll || evict[id] {
			delete(g.agents, id)
			bump(id)
			if eng != nil && !retiredSet[eng] {
				retiredSet[eng] = true
				replaced = append(replaced, retiredEngine{eng: eng, agentID: id})
			}
		}
	}
	for id := range evict {
		bump(id)
	}
	if evictAll {
		if g.catalog != nil {
			for id := range g.catalog.Agents {
				bump(id)
			}
		}
		for id := range cfg.Agents {
			bump(id)
		}
		g.startFailed = make(map[string]string)
	} else {
		for id := range g.starting {
			if _, stillValid := cfg.Agents[id]; !stillValid {
				bump(id)
			}
		}
		for id := range g.startFailed {
			if _, stillValid := cfg.Agents[id]; !stillValid {
				delete(g.startFailed, id)
			}
		}
		for id := range g.agentInfos {
			if _, stillValid := cfg.Agents[id]; !stillValid {
				delete(g.agentInfos, id)
			}
		}
	}

	g.catalog = cfg.Clone()
	g.defaultAgentID = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
	g.retired = append(g.retired, replaced...)
	toShutdown := g.takeIdleRetiredLocked()
	g.mu.Unlock()

	shutdownEngines(toShutdown)
	return nil
}

// takeIdleRetiredLocked 按具体 Engine 实例指针与会话操作状态判定退役回收：即使同 agentID 已切到新实例上运行，
// 旧实例只要自己的全部在途 turn 与 sessionOp 结束就会被立刻释放。调用方须持 g.mu，Shutdown 在锁外执行。
func (g *Gateway) takeIdleRetiredLocked() []Engine {
	if len(g.retired) == 0 {
		return nil
	}
	busyEngines := make(map[Engine]bool)
	busyOpAgentIDs := make(map[string]bool)
	for key, room := range g.rooms {
		room.mu.Lock()
		activeEng := room.activeEng
		busyOp := room.sessionOp
		room.mu.Unlock()
		if activeEng != nil {
			busyEngines[activeEng] = true
		}
		if busyOp {
			busyOpAgentIDs[key.AgentID] = true
			if cur := g.agents[key.AgentID]; cur != nil {
				busyEngines[cur] = true
			}
		}
	}
	var ready []Engine
	kept := g.retired[:0]
	for _, r := range g.retired {
		if r.eng == nil {
			continue
		}
		if busyEngines[r.eng] || busyOpAgentIDs[r.agentID] {
			kept = append(kept, r)
			continue
		}
		ready = append(ready, r.eng)
	}
	g.retired = kept
	return ready
}

// reapRetired 在锁外关闭已空闲的退役实例（每轮 Submit/sessionOp 收尾与配置重载后调用）。
func (g *Gateway) reapRetired() {
	g.mu.Lock()
	ready := g.takeIdleRetiredLocked()
	g.mu.Unlock()
	shutdownEngines(ready)
}

var errReloadAgentNotFound = errors.New("reload target agent not found")

// Reload 显式重读磁盘上的 gateway.json 与 agents/ 目录：
// agentID 为空时重载全局配置并驱逐全部 Agent（按需重新惰性启动）；
// agentID 非空时只驱逐该目标 Agent，其余在跑 Agent 保持不变。
func (g *Gateway) Reload(agentID string) error {
	if g == nil || g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}
	agentID = strings.TrimSpace(agentID)

	g.mu.Lock()
	closing := g.closing
	state := g.bootState
	g.mu.Unlock()
	if closing {
		return fmt.Errorf("gateway is closing")
	}
	if state != BootReady {
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		return fmt.Errorf("engine is not ready for reload (state=%q)", state)
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	var accept func(*GatewayConfig) error
	if agentID != "" {
		accept = func(cfg *GatewayConfig) error {
			if _, inNew := cfg.Agents[agentID]; inNew {
				return nil
			}
			if !g.hasConfiguredAgent(agentID) {
				return errReloadAgentNotFound
			}
			return nil
		}
	}

	cfg, err := g.store.reloadFromDisk(accept)
	if err != nil {
		if errors.Is(err, errReloadAgentNotFound) {
			g.setGlobalNotice(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "agent_unknown",
				Params: map[string]string{"id": agentID},
			})
			return fmt.Errorf("agent %q not found", agentID)
		}
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "config_reload_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}

	var evictIDs []string
	evictAll := true
	_, inNew := cfg.Agents[agentID]
	if agentID != "" {
		evictIDs = []string{agentID}
		evictAll = false
	}

	if err := g.updateCatalogLocked(cfg, evictIDs, evictAll); err != nil {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "config_reload_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}

	if warnings := g.store.Warnings(); len(warnings) > 0 {
		g.setGlobalNotice(agentIgnoredNotice(warnings))
	} else if agentID != "" && inNew {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   "agent_reloaded",
			Params: map[string]string{"id": agentID},
		})
	} else {
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: "config_reloaded"})
	}
	return nil
}

// --- 多 Agent / 多会话并发控制 ---

// Submit 向指定 (AgentID, UserID, SessionID) 会话提交输入并异步启动一轮运行。
// 同一会话同时只允许一个在途运行；不同会话与不同 Agent 可完全并发。
func (g *Gateway) Submit(key SessionKey, line string) (string, bool) {
	if strings.TrimSpace(line) == "" {
		return "", false
	}

	g.mu.Lock()
	key = g.normalizeKeyLocked(key)
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || g.closing {
		g.mu.Unlock()
		return "", false
	}
	if !g.hasConfiguredAgentLocked(key.AgentID) {
		g.mu.Unlock()
		return "", false
	}
	eng := g.agents[key.AgentID]
	room := g.rooms[key]
	if room == nil {
		room = g.newRoomLocked(key)
	}
	room.mu.Lock()
	if room.activeReqID != "" || room.sessionOp {
		room.mu.Unlock()
		g.mu.Unlock()
		return "", false
	}
	reqID := uuid.NewString()
	turnCtx, turnCancel := context.WithCancel(context.Background())
	room.activeReqID = reqID
	room.activeCancel = turnCancel
	room.activeEng = eng
	room.appendRecordLocked(engine.Record{Type: engine.RecUser, Text: line}, g.nextVersion())
	room.requestTodoDismissLocked()
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	go func() {
		defer g.wg.Done()
		defer turnCancel()

		latest, err := g.ensureAgent(turnCtx, key.AgentID)
		if err != nil {
			room.mu.Lock()
			if room.activeReqID == reqID {
				room.activeReqID = ""
				room.activeCancel = nil
				room.activeEng = nil
			}
			if errors.Is(err, context.Canceled) || turnCtx.Err() != nil {
				room.applyNoticeLocked(engine.Notice{
					Kind:  engine.NoticeCancelled,
					SetAt: time.Now(),
				})
				room.mu.Unlock()
				g.reapRetired()
				return
			}
			errText := err.Error()
			if errors.Is(err, engine.ErrEngineNotReady) {
				errText = fmt.Sprintf("agent %q was removed during config reload", key.AgentID)
			}
			room.appendRecordLocked(engine.Record{
				Type: engine.RecError,
				Text: errText,
			}, g.nextVersion())
			room.mu.Unlock()
			g.reapRetired()
			return
		}
		if latest != eng {
			eng = latest
			room.mu.Lock()
			if room.activeReqID == reqID {
				room.activeEng = eng
			}
			room.mu.Unlock()
			g.reapRetired()
		}

		outcome := eng.RunTurn(turnCtx, engine.TurnRequest{
			UserID:    key.UserID,
			SessionID: key.SessionID,
			RequestID: reqID,
			Prompt:    line,
		})

		room.mu.Lock()
		if room.activeReqID == reqID {
			room.activeReqID = ""
			room.activeCancel = nil
			room.activeEng = nil
		}
		if outcome == engine.TurnOutcomeCancelled {
			room.applyNoticeLocked(engine.Notice{
				Kind:  engine.NoticeCancelled,
				SetAt: time.Now(),
			})
		}
		room.mu.Unlock()
		// 本轮结束后回收已空闲的退役实例（结构性重建留下的旧 Engine）
		g.reapRetired()
	}()

	return reqID, true
}

// InterruptKey 中断指定会话键的在途运行，空闲时返回 false。
func (g *Gateway) InterruptKey(key SessionKey) bool {
	if strings.TrimSpace(key.UserID) == "" || strings.TrimSpace(key.SessionID) == "" {
		return false
	}
	g.mu.Lock()
	key = g.normalizeKeyLocked(key)
	room := g.rooms[key]
	agentEng := g.agents[key.AgentID]
	if room == nil {
		g.mu.Unlock()
		return false
	}
	room.mu.Lock()
	reqID := room.activeReqID
	cancel := room.activeCancel
	eng := room.activeEng
	if eng == nil {
		eng = agentEng
	}
	room.mu.Unlock()
	g.mu.Unlock()

	if reqID == "" {
		return false
	}
	if cancel != nil {
		cancel()
	}
	if eng != nil {
		eng.Cancel(reqID)
	}
	return true
}

// ListSessionsFor 查询指定 Agent 与用户的历史会话列表；workspaceFilter 非空时按工作目录过滤。
func (g *Gateway) ListSessionsFor(ctx context.Context, agentID, userID, workspaceFilter string) ([]engine.SessionMeta, error) {
	key := g.normalizeKey(SessionKey{AgentID: agentID, UserID: userID})
	if key.UserID == "" {
		return nil, fmt.Errorf("user id is required")
	}
	eng, err := g.ensureAgent(ctx, key.AgentID)
	if err != nil {
		return nil, err
	}
	metas, err := eng.ListSessions(ctx, key.UserID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(workspaceFilter) == "" {
		return metas, nil
	}
	filtered := make([]engine.SessionMeta, 0, len(metas))
	for _, m := range metas {
		if workspaceMatches(m.Workspace, workspaceFilter) {
			filtered = append(filtered, m)
		}
	}
	return filtered, nil
}

// --- 客户端寻址入口（EngineView 适配） ---
// Gateway 不持有前端焦点：每个方法都由调用方显式给出 (agentID, userID, sessionID)。

// keyOf 把裸字符串寻址参数收敛成会话键。
func keyOf(agentID, userID, sessionID string) SessionKey {
	return SessionKey{AgentID: agentID, UserID: userID, SessionID: sessionID}
}

// beginSessionOp 原子占用目标房间的会话变更槽位（/new、/clear、/goal、/resume、/config），
// 防止与在途 turn 或另一次会话变更并发改写房间状态。互斥粒度是单个房间，跨会话互不阻塞。
func (g *Gateway) beginSessionOp(key SessionKey) (*sessionRoom, SessionKey, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closing {
		return nil, SessionKey{}, false
	}
	key = g.normalizeKeyLocked(key)
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || !g.hasConfiguredAgentLocked(key.AgentID) {
		return nil, key, false
	}
	room := g.rooms[key]
	if room == nil {
		room = g.newRoomLocked(key)
	}
	room.mu.Lock()
	busy := room.activeReqID != "" || room.sessionOp
	if !busy {
		room.sessionOp = true
	}
	room.mu.Unlock()
	if busy {
		return nil, key, false
	}
	g.wg.Add(1)
	return room, key, true
}

func (g *Gateway) endSessionOp(room *sessionRoom) {
	if room != nil {
		room.mu.Lock()
		room.sessionOp = false
		room.mu.Unlock()
	}
	g.reapRetired()
	g.wg.Done()
}

// SubmitInput 在目标会话空闲时提交用户输入并异步启动一轮对话。
func (g *Gateway) SubmitInput(agentID, userID, sessionID, line string) bool {
	_, ok := g.Submit(keyOf(agentID, userID, sessionID), line)
	return ok
}

// Interrupt 取消目标会话的在途运行，空闲时返回 false。
func (g *Gateway) Interrupt(agentID, userID, sessionID string) bool {
	return g.InterruptKey(keyOf(agentID, userID, sessionID))
}

// NewSession 为客户端生成的新会话 ID 建房间，留下 /new 记录与通知。
func (g *Gateway) NewSession(agentID, userID, sessionID string) bool {
	if strings.TrimSpace(userID) == "" {
		return false
	}
	room, key, ok := g.beginSessionOp(keyOf(agentID, userID, sessionID))
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: "busy_new"})
		return false
	}
	defer g.endSessionOp(room)

	room.mu.Lock()
	room.clearRecordsLocked(g.nextVersion())
	room.appendRecordLocked(engine.Record{Type: engine.RecSlash, Cmd: "new"}, g.nextVersion())
	room.applyNoticeLocked(engine.Notice{Kind: engine.NoticeNewConversation, SetAt: time.Now()})
	room.mu.Unlock()
	return true
}

// CheckoutSession 在 /resume 时从持久化存储加载历史并水合到目标房间；
// 运行中的房间会被拒绝以防覆盖流式记录。日常切换 Agent 只在客户端换键，不经过此方法。
func (g *Gateway) CheckoutSession(agentID, userID, sessionID string) error {
	key := g.normalizeKey(keyOf(agentID, userID, sessionID))
	if key.UserID == "" {
		return fmt.Errorf("user id is required")
	}
	if key.SessionID == "" {
		return fmt.Errorf("session id is required")
	}
	if !g.hasConfiguredAgent(key.AgentID) {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "agent_unknown",
			Params: map[string]string{"id": key.AgentID},
		})
		return fmt.Errorf("agent %q not found", key.AgentID)
	}
	room, key, ok := g.beginSessionOp(key)
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: "busy_resume"})
		return fmt.Errorf("conversation in progress")
	}
	defer g.endSessionOp(room)

	eng, err := g.ensureAgent(context.Background(), key.AgentID)
	if err != nil {
		room.appendRecord(engine.Record{
			Type: engine.RecError,
			Text: "failed to restore session: " + err.Error(),
		}, g.nextVersion())
		return err
	}
	snap, err := eng.LoadSession(context.Background(), key.UserID, key.SessionID)
	if err != nil {
		room.appendRecord(engine.Record{
			Type: engine.RecError,
			Text: "failed to restore session: " + err.Error(),
		}, g.nextVersion())
		return err
	}
	room.hydrate(snap.Records, snap.Todos, g.nextVersion())
	room.applyNotice(engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   "resumed",
		Params: map[string]string{"id": shortID(key.SessionID)},
		SetAt:  time.Now(),
	})
	return nil
}

// ClearRecords 在目标会话空闲时清空其屏幕消息记录并发送清屏通知。
func (g *Gateway) ClearRecords(agentID, userID, sessionID string) bool {
	if strings.TrimSpace(userID) == "" {
		return false
	}
	room, key, ok := g.beginSessionOp(keyOf(agentID, userID, sessionID))
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: "busy_clear"})
		return false
	}
	defer g.endSessionOp(room)

	room.mu.Lock()
	room.clearRecordsLocked(g.nextVersion())
	room.applyNoticeLocked(engine.Notice{Kind: engine.NoticeClear, SetAt: time.Now()})
	room.mu.Unlock()
	return true
}

// StartGoal 在目标会话空闲时为其设置活动目标。
func (g *Gateway) StartGoal(agentID, userID, sessionID, objective string) error {
	objective = strings.TrimSpace(objective)
	if objective == "" {
		g.noticeForKey(keyOf(agentID, userID, sessionID), engine.Notice{Kind: engine.NoticeWarning, Code: "goal_usage"})
		return fmt.Errorf("goal objective is required")
	}
	key := g.normalizeKey(keyOf(agentID, userID, sessionID))
	if key.UserID == "" {
		return fmt.Errorf("user id is required")
	}
	if key.SessionID == "" {
		return fmt.Errorf("session id is required")
	}
	if !g.hasConfiguredAgent(key.AgentID) {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		return engine.ErrEngineNotReady
	}
	room, key, ok := g.beginSessionOp(key)
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: "busy_goal"})
		return fmt.Errorf("agent is running")
	}
	defer g.endSessionOp(room)

	eng, err := g.ensureAgent(context.Background(), key.AgentID)
	if err != nil {
		if errors.Is(err, engine.ErrEngineNotReady) {
			g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		} else {
			g.noticeForKey(key, engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "goal_failed",
				Params: map[string]string{"err": err.Error()},
			})
		}
		return err
	}
	if err := eng.StartGoal(context.Background(), key.UserID, key.SessionID, objective); err != nil {
		if errors.Is(err, engine.ErrEngineNotReady) {
			g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		} else {
			g.noticeForKey(key, engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "goal_failed",
				Params: map[string]string{"err": err.Error()},
			})
		}
		return err
	}
	g.noticeForKey(key, engine.Notice{Kind: engine.NoticeSuccess, Code: "goal_started"})
	return nil
}

func (g *Gateway) currentWorkDir(agentID string) string {
	if g == nil {
		return ""
	}
	if g.store != nil {
		if wd := strings.TrimSpace(g.store.Options().WorkDir); wd != "" {
			return wd
		}
	}
	g.mu.Lock()
	cwd := strings.TrimSpace(g.agentInfos[agentID].CWD)
	g.mu.Unlock()
	return cwd
}

// UpdateConfig 统一处理首次配置与运行期 /config 配置更新；首次启动失败直接返回错误以支持重试，
// 运行期更新按模型变更影响面驱逐受影响 Agent 并在下次使用时按需重建（在途轮次优雅退役，不中断执行，也不重建会话历史）。
func (g *Gateway) UpdateConfig(agentID string, vals map[string]string) error {
	if g.store == nil {
		return engine.ErrEngineNotReady
	}
	g.mu.Lock()
	state := g.bootState
	if strings.TrimSpace(agentID) == "" {
		agentID = g.defaultAgentID
	}
	g.mu.Unlock()

	switch state {
	case BootConfigNeeded:
		cfg, err := g.store.saveModelFields(agentID, vals)
		if err != nil {
			return err
		}
		notices := append([]engine.Notice(nil), g.initialNotices...)
		if warnings := g.store.Warnings(); len(warnings) > 0 {
			notices = append(notices, agentIgnoredNotice(warnings))
		}
		return g.loadAgents(cfg, notices)

	case BootReady:
		g.reloadMu.Lock()
		defer g.reloadMu.Unlock()

		g.mu.Lock()
		oldCfg := g.catalog.Clone()
		g.mu.Unlock()

		cfg, err := g.store.saveModelFields(agentID, vals)
		if err != nil {
			return err
		}
		evictIDs, evictAll := diffModelAffectedAgents(oldCfg, cfg)
		if err := g.updateCatalogLocked(cfg, evictIDs, evictAll); err != nil {
			return err
		}
		if warnings := g.store.Warnings(); len(warnings) > 0 {
			g.setGlobalNotice(agentIgnoredNotice(warnings))
		} else {
			g.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: "config_updated"})
		}
		return nil

	default:
		return fmt.Errorf("engine is not ready for config update (state=%q)", state)
	}
}

// CreateAgent 按名称派生合法 ID、校验并在 agents/<id>/agent.json 原子落盘后更新网关目录（永不覆盖已存在文件）。
func (g *Gateway) CreateAgent(name string) (string, error) {
	if g == nil || g.store == nil {
		return "", engine.ErrEngineNotReady
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("agent name is required")
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return "", fmt.Errorf("gateway is closing")
	}
	state := g.bootState
	catalog := g.catalog.Clone()
	g.mu.Unlock()

	if state != BootReady || catalog == nil {
		return "", fmt.Errorf("engine is not ready to create agent (state=%q)", state)
	}

	preset := defaultModelPresetFor(catalog.Models)
	id := deriveAgentID(name)
	updated, err := g.store.CreateAgent(id, AgentConfig{Name: name, Model: preset}, "", "")
	if err != nil {
		return "", err
	}
	if err := g.updateCatalogLocked(updated, nil, false); err != nil {
		return "", fmt.Errorf("agent %q persisted but failed to register: %w", id, err)
	}
	return id, nil
}

func deriveAgentID(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == ' ' || r == '\t' || r == '.' || r == '/':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	id := strings.Trim(b.String(), "-_")
	if len(id) > 32 {
		id = strings.Trim(id[:32], "-_")
	}
	if !agentIDPattern.MatchString(id) {
		return "agent-" + uuid.NewString()[:8]
	}
	return id
}

func diffModelAffectedAgents(oldCfg, newCfg *GatewayConfig) ([]string, bool) {
	if oldCfg == nil || newCfg == nil {
		return nil, true
	}
	changedModels := make(map[string]bool)
	for name, newM := range newCfg.Models {
		oldM, ok := oldCfg.Models[name]
		if !ok || !reflect.DeepEqual(oldM, newM) {
			changedModels[name] = true
		}
	}
	for name := range oldCfg.Models {
		if _, ok := newCfg.Models[name]; !ok {
			changedModels[name] = true
		}
	}

	seen := make(map[string]bool)
	var affected []string
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			affected = append(affected, id)
		}
	}
	for id, newAg := range newCfg.Agents {
		oldAg, ok := oldCfg.Agents[id]
		if !ok || !reflect.DeepEqual(oldAg, newAg) || changedModels[oldAg.Model] || changedModels[newAg.Model] {
			add(id)
		}
	}
	for id := range oldCfg.Agents {
		if _, ok := newCfg.Agents[id]; !ok {
			add(id)
		}
	}
	return affected, false
}
