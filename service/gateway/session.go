package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"

	"github.com/google/uuid"
)

type turnLaunch struct {
	reqID          string
	ctx            context.Context
	cancel         context.CancelFunc
	prompt         string
	userRec        api.Record
	userVer        uint64
	todosDismissed bool
}

// startTurnLocked 在持有 g.mu 与 room.mu 的情况下登记新一轮运行、追加用户消息并隐藏已完成清单。
func (g *Gateway) startTurnLocked(room *sessionRoom, prompt string) turnLaunch {
	reqID := uuid.NewString()
	turnCtx, turnCancel := context.WithCancel(context.Background())
	room.activeReqID = reqID
	room.activeCancel = turnCancel
	rec := engine.Record{Type: engine.RecUser, Text: prompt}
	ver := g.nextVersion()
	room.appendRecordLocked(rec, ver)
	dismissed := room.requestTodoDismissLocked()
	return turnLaunch{
		reqID:          reqID,
		ctx:            turnCtx,
		cancel:         turnCancel,
		prompt:         prompt,
		userRec:        toAPIRecord(rec),
		userVer:        ver,
		todosDismissed: dismissed,
	}
}

func (g *Gateway) publishTurnLaunch(key api.SessionKey, launch turnLaunch) {
	rec := launch.userRec
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: key,
		RequestID:  launch.reqID,
		Version:    launch.userVer,
		Record:     &rec,
	})
	if launch.todosDismissed {
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventTodo,
			SessionKey: key,
			RequestID:  launch.reqID,
		})
	}
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RequestID:  launch.reqID,
		RoomState:  &api.RoomState{Running: true},
	})
}

// Submit 向指定 (AgentID, UserID, SessionID) 会话提交输入：空闲时异步启动一轮运行，运行中则排入待发队列（上限 maxQueuedInputs）。
// 同一会话同时只允许一个在途运行；不同会话与不同 Agent 可完全并发。
func (g *Gateway) Submit(key api.SessionKey, line string) (reqID string, queued bool, ok bool) {
	if strings.TrimSpace(line) == "" {
		return "", false, false
	}

	key = key.Normalize()
	g.mu.Lock()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || g.closing {
		g.mu.Unlock()
		return "", false, false
	}
	if !g.hasConfiguredAgentLocked(key.AgentID) {
		g.mu.Unlock()
		return "", false, false
	}
	room := g.rooms[key]
	if room == nil {
		room = g.newRoomLocked(key)
	}
	room.mu.Lock()
	if room.sessionOp {
		room.mu.Unlock()
		g.mu.Unlock()
		return "", false, false
	}
	if room.activeReqID != "" {
		if !room.enqueueQueuedLocked(line) {
			room.applyNoticeLocked(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   api.NoticeCodeQueueFull,
				Params: map[string]string{"max": strconv.Itoa(maxQueuedInputs)},
			})
			applied := toAPINotice(room.notice.current)
			room.mu.Unlock()
			g.mu.Unlock()
			g.publishEvent(api.GatewayEvent{
				Type:       api.EventNotice,
				SessionKey: key,
				Notice:     &applied,
			})
			return "", false, false
		}
		reqID = room.activeReqID
		queuedSnap := slices.Clone(room.queued)
		room.mu.Unlock()
		g.mu.Unlock()
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  reqID,
			RoomState:  &api.RoomState{Running: true, Queued: queuedSnap},
		})
		return reqID, true, true
	}

	prompt := line
	if prev := room.drainQueuedLocked(); len(prev) > 0 {
		parts := append(prev, line)
		prompt = strings.Join(parts, "\n\n")
	}
	room.clearInflightSteerLocked()
	launch := g.startTurnLocked(room, prompt)
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	g.publishTurnLaunch(key, launch)
	go g.runSessionLoop(key, room, launch)

	return launch.reqID, false, true
}

func (g *Gateway) runSessionLoop(key api.SessionKey, room *sessionRoom, launch turnLaunch) {
	defer g.wg.Done()

	for {
		curEng, err := g.ensureAgent(launch.ctx, key.AgentID)
		if err != nil {
			launch.cancel()
			cancelled := errors.Is(err, context.Canceled) || launch.ctx.Err() != nil
			errText := ""
			if !cancelled {
				errText = err.Error()
				if errors.Is(err, engine.ErrEngineNotReady) {
					errText = fmt.Sprintf("agent %q was removed during config reload", key.AgentID)
				}
			}
			next, continuing := g.finishTurnStep(room, key, launch.reqID, cancelled, cancelled, errText)
			if !continuing {
				return
			}
			launch = next
			continue
		}

		outcome := curEng.RunTurn(launch.ctx, engine.TurnRequest{
			UserID:    key.UserID,
			SessionID: key.SessionID,
			RequestID: launch.reqID,
			Prompt:    launch.prompt,
		})
		launch.cancel()

		tryContinue := outcome == engine.TurnOutcomeCompleted || outcome == engine.TurnOutcomeCancelled
		cancelled := outcome == engine.TurnOutcomeCancelled
		next, continuing := g.finishTurnStep(room, key, launch.reqID, cancelled, tryContinue, "")
		if !continuing {
			return
		}
		launch = next
	}
}

func (g *Gateway) finishTurnStep(
	room *sessionRoom,
	key api.SessionKey,
	reqID string,
	cancelled bool,
	tryContinue bool,
	errText string,
) (turnLaunch, bool) {
	var next turnLaunch
	var continuing bool
	var matchedReq bool
	var errRec *api.Record
	var errVer uint64
	var cancelNotice *api.Notice
	var queuedSnap []string

	g.mu.Lock()
	room.mu.Lock()
	room.clearInflightSteerLocked()
	if room.activeReqID == reqID {
		matchedReq = true
		if tryContinue {
			next, continuing = g.tryStartQueuedTurnLocked(room, key.AgentID)
		}
		if !continuing {
			room.activeReqID = ""
			room.activeCancel = nil
			if cancelled {
				room.applyNoticeLocked(engine.Notice{
					Kind:  api.NoticeCancelled,
					SetAt: time.Now(),
				})
				n := toAPINotice(room.notice.current)
				cancelNotice = &n
			} else if errText != "" {
				rec := engine.Record{
					Type: engine.RecError,
					Text: errText,
				}
				errVer = g.nextVersion()
				room.appendRecordLocked(rec, errVer)
				ar := toAPIRecord(rec)
				errRec = &ar
			}
			queuedSnap = slices.Clone(room.queued)
		}
	}
	room.mu.Unlock()
	g.mu.Unlock()

	if errRec != nil {
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRecord,
			SessionKey: key,
			RequestID:  reqID,
			Version:    errVer,
			Record:     errRec,
		})
	}
	if cancelNotice != nil {
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventNotice,
			SessionKey: key,
			Notice:     cancelNotice,
		})
	}
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventTurnFinish,
		SessionKey: key,
		RequestID:  reqID,
		TurnFinish: &api.TurnFinish{Cancelled: cancelled, ErrText: errText},
	})
	if continuing {
		g.publishTurnLaunch(key, next)
	} else if matchedReq {
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  reqID,
			RoomState:  &api.RoomState{Running: false, Queued: queuedSnap},
		})
	}
	return next, continuing
}

// tryStartQueuedTurnLocked 在持有 g.mu 与 room.mu 的情况下检查并弹出待发队列以续跑下一轮。
func (g *Gateway) tryStartQueuedTurnLocked(room *sessionRoom, agentID string) (turnLaunch, bool) {
	if g.closing || !g.hasConfiguredAgentLocked(agentID) {
		return turnLaunch{}, false
	}
	nextItems := room.drainQueuedLocked()
	if len(nextItems) == 0 {
		return turnLaunch{}, false
	}
	return g.startTurnLocked(room, strings.Join(nextItems, "\n\n")), true
}

// InterruptAndDrainQueued 原子中断指定会话的在途运行并取出未消费的排队输入。
func (g *Gateway) InterruptAndDrainQueued(key api.SessionKey) ([]string, bool) {
	key = key.Normalize()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" {
		return nil, false
	}
	g.mu.Lock()
	room := g.rooms[key]
	eng := g.activeEngineLocked(key.AgentID)
	if room == nil {
		g.mu.Unlock()
		return nil, false
	}
	room.mu.Lock()
	reqID := room.activeReqID
	cancel := room.activeCancel
	recalled := room.drainQueuedLocked()
	room.mu.Unlock()
	g.mu.Unlock()

	if len(recalled) > 0 {
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  reqID,
			RoomState:  &api.RoomState{Running: reqID != ""},
		})
	}

	if reqID == "" {
		return recalled, false
	}
	cancel()
	if eng != nil {
		eng.Cancel(reqID)
	}
	return recalled, true
}

// PopLastQueued 弹出指定会话待发队列中的最后一条消息。
func (g *Gateway) PopLastQueued(key api.SessionKey) (string, bool) {
	key = key.Normalize()
	room := g.roomNormalized(key)
	if room == nil {
		return "", false
	}
	room.mu.Lock()
	text, ok := room.popLastQueuedLocked()
	var running bool
	var queuedSnap []string
	if ok {
		running = room.activeReqID != ""
		queuedSnap = slices.Clone(room.queued)
	}
	room.mu.Unlock()
	if ok {
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RoomState:  &api.RoomState{Running: running, Queued: queuedSnap},
		})
	}
	return text, ok
}

// DrainQueued 取出并清空指定会话待发队列中的全部消息。
func (g *Gateway) DrainQueued(key api.SessionKey) []string {
	key = key.Normalize()
	room := g.roomNormalized(key)
	if room == nil {
		return nil
	}
	room.mu.Lock()
	items := room.drainQueuedLocked()
	running := room.activeReqID != ""
	room.mu.Unlock()
	if len(items) > 0 {
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RoomState:  &api.RoomState{Running: running},
		})
	}
	return items
}

// ListSessionsFor 查询指定 Agent 与用户的历史会话列表；workspaceFilter 非空时按工作目录过滤。
func (g *Gateway) ListSessionsFor(ctx context.Context, agentID, userID, workspaceFilter string) ([]engine.SessionMeta, error) {
	key := (api.SessionKey{AgentID: agentID, UserID: userID}).Normalize()
	return g.listSessionsNormalized(ctx, key.AgentID, key.UserID, workspaceFilter)
}

func (g *Gateway) listSessionsNormalized(ctx context.Context, agentID, userID, workspaceFilter string) ([]engine.SessionMeta, error) {
	if agentID == "" {
		return nil, fmt.Errorf("agent id is required")
	}
	if userID == "" {
		return nil, fmt.Errorf("user id is required")
	}
	eng, err := g.ensureAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	metas, err := eng.ListSessions(ctx, userID)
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

// beginSessionOp 原子占用目标房间的会话变更槽位（/new、/clear、/goal、/resume），
// 防止与在途 turn 或另一次会话变更并发改写房间状态。互斥粒度是单个房间，跨会话互不阻塞。
// 调用方须传入已归一化的 key。
func (g *Gateway) beginSessionOp(key api.SessionKey) (*sessionRoom, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closing {
		return nil, false
	}
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || !g.hasConfiguredAgentLocked(key.AgentID) {
		return nil, false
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
		return nil, false
	}
	g.wg.Add(1)
	return room, true
}

func (g *Gateway) endSessionOp(room *sessionRoom) {
	room.mu.Lock()
	room.sessionOp = false
	room.mu.Unlock()
	g.wg.Done()
}

// SubmitInput 在目标会话空闲时提交用户输入并异步启动一轮对话。
func (g *Gateway) SubmitInput(key api.SessionKey, line string) bool {
	_, _, ok := g.Submit(key, line)
	return ok
}

func requireSessionKey(key api.SessionKey) (api.SessionKey, error) {
	key = key.Normalize()
	switch {
	case key.AgentID == "":
		return key, fmt.Errorf("agent id is required")
	case key.UserID == "":
		return key, fmt.Errorf("user id is required")
	case key.SessionID == "":
		return key, fmt.Errorf("session id is required")
	default:
		return key, nil
	}
}

func (g *Gateway) resetSessionRoom(key api.SessionKey, busyCode string, apply func(room *sessionRoom)) bool {
	key = key.Normalize()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" {
		return false
	}
	room, ok := g.beginSessionOp(key)
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: busyCode})
		return false
	}
	defer g.endSessionOp(room)

	room.mu.Lock()
	apply(room)
	ver := room.version
	running := room.activeReqID != ""
	queuedSnap := slices.Clone(room.queued)
	notice := toAPINotice(room.notice.current)
	room.mu.Unlock()

	g.publishEvent(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		Version:    ver,
		RoomState:  &api.RoomState{Running: running, Queued: queuedSnap, Reset: true},
	})
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventNotice,
		SessionKey: key,
		Notice:     &notice,
	})
	return true
}

// NewSession 为客户端生成的新会话 ID 建房间，留下 /new 记录与通知。
func (g *Gateway) NewSession(key api.SessionKey) bool {
	return g.resetSessionRoom(key, api.NoticeCodeBusyNew, func(room *sessionRoom) {
		room.clearRecordsLocked(g.nextVersion())
		room.clearQueuedLocked()
		room.appendRecordLocked(engine.Record{Type: api.RecSlash, Cmd: "new"}, g.nextVersion())
		room.applyNoticeLocked(engine.Notice{Kind: api.NoticeNewConversation, SetAt: time.Now()})
	})
}

// CheckoutSession 在 /resume 时从持久化存储加载历史并水合到目标房间；
// 运行中的房间会被拒绝以防覆盖流式记录。日常切换 Agent 只在客户端换键，不经过此方法。
func (g *Gateway) CheckoutSession(key api.SessionKey) error {
	key, err := requireSessionKey(key)
	if err != nil {
		return err
	}
	if !g.hasConfiguredAgent(key.AgentID) {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeAgentUnknown,
			Params: map[string]string{"id": key.AgentID},
		})
		return fmt.Errorf("agent %q not found", key.AgentID)
	}
	room, ok := g.beginSessionOp(key)
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeBusyResume})
		return fmt.Errorf("conversation in progress")
	}
	defer g.endSessionOp(room)

	appendCheckoutErr := func(restoreErr error) {
		rec := engine.Record{
			Type: engine.RecError,
			Text: "failed to restore session: " + restoreErr.Error(),
		}
		ver := g.nextVersion()
		room.appendRecord(rec, ver)
		ar := toAPIRecord(rec)
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRecord,
			SessionKey: key,
			Version:    ver,
			Record:     &ar,
		})
	}

	eng, err := g.ensureAgent(context.Background(), key.AgentID)
	if err != nil {
		appendCheckoutErr(err)
		return err
	}
	snap, err := eng.LoadSession(context.Background(), key.UserID, key.SessionID)
	if err != nil {
		appendCheckoutErr(err)
		return err
	}
	ver := g.nextVersion()
	room.hydrate(snap.Records, snap.Todos, ver)
	n := engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   api.NoticeCodeResumed,
		Params: map[string]string{"id": shortID(key.SessionID)},
		SetAt:  time.Now(),
	}
	room.applyNotice(n)
	an := toAPINotice(n)
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		Version:    ver,
		RoomState:  &api.RoomState{Running: false, Reset: true},
	})
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventTodo,
		SessionKey: key,
		Todos:      toAPITodos(snap.Todos),
	})
	g.publishEvent(api.GatewayEvent{
		Type:       api.EventNotice,
		SessionKey: key,
		Notice:     &an,
	})
	return nil
}

// ClearRecords 在目标会话空闲时清空其屏幕消息记录并发送清屏通知。
func (g *Gateway) ClearRecords(key api.SessionKey) bool {
	return g.resetSessionRoom(key, api.NoticeCodeBusyClear, func(room *sessionRoom) {
		room.clearRecordsLocked(g.nextVersion())
		room.applyNoticeLocked(engine.Notice{Kind: api.NoticeClear, SetAt: time.Now()})
	})
}

// StartGoal 在目标会话空闲时为其设置活动目标。
func (g *Gateway) StartGoal(key api.SessionKey, objective string) error {
	objective = strings.TrimSpace(objective)
	if objective == "" {
		g.noticeForKey(key.Normalize(), engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeGoalUsage})
		return fmt.Errorf("goal objective is required")
	}
	key, err := requireSessionKey(key)
	if err != nil {
		return err
	}
	if !g.hasConfiguredAgent(key.AgentID) {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeEngineNotReady})
		return engine.ErrEngineNotReady
	}
	room, ok := g.beginSessionOp(key)
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeBusyGoal})
		return fmt.Errorf("agent is running")
	}
	defer g.endSessionOp(room)

	reportGoalErr := func(err error) error {
		if errors.Is(err, engine.ErrEngineNotReady) {
			g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeEngineNotReady})
		} else {
			g.noticeForKey(key, engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   api.NoticeCodeGoalFailed,
				Params: map[string]string{"err": err.Error()},
			})
		}
		return err
	}

	eng, err := g.ensureAgent(context.Background(), key.AgentID)
	if err != nil {
		return reportGoalErr(err)
	}
	if err := eng.StartGoal(context.Background(), key.UserID, key.SessionID, objective); err != nil {
		return reportGoalErr(err)
	}
	g.noticeForKey(key, engine.Notice{Kind: engine.NoticeSuccess, Code: api.NoticeCodeGoalStarted})
	return nil
}

func (g *Gateway) currentWorkDir(agentID string) string {
	if g.store != nil {
		if wd := strings.TrimSpace(g.store.Options().WorkDir); wd != "" {
			return wd
		}
	}
	g.mu.Lock()
	var cwd string
	if slot := g.agents[agentID]; slot != nil {
		cwd = strings.TrimSpace(slot.info.CWD)
	}
	g.mu.Unlock()
	return cwd
}
