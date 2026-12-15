package gateway

import (
	"context"
	"errors"
	"fmt"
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

// Gateway 管理网关配置文件、多 Agent 引擎实例、多会话内存房间、并发控制及事件广播。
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
	catalogGen     uint64
	agents         map[string]Engine
	agentInfos     map[string]engine.RuntimeInfo
	agentSigs      map[string]string
	starting       map[string]*agentStartFlight
	startFailed    map[string]string
	retired        []retiredEngine
	defaultAgentID string
	needsAgentPick bool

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

// structuralSignature 标识必须重建实例才能生效的字段：会话库/记忆库与工作目录都在 Start 时绑定，原地 ApplyConfig 不会切换它们。
func structuralSignature(cfg *config.Config) string {
	return fmt.Sprintf("%s|%s|%s", cfg.AgentID, cfg.Workspace, cfg.DataDir)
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
		agentSigs:       make(map[string]string),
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

// Subscribe 注册实时事件监听器（含流式/定稿记录、待办快照、通知与轮次终态）。
func (g *Gateway) Subscribe(fn EventHandler) func() {
	if g == nil || g.hub == nil {
		return func() {}
	}
	return g.hub.Subscribe(fn)
}

// Init 检查 gateway.json 与 agents/ 目录：缺失或核心模型参数未配时进入配置等待态；
// 模型已就绪但未发现任何 Agent 时自动生成默认 main 包并写盘；登记全部合法 Agent 清单后就绪，Engine 实例按需惰性启动。
func (g *Gateway) Init() error {
	if g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}
	exists, err := g.store.Exists()
	if err != nil {
		return err
	}
	if !exists {
		g.mu.Lock()
		for _, n := range g.initialNotices {
			g.applyGlobalNoticeLocked(n)
		}
		g.bootState = BootConfigNeeded
		g.mu.Unlock()
		return nil
	}

	rawCfg, err := LoadGatewayConfigRaw(g.store.Options().ConfigPath)
	if err != nil {
		return err
	}
	checkCfg := rawCfg.Clone()
	if agents, _ := scanAgentsDir(g.store.configDir(), checkCfg.Models, nil); len(agents) > 0 {
		checkCfg.Agents = agents
		checkCfg.DefaultAgent = resolveDefaultAgentID(checkCfg.DefaultAgent, agents)
	}
	if !HasValidCoreModelConfig(checkCfg) {
		// 保留磁盘上已填的部分字段（如 model / baseurl）供 /config 表单预填
		g.store.CachePartial(checkCfg)
		g.mu.Lock()
		for _, n := range g.initialNotices {
			g.applyGlobalNoticeLocked(n)
		}
		g.bootState = BootConfigNeeded
		g.mu.Unlock()
		return nil
	}
	if err := rawCfg.Validate(); err != nil {
		return fmt.Errorf("invalid gateway config: %w", err)
	}

	cfg, warnings, hadAgents, err := g.store.LoadAndEnsureAgents(rawCfg)
	if err != nil {
		return err
	}
	notices := append([]engine.Notice(nil), g.initialNotices...)
	if len(warnings) > 0 {
		notices = append(notices, agentIgnoredNotice(warnings))
	}
	return g.loadAgents(cfg, notices, hadAgents)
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
// 真正使用或切换到某个 Agent 时再通过 ensureAgent 单飞惰性启动。
func (g *Gateway) loadAgents(cfg *GatewayConfig, baseNotices []engine.Notice, needsAgentPick bool) error {
	if cfg == nil {
		return fmt.Errorf("gateway config is nil")
	}
	if len(cfg.Agents) == 0 {
		return fmt.Errorf("no valid agents configured")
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
	g.catalogGen++
	g.startFailed = make(map[string]string)
	g.defaultAgentID = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
	g.needsAgentPick = needsAgentPick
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

// AgentIDs 返回当前已注册的 Agent ID 列表（字典序，含尚未惰性启动的 Agent）。
func (g *Gateway) AgentIDs() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.catalog == nil {
		return nil
	}
	return sortedAgentIDs(g.catalog.Agents)
}

// DefaultAgentID 返回当前配置的默认 Agent ID。
func (g *Gateway) DefaultAgentID() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.defaultAgentID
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
	gen := g.catalogGen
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
	var sig string
	var finalErr error

	storeOpts := g.store.Options()
	for {
		engCfg, err := cfg.ResolveAgentConfig(agentID, storeOpts)
		if err != nil {
			finalErr = err
			break
		}
		nextSig := structuralSignature(engCfg)
		if eng == nil {
			eng = g.newEngine(agentID)
			if eng == nil {
				finalErr = fmt.Errorf("engine factory returned nil for agent %q", agentID)
				break
			}
			eng.SetSink(g.hub.agentSink(agentID))
			var startNotices []engine.Notice
			info, startNotices, err = eng.Start(g.closeCtx, engCfg)
			if err != nil {
				eng.SetSink(nil)
				eng.Shutdown()
				eng = nil
				finalErr = fmt.Errorf("start agent %q: %w", agentID, err)
				break
			}
			sig = nextSig
			notices = startNotices
		} else if sig == nextSig {
			info, err = eng.ApplyConfig(g.closeCtx, engCfg)
			if err != nil {
				eng.SetSink(nil)
				eng.Shutdown()
				eng = nil
				finalErr = fmt.Errorf("apply config for agent %q: %w", agentID, err)
				break
			}
		} else {
			eng.SetSink(nil)
			eng.Shutdown()
			eng = nil
			sig = ""
			notices = nil
			continue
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
		if g.catalogGen != gen {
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
			gen = g.catalogGen
			g.mu.Unlock()
			continue
		}
		g.agents[agentID] = eng
		g.agentInfos[agentID] = info
		g.agentSigs[agentID] = sig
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

	if eng != nil {
		eng.SetSink(nil)
		eng.Shutdown()
	}
	g.mu.Lock()
	delete(g.starting, agentID)
	if !g.closing && g.catalogGen == gen && g.hasConfiguredAgentLocked(agentID) {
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
	room := newSessionRoom(key, g.nextVersion())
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
	if strings.TrimSpace(key.SessionID) == "" {
		g.setGlobalNotice(n)
		return
	}
	g.emitSessionNotice(key, n)
}

func (g *Gateway) emitSessionNotice(key SessionKey, n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	g.getOrCreateRoom(key).applyNotice(n)
	if g.hub != nil {
		cp := n
		g.hub.publish(Event{
			Kind:   EventNotice,
			Key:    key,
			Notice: &cp,
		})
	}
}

// --- 配置热应用与磁盘变更重载 ---

// ApplyGatewayConfig 将新网关配置快照应用至网关目录清单与已启动 Agent，按需淘汰失效或结构变更的实例。
func (g *Gateway) ApplyGatewayConfig(ctx context.Context, cfg *GatewayConfig) error {
	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()
	return g.applyGatewayConfigLocked(ctx, cfg)
}

func (g *Gateway) applyGatewayConfigLocked(ctx context.Context, cfg *GatewayConfig) error {
	if cfg == nil {
		return fmt.Errorf("gateway config is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	curEngines := make(map[string]Engine, len(g.agents))
	curSigs := make(map[string]string, len(g.agents))
	for id, eng := range g.agents {
		curEngines[id] = eng
		curSigs[id] = g.agentSigs[id]
	}
	g.mu.Unlock()

	storeOpts := g.store.Options()
	curIDs := make([]string, 0, len(curEngines))
	for id := range curEngines {
		curIDs = append(curIDs, id)
	}
	sort.Strings(curIDs)

	nextEngines := make(map[string]Engine, len(curIDs))
	nextInfos := make(map[string]engine.RuntimeInfo, len(curIDs))
	nextSigs := make(map[string]string, len(curIDs))
	newlyStarted := make([]Engine, 0)
	var replaced []retiredEngine
	retiredSet := make(map[Engine]bool)

	for _, id := range curIDs {
		existing := curEngines[id]
		if existing == nil {
			continue
		}
		if _, stillValid := cfg.Agents[id]; !stillValid {
			replaced = append(replaced, retiredEngine{eng: existing, agentID: id})
			retiredSet[existing] = true
			continue
		}
		engCfg, err := cfg.ResolveAgentConfig(id, storeOpts)
		if err != nil {
			shutdownEngines(newlyStarted)
			return err
		}
		sig := structuralSignature(engCfg)
		// 结构签名未变才走轻量热应用；变了必须重建实例（会话库/记忆库/工作目录在 Start 绑定）
		if curSigs[id] == sig {
			info, err := existing.ApplyConfig(ctx, engCfg)
			if err != nil {
				shutdownEngines(newlyStarted)
				return fmt.Errorf("apply config for agent %q: %w", id, err)
			}
			nextEngines[id] = existing
			nextInfos[id] = info
			nextSigs[id] = sig
			continue
		}
		eng := g.newEngine(id)
		if eng == nil {
			shutdownEngines(newlyStarted)
			return fmt.Errorf("engine factory returned nil for agent %q", id)
		}
		eng.SetSink(g.hub.agentSink(id))
		info, _, err := eng.Start(ctx, engCfg)
		if err != nil {
			eng.SetSink(nil)
			eng.Shutdown()
			shutdownEngines(newlyStarted)
			return fmt.Errorf("start new agent %q: %w", id, err)
		}
		newlyStarted = append(newlyStarted, eng)
		nextEngines[id] = eng
		nextInfos[id] = info
		nextSigs[id] = sig
		replaced = append(replaced, retiredEngine{eng: existing, agentID: id})
		retiredSet[existing] = true
	}

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		shutdownEngines(newlyStarted)
		return fmt.Errorf("gateway is closing")
	}
	// 清扫热重载并发窗口内刚完成惰性启动、但不在新快照里的旧实例，避免泄露
	for oldID, oldEng := range g.agents {
		if oldEng == nil || nextEngines[oldID] == oldEng || retiredSet[oldEng] {
			continue
		}
		replaced = append(replaced, retiredEngine{eng: oldEng, agentID: oldID})
	}
	g.catalog = cfg.Clone()
	g.catalogGen++
	g.startFailed = make(map[string]string)
	g.agents = nextEngines
	g.agentInfos = nextInfos
	g.agentSigs = nextSigs
	g.defaultAgentID = resolveDefaultAgentID(cfg.DefaultAgent, cfg.Agents)
	g.retired = append(g.retired, replaced...)
	toShutdown := g.takeIdleRetiredLocked()
	g.mu.Unlock()

	shutdownEngines(toShutdown)
	return nil
}

// takeIdleRetiredLocked 按具体 Engine 实例指针判定退役回收：即使同 agentID 已切到新实例上运行，
// 旧实例只要自己的全部在途 turn 结束就会被立刻释放。调用方须持 g.mu，Shutdown 在锁外执行。
func (g *Gateway) takeIdleRetiredLocked() []Engine {
	if len(g.retired) == 0 {
		return nil
	}
	busyEngines := make(map[Engine]bool)
	for key, room := range g.rooms {
		room.mu.Lock()
		activeEng := room.activeEng
		busyOp := room.sessionOp
		room.mu.Unlock()
		if activeEng != nil {
			busyEngines[activeEng] = true
		}
		if busyOp {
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
		if busyEngines[r.eng] {
			kept = append(kept, r)
			continue
		}
		ready = append(ready, r.eng)
	}
	g.retired = kept
	return ready
}

// reapRetired 在锁外关闭已空闲的退役实例（每轮 Submit 收尾与配置热应用后调用）。
func (g *Gateway) reapRetired() {
	g.mu.Lock()
	ready := g.takeIdleRetiredLocked()
	g.mu.Unlock()
	shutdownEngines(ready)
}

func (g *Gateway) maybeReloadDiskConfig(ctx context.Context, key SessionKey) {
	if g.store == nil {
		return
	}
	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	cfg, changed, err := g.store.ReloadIfChanged()
	if !changed {
		return
	}
	if err != nil {
		g.emitSessionNotice(key, engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "config_reload_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return
	}
	if err := g.applyGatewayConfigLocked(ctx, cfg); err != nil {
		g.emitSessionNotice(key, engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "config_reload_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return
	}
	if warnings := g.store.Warnings(); len(warnings) > 0 {
		g.emitSessionNotice(key, agentIgnoredNotice(warnings))
	}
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

		if turnCtx.Err() == nil {
			g.maybeReloadDiskConfig(turnCtx, key)
		}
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
				g.hub.emitTurnDone(key, reqID, engine.TurnOutcomeCancelled)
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
			g.hub.emitTurnDone(key, reqID, engine.TurnOutcomeFailed)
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
		g.hub.emitTurnDone(key, reqID, outcome)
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

// StartGoalFor 在目标房间空闲时为任意 (AgentID, UserID, SessionID) 设置活动目标。
func (g *Gateway) StartGoalFor(key SessionKey, objective string) error {
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return fmt.Errorf("goal objective is required")
	}

	g.mu.Lock()
	key = g.normalizeKeyLocked(key)
	if key.UserID == "" {
		g.mu.Unlock()
		return fmt.Errorf("user id is required")
	}
	if key.SessionID == "" {
		g.mu.Unlock()
		return fmt.Errorf("session id is required")
	}
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	if !g.hasConfiguredAgentLocked(key.AgentID) {
		g.mu.Unlock()
		return engine.ErrEngineNotReady
	}
	room := g.rooms[key]
	if room == nil {
		room = g.newRoomLocked(key)
	}
	room.mu.Lock()
	if room.activeReqID != "" || room.sessionOp {
		room.mu.Unlock()
		g.mu.Unlock()
		return fmt.Errorf("agent is running")
	}
	room.sessionOp = true
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	defer func() {
		room.mu.Lock()
		room.sessionOp = false
		room.mu.Unlock()
		g.wg.Done()
	}()

	eng, err := g.ensureAgent(context.Background(), key.AgentID)
	if err != nil {
		return err
	}
	return eng.StartGoal(context.Background(), key.UserID, key.SessionID, objective)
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

// LoadSessionFor 加载指定 (AgentID, UserID, SessionID) 的会话历史快照。
func (g *Gateway) LoadSessionFor(ctx context.Context, key SessionKey) (*engine.SessionSnapshot, error) {
	key = g.normalizeKey(key)
	if key.UserID == "" {
		return nil, fmt.Errorf("user id is required")
	}
	if key.SessionID == "" {
		return nil, fmt.Errorf("session id is required")
	}
	eng, err := g.ensureAgent(ctx, key.AgentID)
	if err != nil {
		return nil, err
	}
	return eng.LoadSession(ctx, key.UserID, key.SessionID)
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
// 运行期更新经 ApplyGatewayConfig 热生效（与磁盘重载同路径，对在途 turn 安全，不重建会话历史）。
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
		cfg, hadAgents, err := g.store.saveModelFields(agentID, vals)
		if err != nil {
			return err
		}
		notices := append([]engine.Notice(nil), g.initialNotices...)
		if warnings := g.store.Warnings(); len(warnings) > 0 {
			notices = append(notices, agentIgnoredNotice(warnings))
		}
		return g.loadAgents(cfg, notices, hadAgents)

	case BootReady:
		g.reloadMu.Lock()
		defer g.reloadMu.Unlock()

		cfg, _, err := g.store.saveModelFields(agentID, vals)
		if err != nil {
			return err
		}
		if err := g.applyGatewayConfigLocked(context.Background(), cfg); err != nil {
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
