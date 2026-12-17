package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"HyperBot/service/engine"

	"github.com/google/uuid"
)

// Submit 向指定 (AgentID, UserID, SessionID) 会话提交输入：空闲时异步启动一轮运行，运行中则排入待发队列（上限 maxQueuedInputs）。
// 同一会话同时只允许一个在途运行；不同会话与不同 Agent 可完全并发。
func (g *Gateway) Submit(key SessionKey, line string) (string, bool) {
	if strings.TrimSpace(line) == "" {
		return "", false
	}

	key = normalizeSessionKey(key)
	g.mu.Lock()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" || g.closing {
		g.mu.Unlock()
		return "", false
	}
	if !g.hasConfiguredAgentLocked(key.AgentID) {
		g.mu.Unlock()
		return "", false
	}
	eng := g.activeEngineLocked(key.AgentID)
	room := g.rooms[key]
	if room == nil {
		room = g.newRoomLocked(key)
	}
	room.mu.Lock()
	if room.sessionOp {
		room.mu.Unlock()
		g.mu.Unlock()
		return "", false
	}
	if room.activeReqID != "" {
		if !room.enqueueQueuedLocked(line) {
			room.applyNoticeLocked(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "queue_full",
				Params: map[string]string{"max": strconv.Itoa(maxQueuedInputs)},
			})
			room.mu.Unlock()
			g.mu.Unlock()
			return "", false
		}
		reqID := room.activeReqID
		room.mu.Unlock()
		g.mu.Unlock()
		return reqID, true
	}

	prompt := line
	if prev := room.drainQueuedLocked(); len(prev) > 0 {
		parts := append(prev, line)
		prompt = strings.Join(parts, "\n\n")
	}
	room.clearInflightSteerLocked()
	reqID := uuid.NewString()
	turnCtx, turnCancel := context.WithCancel(context.Background())
	room.activeReqID = reqID
	room.activeCancel = turnCancel
	room.activeEng = eng
	room.appendRecordLocked(engine.Record{Type: engine.RecUser, Text: prompt}, g.nextVersion())
	room.requestTodoDismissLocked()
	g.wg.Add(1)
	room.mu.Unlock()
	g.mu.Unlock()

	go g.runSessionLoop(key, room, eng, reqID, turnCtx, turnCancel, prompt)

	return reqID, true
}

func (g *Gateway) runSessionLoop(
	key SessionKey,
	room *sessionRoom,
	eng Engine,
	reqID string,
	turnCtx context.Context,
	turnCancel context.CancelFunc,
	prompt string,
) {
	defer g.wg.Done()

	curReqID := reqID
	curCtx := turnCtx
	curCancel := turnCancel
	curEng := eng
	curPrompt := prompt

	for {
		latest, err := g.ensureAgent(curCtx, key.AgentID)
		if err != nil {
			curCancel()
			var continuing bool
			cancelled := errors.Is(err, context.Canceled) || curCtx.Err() != nil
			g.mu.Lock()
			room.mu.Lock()
			room.clearInflightSteerLocked()
			if cancelled {
				if room.activeReqID == curReqID {
					nextID, nextCtx, nextCancel, nextEng, nextPrompt, ok := g.tryStartQueuedTurnLocked(room, key.AgentID)
					if ok {
						curReqID, curCtx, curCancel, curEng, curPrompt, continuing = nextID, nextCtx, nextCancel, nextEng, nextPrompt, true
					} else {
						room.activeReqID = ""
						room.activeCancel = nil
						room.activeEng = nil
						room.applyNoticeLocked(engine.Notice{
							Kind:  NoticeCancelled,
							SetAt: time.Now(),
						})
					}
				}
			} else {
				if room.activeReqID == curReqID {
					room.activeReqID = ""
					room.activeCancel = nil
					room.activeEng = nil
				}
				errText := err.Error()
				if errors.Is(err, engine.ErrEngineNotReady) {
					errText = fmt.Sprintf("agent %q was removed during config reload", key.AgentID)
				}
				room.appendRecordLocked(engine.Record{
					Type: engine.RecError,
					Text: errText,
				}, g.nextVersion())
			}
			room.mu.Unlock()
			g.mu.Unlock()
			g.reapRetired()
			if continuing {
				continue
			}
			return
		}
		if latest != curEng {
			curEng = latest
			room.mu.Lock()
			if room.activeReqID == curReqID {
				room.activeEng = curEng
			}
			room.mu.Unlock()
			g.reapRetired()
		}

		outcome := curEng.RunTurn(curCtx, engine.TurnRequest{
			UserID:    key.UserID,
			SessionID: key.SessionID,
			RequestID: curReqID,
			Prompt:    curPrompt,
		})
		curCancel()

		var continuing bool
		g.mu.Lock()
		room.mu.Lock()
		room.clearInflightSteerLocked()
		if room.activeReqID == curReqID {
			if outcome == engine.TurnOutcomeCompleted || outcome == engine.TurnOutcomeCancelled {
				nextID, nextCtx, nextCancel, nextEng, nextPrompt, ok := g.tryStartQueuedTurnLocked(room, key.AgentID)
				if ok {
					curReqID, curCtx, curCancel, curEng, curPrompt, continuing = nextID, nextCtx, nextCancel, nextEng, nextPrompt, true
				}
			}
			if !continuing {
				room.activeReqID = ""
				room.activeCancel = nil
				room.activeEng = nil
				if outcome == engine.TurnOutcomeCancelled {
					room.applyNoticeLocked(engine.Notice{
						Kind:  NoticeCancelled,
						SetAt: time.Now(),
					})
				}
			}
		}
		room.mu.Unlock()
		g.mu.Unlock()
		// 本轮结束后回收已空闲的退役实例（结构性重建留下的旧 Engine）
		g.reapRetired()
		if continuing {
			continue
		}
		return
	}
}

// tryStartQueuedTurnLocked 在持有 g.mu 与 room.mu 的情况下检查并弹出待发队列以续跑下一轮。
func (g *Gateway) tryStartQueuedTurnLocked(
	room *sessionRoom,
	agentID string,
) (string, context.Context, context.CancelFunc, Engine, string, bool) {
	if g.closing || !g.hasConfiguredAgentLocked(agentID) {
		return "", nil, nil, nil, "", false
	}
	nextItems := room.drainQueuedLocked()
	if len(nextItems) == 0 {
		return "", nil, nil, nil, "", false
	}
	nextPrompt := strings.Join(nextItems, "\n\n")
	if strings.TrimSpace(nextPrompt) == "" {
		return "", nil, nil, nil, "", false
	}
	nextReqID := uuid.NewString()
	nextCtx, nextCancel := context.WithCancel(context.Background())
	nextEng := g.activeEngineLocked(agentID)
	room.activeReqID = nextReqID
	room.activeCancel = nextCancel
	room.activeEng = nextEng
	room.appendRecordLocked(engine.Record{Type: engine.RecUser, Text: nextPrompt}, g.nextVersion())
	room.requestTodoDismissLocked()
	return nextReqID, nextCtx, nextCancel, nextEng, nextPrompt, true
}

func (g *Gateway) interruptRoom(key SessionKey) ([]string, bool) {
	key = normalizeSessionKey(key)
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" {
		return nil, false
	}
	g.mu.Lock()
	room := g.rooms[key]
	agentEng := g.activeEngineLocked(key.AgentID)
	if room == nil {
		g.mu.Unlock()
		return nil, false
	}
	room.mu.Lock()
	reqID := room.activeReqID
	cancel := room.activeCancel
	eng := room.activeEng
	if eng == nil {
		eng = agentEng
	}
	recalled := room.drainQueuedLocked()
	room.mu.Unlock()
	g.mu.Unlock()

	if reqID == "" {
		return recalled, false
	}
	if cancel != nil {
		cancel()
	}
	if eng != nil {
		eng.Cancel(reqID)
	}
	return recalled, true
}

// InterruptKey 中断指定会话键的在途运行，空闲时返回 false。
func (g *Gateway) InterruptKey(key SessionKey) bool {
	_, ok := g.interruptRoom(key)
	return ok
}

// InterruptAndDrainQueued 原子中断指定会话的在途运行并取出未消费的排队输入。
func (g *Gateway) InterruptAndDrainQueued(agentID, userID, sessionID string) ([]string, bool) {
	return g.interruptRoom(keyOf(agentID, userID, sessionID))
}

// PopLastQueued 弹出指定会话待发队列中的最后一条消息。
func (g *Gateway) PopLastQueued(agentID, userID, sessionID string) (string, bool) {
	room := g.room(keyOf(agentID, userID, sessionID))
	if room == nil {
		return "", false
	}
	room.mu.Lock()
	text, ok := room.popLastQueuedLocked()
	room.mu.Unlock()
	return text, ok
}

// DrainQueued 取出并清空指定会话待发队列中的全部消息。
func (g *Gateway) DrainQueued(agentID, userID, sessionID string) []string {
	room := g.room(keyOf(agentID, userID, sessionID))
	if room == nil {
		return nil
	}
	room.mu.Lock()
	items := room.drainQueuedLocked()
	room.mu.Unlock()
	return items
}

// ListSessionsFor 查询指定 Agent 与用户的历史会话列表；workspaceFilter 非空时按工作目录过滤。
func (g *Gateway) ListSessionsFor(ctx context.Context, agentID, userID, workspaceFilter string) ([]engine.SessionMeta, error) {
	key := normalizeSessionKey(SessionKey{AgentID: agentID, UserID: userID})
	if key.AgentID == "" {
		return nil, fmt.Errorf("agent id is required")
	}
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

// beginSessionOp 原子占用目标房间的会话变更槽位（/new、/clear、/goal、/resume），
// 防止与在途 turn 或另一次会话变更并发改写房间状态。互斥粒度是单个房间，跨会话互不阻塞。
func (g *Gateway) beginSessionOp(key SessionKey) (*sessionRoom, SessionKey, bool) {
	key = normalizeSessionKey(key)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closing {
		return nil, SessionKey{}, false
	}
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
	room.clearQueuedLocked()
	room.appendRecordLocked(engine.Record{Type: RecSlash, Cmd: "new"}, g.nextVersion())
	room.applyNoticeLocked(engine.Notice{Kind: NoticeNewConversation, SetAt: time.Now()})
	room.mu.Unlock()
	return true
}

// CheckoutSession 在 /resume 时从持久化存储加载历史并水合到目标房间；
// 运行中的房间会被拒绝以防覆盖流式记录。日常切换 Agent 只在客户端换键，不经过此方法。
func (g *Gateway) CheckoutSession(agentID, userID, sessionID string) error {
	key := normalizeSessionKey(keyOf(agentID, userID, sessionID))
	if key.AgentID == "" {
		return fmt.Errorf("agent id is required")
	}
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
	room.applyNoticeLocked(engine.Notice{Kind: NoticeClear, SetAt: time.Now()})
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
	key := normalizeSessionKey(keyOf(agentID, userID, sessionID))
	if key.AgentID == "" {
		return fmt.Errorf("agent id is required")
	}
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
	var cwd string
	if slot := g.agents[agentID]; slot != nil {
		cwd = strings.TrimSpace(slot.info.CWD)
	}
	g.mu.Unlock()
	return cwd
}
