package gateway

import (
	"context"
	"errors"
	"fmt"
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
	records        []api.Record
	todosDismissed bool
}

// startTurnLocked 在持有 g.mu 与 room.mu 的情况下登记新一轮运行、按统一信封策略投影记录并隐藏已完成清单。
func (g *Gateway) startTurnLocked(room *sessionRoom, prompt string) turnLaunch {
	reqID := uuid.NewString()
	turnCtx, turnCancel := context.WithCancel(context.Background())
	source, summary := engine.DescribeTurnPrompt(prompt)
	room.beginActiveTurnLocked(reqID, turnCancel, source, summary, time.Now())
	projected := engine.ProjectUserRecords(prompt)
	var apiRecs []api.Record
	if len(projected) > 0 {
		apiRecs = make([]api.Record, 0, len(projected))
		for _, rec := range projected {
			apiRecs = append(apiRecs, room.appendRecordLocked(rec))
		}
	} else {
		room.touchLocked(time.Now())
	}
	dismissed := room.requestTodosDismissLocked()
	return turnLaunch{
		reqID:          reqID,
		ctx:            turnCtx,
		cancel:         turnCancel,
		prompt:         prompt,
		records:        apiRecs,
		todosDismissed: dismissed,
	}
}

func (g *Gateway) enqueueTurnLaunchLocked(batch *eventBatch, key api.SessionKey, room *sessionRoom, launch turnLaunch) {
	for i := range launch.records {
		rec := launch.records[i]
		batch.add(g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRecord,
			SessionKey: key,
			RequestID:  launch.reqID,
			Record:     &rec,
		}))
	}
	if launch.todosDismissed {
		batch.add(g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventTodo,
			SessionKey: key,
			RequestID:  launch.reqID,
		}))
	}
	batch.add(g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RequestID:  launch.reqID,
		RoomState:  room.roomStateLocked(false),
	}))
}

// Submit 向指定 (AgentID, UserID, SessionID) 会话提交用户交互输入：空闲时异步启动一轮运行，运行中则排入用户待发队列（支持轮中 steer 与 ↑/ESC 撤回）。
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
		hasModels := HasValidModels(g.catalog)
		g.mu.Unlock()
		if !hasModels {
			g.setGlobalNotice(engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeNoModelConfigured})
		}
		return "", false, false
	}
	if g.isAgentMutatingLocked(key.AgentID) {
		g.mu.Unlock()
		return "", false, false
	}
	if !g.agentModelReadyLocked(key.AgentID) {
		g.mu.Unlock()
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeNoModelConfigured})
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
			dispatch := g.enqueueEventLocked(api.GatewayEvent{
				Type:       api.EventNotice,
				SessionKey: key,
				Notice:     &applied,
			})
			room.mu.Unlock()
			g.mu.Unlock()
			if dispatch != nil {
				dispatch()
			}
			return "", false, false
		}
		reqID = room.activeReqID
		dispatch := g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  reqID,
			RoomState:  room.roomStateLocked(false),
		})
		room.mu.Unlock()
		g.mu.Unlock()
		if dispatch != nil {
			dispatch()
		}
		return reqID, true, true
	}

	prompt := line
	if prev := room.drainQueuedLocked(); len(prev) > 0 {
		parts := append(prev, line)
		prompt = strings.Join(parts, "\n\n")
	}
	room.clearInflightSteerLocked()
	launch := g.startTurnLocked(room, prompt)
	var batch eventBatch
	g.enqueueTurnLaunchLocked(&batch, key, room, launch)
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	batch.dispatch()
	go g.runSessionLoop(key, room, launch)

	return launch.reqID, false, true
}

// SubmitDeferred 向指定会话投递后台/定时触发任务（统一封装为隐藏的 schedule 信封）：
//   - 会话空闲时直接启动独立一轮（不消费残留的用户 queued 队列）；
//   - 会话运行中时排入独立 deferred 队列（上限 maxDeferredInputs），不触发轮中 steer、不占用用户 3 条排队额度、不被 TUI ↑/ESC 撤回，待当前轮结束后按 FIFO 接力执行。
func (g *Gateway) SubmitDeferred(key api.SessionKey, line string) (reqID string, deferred bool, ok bool) {
	wrapped := engine.WrapSystemEvent(engine.EventKindSchedule, line)
	if wrapped == "" {
		return "", false, false
	}

	key = key.Normalize()
	g.mu.Lock()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || g.closing {
		g.mu.Unlock()
		return "", false, false
	}
	if !g.hasConfiguredAgentLocked(key.AgentID) || !g.agentModelReadyLocked(key.AgentID) || g.isAgentMutatingLocked(key.AgentID) {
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
		if !room.enqueueDeferredLocked(wrapped) {
			room.mu.Unlock()
			g.mu.Unlock()
			return "", false, false
		}
		reqID = room.activeReqID
		dispatch := g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  reqID,
			RoomState:  room.roomStateLocked(false),
		})
		room.mu.Unlock()
		g.mu.Unlock()
		if dispatch != nil {
			dispatch()
		}
		return reqID, true, true
	}

	prompt := wrapped
	if prev, hasPrev := room.popFirstDeferredLocked(); hasPrev {
		_ = room.enqueueDeferredLocked(wrapped)
		prompt = prev
	}
	room.clearInflightSteerLocked()
	launch := g.startTurnLocked(room, prompt)
	var batch eventBatch
	g.enqueueTurnLaunchLocked(&batch, key, room, launch)
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	batch.dispatch()
	go g.runSessionLoop(key, room, launch)

	return launch.reqID, false, true
}

// submitWorkerEvent 接收异步 Worker 终态状态信号：
//   - 会话空闲且未处于 sessionOp 时，合并既有待发 workerEvents 立即主动唤醒一轮汇报（不吞并用户 queued）；
//   - 会话运行中或处于 sessionOp 时，排入独立 workerEvents 缓冲等待轮中 steer 或正常轮末接力。
func (g *Gateway) submitWorkerEvent(key api.SessionKey, ev engine.TaskRunEvent) (reqID string, queued bool, ok bool) {
	if strings.TrimSpace(ev.RunID) == "" {
		return "", false, false
	}

	key = key.Normalize()
	g.mu.Lock()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || g.closing {
		g.mu.Unlock()
		return "", false, false
	}
	if !g.hasConfiguredAgentLocked(key.AgentID) || !g.agentModelReadyLocked(key.AgentID) {
		g.mu.Unlock()
		return "", false, false
	}
	room := g.rooms[key]
	if room == nil {
		room = g.newRoomLocked(key)
	}
	room.mu.Lock()
	if room.activeReqID != "" || room.sessionOp || g.isAgentMutatingLocked(key.AgentID) {
		enqueued := room.enqueueWorkerEventLocked(ev)
		reqID = room.activeReqID
		var dispatch func()
		if enqueued {
			dispatch = g.enqueueEventLocked(api.GatewayEvent{
				Type:       api.EventRoomState,
				SessionKey: key,
				RequestID:  reqID,
				RoomState:  room.roomStateLocked(false),
			})
		}
		room.mu.Unlock()
		g.mu.Unlock()
		if dispatch != nil {
			dispatch()
		}
		return reqID, enqueued, enqueued
	}

	events := room.drainWorkerEventsLocked()
	alreadySeen := false
	for _, existing := range events {
		if existing.RunID == ev.RunID {
			alreadySeen = true
			break
		}
	}
	if !alreadySeen {
		events = append(events, ev)
	}
	prompt := engine.ComposeSteerPrompt(events, nil)
	if prompt == "" {
		room.mu.Unlock()
		g.mu.Unlock()
		return "", false, false
	}
	room.clearInflightWorkerLocked()
	launch := g.startTurnLocked(room, prompt)
	var batch eventBatch
	g.enqueueTurnLaunchLocked(&batch, key, room, launch)
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	batch.dispatch()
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
	var batch eventBatch

	g.mu.Lock()
	room.mu.Lock()
	room.clearInflightSteerLocked()
	room.clearInflightWorkerLocked()
	matchedReq := room.activeReqID == reqID
	if matchedReq {
		if tryContinue {
			next, continuing = g.tryStartQueuedTurnLocked(room, key.AgentID, cancelled)
		} else if len(room.queued) > 0 {
			room.queuedPaused = true
		}
		if !continuing {
			room.clearActiveTurnLocked()
			room.touchLocked(time.Now())
			if cancelled {
				room.applyNoticeLocked(engine.Notice{
					Kind:  api.NoticeCancelled,
					SetAt: time.Now(),
				})
				n := toAPINotice(room.notice.current)
				batch.add(g.enqueueEventLocked(api.GatewayEvent{
					Type:       api.EventNotice,
					SessionKey: key,
					Notice:     &n,
				}))
			} else if errText != "" {
				ar := room.appendRecordLocked(engine.Record{
					Type: engine.RecError,
					Text: errText,
				})
				batch.add(g.enqueueEventLocked(api.GatewayEvent{
					Type:       api.EventRecord,
					SessionKey: key,
					RequestID:  reqID,
					Record:     &ar,
				}))
			}
		}
	}
	batch.add(g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventTurnFinish,
		SessionKey: key,
		RequestID:  reqID,
		TurnFinish: &api.TurnFinish{Cancelled: cancelled, ErrText: errText},
	}))
	if continuing {
		g.enqueueTurnLaunchLocked(&batch, key, room, next)
	} else if matchedReq {
		batch.add(g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  reqID,
			RoomState:  room.roomStateLocked(false),
		}))
	}
	room.mu.Unlock()
	g.mu.Unlock()

	batch.dispatch()
	return next, continuing
}

// tryStartQueuedTurnLocked 在持有 g.mu 与 room.mu 的情况下检查并弹出下一轮待执行输入：
//   - 正常结束（!cancelled）：(workerEvents + queued[未暂停]) 按方案 A 合并优先续跑；无则 FIFO 弹出一条 deferred；
//   - 主动取消（cancelled）：跳过 queued 与 workerEvents（留待下次对话带入），仅允许 deferred 定时任务正常接力。
func (g *Gateway) tryStartQueuedTurnLocked(room *sessionRoom, agentID string, cancelled bool) (turnLaunch, bool) {
	if g.closing || !g.hasConfiguredAgentLocked(agentID) || g.isAgentMutatingLocked(agentID) {
		return turnLaunch{}, false
	}
	if !cancelled {
		var userItems []string
		if !room.queuedPaused {
			userItems = room.drainQueuedLocked()
		}
		workerEvents := room.drainWorkerEventsLocked()
		if len(userItems) > 0 || len(workerEvents) > 0 {
			prompt := engine.ComposeSteerPrompt(workerEvents, userItems)
			if prompt != "" {
				return g.startTurnLocked(room, prompt), true
			}
		}
	}
	if nextDeferred, ok := room.popFirstDeferredLocked(); ok {
		return g.startTurnLocked(room, nextDeferred), true
	}
	return turnLaunch{}, false
}

// InterruptAndDrainQueued 原子中断指定会话的在途运行并取出未消费的用户排队输入（不触碰后台 deferred 队列）。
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
	if reqID != "" {
		room.markCancellingLocked()
	}
	recalled := room.drainQueuedLocked()
	var dispatch func()
	if len(recalled) > 0 {
		dispatch = g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  reqID,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	g.mu.Unlock()

	if dispatch != nil {
		dispatch()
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

// PopLastQueued 弹出指定会话用户待发队列中的最后一条消息（不触碰后台 deferred 队列）。
func (g *Gateway) PopLastQueued(key api.SessionKey) (string, bool) {
	key = key.Normalize()
	room := g.roomNormalized(key)
	if room == nil {
		return "", false
	}
	room.mu.Lock()
	text, ok := room.popLastQueuedLocked()
	var dispatch func()
	if ok {
		dispatch = g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
	return text, ok
}

// DrainQueued 取出并清空指定会话用户待发队列中的全部消息（不触碰后台 deferred 队列）。
func (g *Gateway) DrainQueued(key api.SessionKey) []string {
	key = key.Normalize()
	room := g.roomNormalized(key)
	if room == nil {
		return nil
	}
	room.mu.Lock()
	items := room.drainQueuedLocked()
	var dispatch func()
	if len(items) > 0 {
		dispatch = g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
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
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || !g.hasConfiguredAgentLocked(key.AgentID) || g.isAgentMutatingLocked(key.AgentID) {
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

	var batch eventBatch
	room.mu.Lock()
	apply(room)
	notice := toAPINotice(room.notice.current)
	batch.add(g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RoomState:  room.roomStateLocked(true),
	}))
	batch.add(g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventNotice,
		SessionKey: key,
		Notice:     &notice,
	}))
	room.mu.Unlock()

	batch.dispatch()
	return true
}

// NewSession 为客户端生成的新会话 ID 建房间，留下 /new 记录与通知。
func (g *Gateway) NewSession(key api.SessionKey) bool {
	return g.resetSessionRoom(key, api.NoticeCodeBusyNew, func(room *sessionRoom) {
		room.clearRecordsLocked()
		room.clearQueuedLocked()
		room.clearWorkerEventsLocked()
		room.clearDeferredLocked()
		room.appendRecordLocked(engine.Record{Type: api.RecSlash, Cmd: "new"})
		room.applyNoticeLocked(engine.Notice{Kind: api.NoticeNewConversation, SetAt: time.Now()})
	})
}

func (g *Gateway) beginCheckoutOrAttach(key api.SessionKey) (room *sessionRoom, attachedRunning bool, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closing {
		return nil, false, false
	}
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || !g.hasConfiguredAgentLocked(key.AgentID) || g.isAgentMutatingLocked(key.AgentID) {
		return nil, false, false
	}
	room = g.rooms[key]
	if room == nil {
		room = g.newRoomLocked(key)
	}
	room.mu.Lock()
	defer room.mu.Unlock()
	if room.sessionOp {
		return nil, false, false
	}
	if room.activeReqID != "" {
		return room, true, true
	}
	room.sessionOp = true
	g.wg.Add(1)
	return room, false, true
}

// CheckoutSession 在 /resume 时水合或附着目标房间：
// 若目标房间此刻正在内存中运行，直接只读附着以保留实时流式记录/待办/队列，不从 SQLite 覆写；
// 若目标房间空闲，则从持久化存储加载历史并水合到目标房间。日常切换 Agent 只在客户端换键，不经过此方法。
func (g *Gateway) CheckoutSession(key api.SessionKey) error {
	key, err := requireSessionKey(key)
	if err != nil {
		return err
	}
	if !g.hasConfiguredAgent(key.AgentID) {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeAgentUnknown,
			Params: map[string]string{api.NoticeParamAgentID: key.AgentID},
		})
		return fmt.Errorf("agent %q not found", key.AgentID)
	}
	room, attachedRunning, ok := g.beginCheckoutOrAttach(key)
	if !ok {
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeBusyResume})
		return fmt.Errorf("conversation in progress")
	}
	if attachedRunning {
		room.mu.Lock()
		n := engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   api.NoticeCodeResumed,
			Params: map[string]string{api.NoticeParamSessionID: shortID(key.SessionID)},
			SetAt:  time.Now(),
		}
		room.applyNoticeLocked(n)
		an := toAPINotice(room.notice.current)
		dispatch := g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventNotice,
			SessionKey: key,
			Notice:     &an,
		})
		room.mu.Unlock()
		if dispatch != nil {
			dispatch()
		}
		return nil
	}
	defer g.endSessionOp(room)

	appendCheckoutErr := func(restoreErr error) {
		room.mu.Lock()
		ar := room.appendRecordLocked(engine.Record{
			Type: engine.RecError,
			Text: "failed to restore session: " + restoreErr.Error(),
		})
		dispatch := g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRecord,
			SessionKey: key,
			Record:     &ar,
		})
		room.mu.Unlock()
		if dispatch != nil {
			dispatch()
		}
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
	var batch eventBatch
	room.mu.Lock()
	room.hydrateLocked(snap.Records, snap.Todos)
	n := engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   api.NoticeCodeResumed,
		Params: map[string]string{api.NoticeParamSessionID: shortID(key.SessionID)},
		SetAt:  time.Now(),
	}
	room.applyNoticeLocked(n)
	an := toAPINotice(room.notice.current)
	batch.add(g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RoomState:  room.roomStateLocked(true),
	}))
	batch.add(g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventTodo,
		SessionKey: key,
		Todos:      toAPITodos(snap.Todos),
	}))
	batch.add(g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventNotice,
		SessionKey: key,
		Notice:     &an,
	}))
	room.mu.Unlock()
	batch.dispatch()
	return nil
}

// ClearRecords 在目标会话空闲时清空其屏幕消息记录并发送清屏通知。
func (g *Gateway) ClearRecords(key api.SessionKey) bool {
	return g.resetSessionRoom(key, api.NoticeCodeBusyClear, func(room *sessionRoom) {
		room.clearRecordsLocked()
		room.applyNoticeLocked(engine.Notice{Kind: api.NoticeCleared, SetAt: time.Now()})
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
	var workDir string
	if slot := g.agents[agentID]; slot != nil {
		workDir = strings.TrimSpace(slot.info.WorkDir)
	}
	g.mu.Unlock()
	return workDir
}
