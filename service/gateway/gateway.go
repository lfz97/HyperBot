package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/engine"

	"github.com/google/uuid"
)

const turnShutdownTimeout = 2 * time.Second

// Gateway 管理多会话内存房间、并发输入控制、前端展示格式化，并经内部 eventHub 接入 EngineSink 回调。
// 依赖严格单向：Gateway -> Engine；TUI 经 EngineView 接口消费 Gateway。
type Gateway struct {
	eng Engine
	hub *eventHub
	ver atomic.Uint64

	mu        sync.Mutex
	closing   bool
	activeSID string
	switching bool
	rooms     map[string]*sessionRoom

	bootState    string
	startupInfo  StartupInfo
	startupOK    bool
	fatal        *Fatal
	globalNotice engine.Notice

	wg        sync.WaitGroup
	closeOnce sync.Once
}

var _ Engine = (*engine.Engine)(nil)

// New 构造 Gateway 并向 Engine 注册内部 eventHub 以接收事件与快照回调。
func New(eng Engine) *Gateway {
	g := &Gateway{
		eng:          eng,
		rooms:        make(map[string]*sessionRoom),
		bootState:    BootBooting,
		globalNotice: engine.Notice{Kind: engine.NoticeNone},
	}
	g.hub = newEventHub(g)
	if eng != nil {
		eng.SetSink(g.hub)
	}
	return g
}

func (g *Gateway) nextVersion() uint64 {
	return g.ver.Add(1)
}

// Init 检查引擎环境与配置文件，按需进入首次配置等待态或直接启动运行时并建立初始会话房间。
func (g *Gateway) Init() error {
	if g.eng == nil {
		return engine.ErrEngineNotReady
	}
	hasConfig, prepNotices, err := g.eng.Prepare()
	if err != nil {
		return err
	}
	if !hasConfig {
		g.mu.Lock()
		for _, n := range prepNotices {
			g.applyGlobalNoticeLocked(n)
		}
		g.bootState = BootConfigNeeded
		g.mu.Unlock()
		return nil
	}

	info, startNotices, err := g.eng.Start()
	if err != nil {
		return err
	}
	notices := make([]engine.Notice, 0, len(prepNotices)+len(startNotices))
	notices = append(notices, prepNotices...)
	notices = append(notices, startNotices...)
	g.enterReadyState(info, notices)
	return nil
}

func (g *Gateway) enterReadyState(info engine.RuntimeInfo, notices []engine.Notice) {
	sid := uuid.New().String()
	room := newSessionRoom(sid, g.nextVersion())
	for _, n := range notices {
		room.applyNoticeLocked(n)
	}
	g.mu.Lock()
	g.rooms[sid] = room
	g.activeSID = sid
	g.startupInfo = formatStartupInfo(info, sid)
	g.startupOK = true
	g.bootState = BootReady
	g.mu.Unlock()
}

// Close 幂等停机：摘除引擎回调、取消全部在途会话运行并等待相关协程退出。
func (g *Gateway) Close() {
	g.closeOnce.Do(func() {
		type cancelTarget struct {
			reqID  string
			cancel context.CancelFunc
		}
		var targets []cancelTarget

		g.mu.Lock()
		g.closing = true
		for _, room := range g.rooms {
			room.mu.Lock()
			if room.activeReqID != "" {
				targets = append(targets, cancelTarget{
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
		if g.eng != nil {
			g.eng.SetSink(nil)
		}
		for _, target := range targets {
			if target.cancel != nil {
				target.cancel()
			}
			if g.eng != nil && target.reqID != "" {
				g.eng.Cancel(target.reqID)
			}
		}

		waitWithTimeout(&g.wg, turnShutdownTimeout)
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

// ActiveSessionID 返回当前交互前端聚焦的会话 ID。
func (g *Gateway) ActiveSessionID() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.activeSID
}

func (g *Gateway) isClosing() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closing
}

func (g *Gateway) activeRoom() (*sessionRoom, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeSID == "" {
		return nil, ""
	}
	return g.rooms[g.activeSID], g.activeSID
}

func (g *Gateway) room(sessionID string) *sessionRoom {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rooms[sessionID]
}

func (g *Gateway) getOrCreateRoom(sessionID string) *sessionRoom {
	g.mu.Lock()
	defer g.mu.Unlock()
	if room := g.rooms[sessionID]; room != nil {
		return room
	}
	room := newSessionRoom(sessionID, g.nextVersion())
	g.rooms[sessionID] = room
	return room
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

func (g *Gateway) setActiveNotice(n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	g.mu.Lock()
	var room *sessionRoom
	if g.activeSID != "" {
		room = g.rooms[g.activeSID]
	}
	if room == nil {
		g.applyGlobalNoticeLocked(n)
		g.mu.Unlock()
		return
	}
	room.mu.Lock()
	g.mu.Unlock()
	room.applyNoticeLocked(n)
	room.mu.Unlock()
}

// --- 多会话并发控制与 TUI 操作入口 ---

// SubmitToSession 向指定会话提交用户输入并异步启动一轮运行。
// 同一会话同时只允许一个在途运行；不同会话可完全并发。
func (g *Gateway) SubmitToSession(sessionID, line string) (string, bool) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.TrimSpace(line) == "" || g.eng == nil {
		return "", false
	}

	g.mu.Lock()
	if g.closing || (g.switching && sessionID == g.activeSID) {
		g.mu.Unlock()
		return "", false
	}
	room := g.rooms[sessionID]
	if room == nil {
		room = newSessionRoom(sessionID, g.nextVersion())
		g.rooms[sessionID] = room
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
	room.appendRecordLocked(engine.Record{Type: engine.RecUser, Text: line}, g.nextVersion())
	room.requestTodoDismissLocked()
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	go func() {
		defer g.wg.Done()
		defer turnCancel()
		outcome := g.eng.RunTurn(turnCtx, engine.TurnRequest{
			SessionID: sessionID,
			RequestID: reqID,
			Prompt:    line,
		})
		room.mu.Lock()
		if room.activeReqID == reqID {
			room.activeReqID = ""
			room.activeCancel = nil
		}
		if outcome == engine.TurnOutcomeCancelled {
			room.applyNoticeLocked(engine.Notice{
				Kind:  engine.NoticeCancelled,
				SetAt: time.Now(),
			})
		}
		room.mu.Unlock()
	}()

	return reqID, true
}

// InterruptSession 中断指定会话的在途运行，空闲时返回 false。
func (g *Gateway) InterruptSession(sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	g.mu.Lock()
	room := g.rooms[sessionID]
	if room == nil {
		g.mu.Unlock()
		return false
	}
	room.mu.Lock()
	reqID := room.activeReqID
	cancel := room.activeCancel
	room.mu.Unlock()
	g.mu.Unlock()

	if reqID == "" {
		return false
	}
	if cancel != nil {
		cancel()
	}
	if g.eng != nil {
		g.eng.Cancel(reqID)
	}
	return true
}

// SubmitInput 在当前活跃会话空闲时提交用户输入并异步启动一轮对话。
func (g *Gateway) SubmitInput(line string) bool {
	sid := g.ActiveSessionID()
	if sid == "" {
		return false
	}
	_, ok := g.SubmitToSession(sid, line)
	return ok
}

// Interrupt 在当前活跃会话运行期取消本轮执行，空闲时返回 false。
func (g *Gateway) Interrupt() bool {
	return g.InterruptSession(g.ActiveSessionID())
}

// beginActiveSessionOp 原子占用活跃会话变更槽位（/new、/clear、/goal、/resume 切换），
// 防止与在途 turn 或另一次会话变更并发改写 activeSID 与房间状态。
func (g *Gateway) beginActiveSessionOp() (*sessionRoom, string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closing || g.switching {
		return nil, "", false
	}
	sid := g.activeSID
	var room *sessionRoom
	if sid != "" {
		room = g.rooms[sid]
		if room != nil {
			room.mu.Lock()
			busy := room.activeReqID != "" || room.sessionOp
			if !busy {
				room.sessionOp = true
			}
			room.mu.Unlock()
			if busy {
				return nil, "", false
			}
		}
	}
	g.switching = true
	g.wg.Add(1)
	return room, sid, true
}

func (g *Gateway) endActiveSessionOp(room *sessionRoom) {
	g.mu.Lock()
	if room != nil {
		room.mu.Lock()
		room.sessionOp = false
		room.mu.Unlock()
	}
	g.switching = false
	g.mu.Unlock()
	g.wg.Done()
}

// NewConversation 在空闲时切换到全新会话房间，留下 /new 记录与通知。
func (g *Gateway) NewConversation() bool {
	oldRoom, _, ok := g.beginActiveSessionOp()
	if !ok {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "busy_new"})
		return false
	}
	defer g.endActiveSessionOp(oldRoom)

	newSID := uuid.New().String()
	newRoom := newSessionRoom(newSID, g.nextVersion())
	newRoom.appendRecord(engine.Record{Type: engine.RecSlash, Cmd: "new"}, g.nextVersion())
	newRoom.applyNotice(engine.Notice{Kind: engine.NoticeNewConversation})

	g.mu.Lock()
	g.rooms[newSID] = newRoom
	g.activeSID = newSID
	g.mu.Unlock()
	return true
}

// ClearRecords 在空闲时清空当前活跃会话房间的屏幕消息记录并发送清屏通知。
func (g *Gateway) ClearRecords() bool {
	room, _, ok := g.beginActiveSessionOp()
	if !ok {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "busy_clear"})
		return false
	}
	defer g.endActiveSessionOp(room)

	if room != nil {
		room.mu.Lock()
		room.clearRecordsLocked(g.nextVersion())
		room.applyNoticeLocked(engine.Notice{Kind: engine.NoticeClear, SetAt: time.Now()})
		room.mu.Unlock()
	} else {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeClear, SetAt: time.Now()})
	}
	return true
}

// StartGoal 在空闲时为当前活跃会话设置活动目标。
func (g *Gateway) StartGoal(objective string) error {
	objective = strings.TrimSpace(objective)
	if objective == "" {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "goal_usage"})
		return fmt.Errorf("goal objective is required")
	}
	room, sid, ok := g.beginActiveSessionOp()
	if !ok {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "busy_goal"})
		return fmt.Errorf("agent is running")
	}
	defer g.endActiveSessionOp(room)

	if g.eng == nil || sid == "" {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		return engine.ErrEngineNotReady
	}
	if err := g.eng.StartGoal(context.Background(), sid, objective); err != nil {
		if errors.Is(err, engine.ErrEngineNotReady) {
			g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		} else {
			g.setActiveNotice(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "goal_failed",
				Params: map[string]string{"err": err.Error()},
			})
		}
		return err
	}
	g.setActiveNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: "goal_started"})
	return nil
}

// CheckoutSession 在空闲时加载目标会话快照并切换当前活跃会话。
func (g *Gateway) CheckoutSession(id string) error {
	oldRoom, _, ok := g.beginActiveSessionOp()
	if !ok {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "busy_resume"})
		return fmt.Errorf("conversation in progress")
	}
	defer g.endActiveSessionOp(oldRoom)

	if g.eng == nil {
		return engine.ErrEngineNotReady
	}
	snap, err := g.eng.LoadSession(context.Background(), id)
	if err != nil {
		if oldRoom != nil {
			oldRoom.appendRecord(engine.Record{
				Type: engine.RecError,
				Text: "failed to restore session: " + err.Error(),
			}, g.nextVersion())
		}
		return err
	}

	g.mu.Lock()
	target := g.rooms[id]
	if target == nil {
		target = newSessionRoom(id, g.nextVersion())
		g.rooms[id] = target
	}
	target.mu.Lock()
	if target != oldRoom && (target.activeReqID != "" || target.sessionOp) {
		target.mu.Unlock()
		g.mu.Unlock()
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "busy_resume"})
		return fmt.Errorf("conversation in progress")
	}
	target.hydrateLocked(snap.Records, snap.Todos, g.nextVersion())
	target.applyNoticeLocked(engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   "resumed",
		Params: map[string]string{"id": shortID(id)},
		SetAt:  time.Now(),
	})
	target.mu.Unlock()
	g.activeSID = id
	g.mu.Unlock()
	return nil
}

// UpdateConfig 统一处理首次配置与运行期 /config 配置更新；首次启动失败直接返回错误以支持重试，
// 运行期更新受活跃会话互斥保护并通过热重载生效（不重建会话历史）。
func (g *Gateway) UpdateConfig(vals map[string]string) error {
	g.mu.Lock()
	state := g.bootState
	g.mu.Unlock()

	switch state {
	case BootConfigNeeded:
		if g.eng == nil {
			return engine.ErrEngineNotReady
		}
		if err := g.eng.SaveConfig(vals); err != nil {
			return err
		}
		info, notices, err := g.eng.Start()
		if err != nil {
			if len(notices) > 0 {
				g.mu.Lock()
				for _, n := range notices {
					g.applyGlobalNoticeLocked(n)
				}
				g.mu.Unlock()
			}
			return err
		}
		g.enterReadyState(info, notices)
		return nil

	case BootReady:
		room, _, ok := g.beginActiveSessionOp()
		if !ok {
			g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "busy_config"})
			return fmt.Errorf("agent is running")
		}
		defer g.endActiveSessionOp(room)

		if g.eng == nil {
			return engine.ErrEngineNotReady
		}
		if err := g.eng.SaveConfig(vals); err != nil {
			return err
		}
		info, err := g.eng.RefreshConfig(context.Background())
		if err != nil {
			return err
		}
		g.mu.Lock()
		g.startupInfo = formatStartupInfo(info, g.activeSID)
		g.mu.Unlock()
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: "config_updated"})
		return nil

	default:
		return fmt.Errorf("engine is not ready for config update (state=%q)", state)
	}
}
