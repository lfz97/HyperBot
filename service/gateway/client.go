package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

var _ api.GatewayClient = (*Gateway)(nil)

func toAPIMessage(m *model.Message) *api.Message {
	if m == nil {
		return nil
	}
	var calls []api.ToolCallSpec
	if len(m.ToolCalls) > 0 {
		calls = make([]api.ToolCallSpec, len(m.ToolCalls))
		for i, tc := range m.ToolCalls {
			calls[i] = api.ToolCallSpec{
				ID: tc.ID,
				Function: api.ToolFunction{
					Name:      tc.Function.Name,
					Arguments: string(tc.Function.Arguments),
				},
			}
		}
	}
	return &api.Message{
		Role:             string(m.Role),
		Content:          m.Content,
		ToolID:           m.ToolID,
		ToolCalls:        calls,
		ReasoningContent: m.ReasoningContent,
	}
}

func toAPIRecord(rec engine.Record) api.Record {
	return api.Record{
		Type: rec.Type,
		Msg:  toAPIMessage(rec.Msg),
		Text: rec.Text,
		Cmd:  rec.Cmd,
	}
}

func toAPINotice(n engine.Notice) api.Notice {
	return api.Notice{
		Kind:   n.Kind,
		Code:   n.Code,
		Params: maps.Clone(n.Params),
		SetAt:  n.SetAt,
	}
}

func toAPITodos(items []todo.Item) []api.TodoItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]api.TodoItem, len(items))
	for i, it := range items {
		out[i] = api.TodoItem{
			Content:    it.Content,
			ActiveForm: it.ActiveForm,
			Status:     string(it.Status),
		}
	}
	return out
}

func sortedModelPresets(models map[string]config.Model, currentPreset string) []api.ModelPreset {
	if len(models) == 0 {
		return nil
	}
	presets := slices.Sorted(maps.Keys(models))
	items := make([]api.ModelPreset, 0, len(presets))
	for _, preset := range presets {
		m := models[preset]
		items = append(items, api.ModelPreset{
			Preset:        preset,
			Model:         m.Model,
			APIType:       m.APIType,
			ContextWindow: m.ContextWindow,
			Vision:        m.Vision,
			Current:       currentPreset != "" && preset == currentPreset,
		})
	}
	return items
}

// Bootstrap 返回网关就绪态、是否已有可用模型及 Agent 列表，供客户端初始化视图路由。
func (g *Gateway) Bootstrap() api.BootstrapState {
	g.mu.Lock()
	ready := g.ready
	cfg := g.catalog
	infos := make(map[string]engine.RuntimeInfo, len(g.agents))
	for id, slot := range g.agents {
		if slot.eng != nil {
			infos[id] = slot.info
		}
	}
	runningAgents := make(map[string]bool)
	for key, room := range g.rooms {
		if key.AgentID == "" {
			continue
		}
		room.mu.Lock()
		active := room.activeReqID != ""
		room.mu.Unlock()
		if active {
			runningAgents[key.AgentID] = true
		}
	}
	g.mu.Unlock()
	if cfg == nil && g.store != nil {
		cfg = g.store.Snapshot()
	}

	var ids []string
	if cfg != nil {
		ids = sortedAgentIDs(cfg.Agents)
	}
	bs := api.BootstrapState{
		Ready:     ready,
		HasModels: HasValidModels(cfg),
		Agents:    make([]api.AgentSummary, 0, len(ids)),
	}
	for _, id := range ids {
		summary := api.AgentSummary{
			ID:      id,
			Name:    cfg.AgentDisplayName(id),
			Running: runningAgents[id],
		}
		if info, ok := infos[id]; ok {
			summary.Model = info.Model
		}
		if ag, ok := cfg.Agents[id]; ok && summary.Model == "" {
			if modelCfg, ok := cfg.Models[ag.Model]; ok && modelCfg.Model != "" {
				summary.Model = modelCfg.Model
			} else {
				summary.Model = ag.Model
			}
		}
		bs.Agents = append(bs.Agents, summary)
	}
	return bs
}

// Records 返回目标会话全部消息日志的拷贝。
func (g *Gateway) Records(key api.SessionKey) []api.Record {
	room := g.room(key)
	if room == nil {
		return nil
	}
	return room.recordsSnapshot()
}

// RunState 返回目标会话运行状态的快照。
func (g *Gateway) RunState(key api.SessionKey) api.RunState {
	room := g.room(key)
	return api.RunState{Running: room != nil && room.isRunning()}
}

// Notice 返回目标会话通知槽位的快照。
// 进程级通知（启动/配置/未知 Agent）与房间通知取更新的一条，保证无会话归属的反馈也能上屏。
func (g *Gateway) Notice(key api.SessionKey) api.Notice {
	room := g.room(key)
	var n engine.Notice
	if room != nil {
		n = room.noticeSnapshot()
	}
	g.mu.Lock()
	global := g.globalNotice.current
	g.mu.Unlock()
	if global.SetAt.After(n.SetAt) {
		n = global
	}
	return toAPINotice(n)
}

// Models 返回 gateway.json 中全部脱敏模型预设列表，并标注指定 Agent 当前绑定的预设。
func (g *Gateway) Models(agentID string) []api.ModelPreset {
	g.mu.Lock()
	cfg := g.catalog
	g.mu.Unlock()
	if cfg == nil && g.store != nil {
		cfg = g.store.Snapshot()
	}
	if cfg == nil || len(cfg.Models) == 0 {
		return nil
	}

	var currentPreset string
	if targetID := strings.TrimSpace(agentID); targetID != "" {
		if ag, ok := cfg.Agents[targetID]; ok {
			currentPreset = ag.modelPreset()
		}
	}
	return sortedModelPresets(cfg.Models, currentPreset)
}

// ModelPresetFields 返回指定模型预设的 7 项可编辑表单字段（供 /model 内按 e 编辑使用）。
func (g *Gateway) ModelPresetFields(preset string) (map[string]string, bool) {
	preset = strings.TrimSpace(preset)
	if g.store == nil || preset == "" {
		return nil, false
	}
	return g.store.ModelPresetFields(preset)
}

// StartupInfo 返回指定 Agent 与会话的启动横幅数据与就绪标记；
// 若目标 Agent 已配置且模型参数完备但尚未启动，在后台异步拉起单飞惰性启动并暂返回 (zero, false)。
func (g *Gateway) StartupInfo(agentID, sessionID string) (api.StartupInfo, bool) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return api.StartupInfo{}, false
	}
	g.mu.Lock()
	if !g.ready || g.closing || g.catalog == nil {
		g.mu.Unlock()
		return api.StartupInfo{}, false
	}
	slot := g.agents[agentID]
	if slot == nil || slot.eng == nil {
		if g.agentModelReadyLocked(agentID) && (slot == nil || (!slot.startFailed && slot.starting == nil)) {
			_, _, _, _ = g.triggerStartLocked(agentID, true)
		}
		g.mu.Unlock()
		return api.StartupInfo{}, false
	}
	info := slot.info
	g.mu.Unlock()

	return formatStartupInfo(info, agentID, sessionID), true
}

// Todo 返回目标会话的待办清单快照。
func (g *Gateway) Todo(key api.SessionKey) []api.TodoItem {
	room := g.room(key)
	if room == nil {
		return nil
	}
	return room.todosSnapshot()
}

// Queued 返回目标会话待发送排队输入列表的快照。
func (g *Gateway) Queued(key api.SessionKey) []string {
	room := g.room(key)
	if room == nil {
		return nil
	}
	return room.queuedSnapshot()
}

// DeferredCount 返回目标会话待顺延执行的后台触发任务数量。
func (g *Gateway) DeferredCount(key api.SessionKey) int {
	room := g.room(key)
	if room == nil {
		return 0
	}
	return room.deferredCount()
}

func toAPIRoomWorkerEvents(events []engine.TaskRunEvent) []api.RoomWorkerEvent {
	if len(events) == 0 {
		return nil
	}
	out := make([]api.RoomWorkerEvent, len(events))
	for i, ev := range events {
		out[i] = api.RoomWorkerEvent{
			RunID:     ev.RunID,
			AgentName: ev.AgentName,
			Status:    ev.Status,
			Elapsed:   ev.Elapsed,
			Error:     ev.Error,
		}
	}
	return out
}

// RoomStatus 返回目标会话的运行态、在途 Worker 及三类缓冲区的实时快照，供 /status 状态图展示。
func (g *Gateway) RoomStatus(key api.SessionKey) api.RoomBufferStatus {
	key = key.Normalize()
	status := api.RoomBufferStatus{
		SessionKey:  key,
		ActivePhase: api.TurnPhaseIdle,
		QueuedMax:   maxQueuedInputs,
		WorkerMax:   maxWorkerEvents,
		DeferredMax: maxDeferredInputs,
	}
	now := time.Now()
	if room := g.room(key); room != nil {
		room.mu.Lock()
		status.Running = room.activeReqID != ""
		status.ActiveReqID = room.activeReqID
		status.SessionOp = room.sessionOp
		if status.Running {
			status.ActiveSource = room.activeSource
			status.ActiveTask = room.activeTask
			status.ActiveElapsed = formatTurnElapsed(now, room.activeStartedAt)
			if room.activePhase != "" {
				status.ActivePhase = room.activePhase
			} else {
				status.ActivePhase = api.TurnPhaseWaitingModel
			}
			status.ActiveTools = room.activeToolNamesSnapshotLocked()
		} else if room.sessionOp {
			status.ActivePhase = api.TurnPhaseSessionOp
		}
		status.TodoProgress = room.todoProgressSnapshotLocked()
		status.Queued = slices.Clone(room.queued)
		status.QueuedPaused = room.queuedPaused
		status.InflightSteer = slices.Clone(room.inflightSteer)
		status.WorkerEvents = toAPIRoomWorkerEvents(room.workerEvents)
		status.InflightWorker = toAPIRoomWorkerEvents(room.inflightWorker)
		if len(room.deferred) > 0 {
			status.Deferred = make([]string, len(room.deferred))
			for i, raw := range room.deferred {
				status.Deferred[i] = engine.ExtractSystemEventPreview(raw)
			}
		}
		room.mu.Unlock()
	}
	if key.AgentID != "" && key.UserID != "" && key.SessionID != "" {
		if eng := g.engineFor(key.AgentID); eng != nil {
			active := eng.ActiveTaskRuns(context.Background(), key.UserID, key.SessionID)
			if len(active) > 0 {
				status.RunningWorkers = make([]api.RoomRunningWorker, len(active))
				for i, run := range active {
					status.RunningWorkers[i] = api.RoomRunningWorker{
						RunID:     run.RunID,
						AgentName: run.AgentName,
						Status:    run.Status,
						Elapsed:   run.Elapsed,
						Task:      run.Task,
					}
				}
			}
			status.ActiveGoal = compactStatusRunes(eng.ActiveGoal(context.Background(), key.UserID, key.SessionID), 120)
		}
	}
	return status
}

func formatTurnElapsed(now, startedAt time.Time) string {
	if startedAt.IsZero() {
		return ""
	}
	d := now.Sub(startedAt)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// SkillItems 返回指定 Agent 的技能帮助项列表。
func (g *Gateway) SkillItems(agentID string) []api.SkillItem {
	eng := g.engineFor(strings.TrimSpace(agentID))
	if eng == nil {
		return nil
	}
	skills := eng.SkillItems()
	if len(skills) == 0 {
		return nil
	}
	out := make([]api.SkillItem, len(skills))
	for i, s := range skills {
		out[i] = api.SkillItem{Cmd: s.Cmd, Desc: s.Desc}
	}
	return out
}

// ListResumeItems 返回指定 Agent 与用户下可恢复及运行中的会话列表；
// 内存中正在运行的房间置顶并标 Running=true（即便尚未落盘），随后按时间降序排列持久化历史；
// allWorkspaces 为 false 时按当前工作目录过滤；为 true 时返回该 Agent+User 的全部交互历史。
func (g *Gateway) ListResumeItems(key api.SessionKey, allWorkspaces bool) []api.ResumeItem {
	key = key.Normalize()
	if key.AgentID == "" || key.UserID == "" {
		return nil
	}

	curWorkDir := g.currentWorkDir(key.AgentID)
	workspaceFilter := ""
	if !allWorkspaces {
		workspaceFilter = curWorkDir
	}

	type activeRoomMeta struct {
		id        string
		title     string
		updatedAt time.Time
	}
	var activeRooms []activeRoomMeta
	g.mu.Lock()
	for rk, room := range g.rooms {
		if rk.AgentID != key.AgentID || rk.UserID != key.UserID || rk.SessionID == "" {
			continue
		}
		room.mu.Lock()
		running := room.activeReqID != ""
		if running {
			activeRooms = append(activeRooms, activeRoomMeta{
				id:        rk.SessionID,
				title:     room.firstUserTextLocked(),
				updatedAt: room.lastActive,
			})
		}
		room.mu.Unlock()
	}
	g.mu.Unlock()
	slices.SortFunc(activeRooms, func(a, b activeRoomMeta) int {
		if a.updatedAt.After(b.updatedAt) {
			return -1
		}
		if a.updatedAt.Before(b.updatedAt) {
			return 1
		}
		return strings.Compare(a.id, b.id)
	})

	metas, err := g.listSessionsNormalized(context.Background(), key.AgentID, key.UserID, workspaceFilter)
	if err != nil && len(activeRooms) == 0 {
		if !errors.Is(err, engine.ErrEngineNotReady) {
			g.noticeForKey(key, engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   api.NoticeCodeResumeFailed,
				Params: map[string]string{"err": err.Error()},
			})
		}
		return nil
	}

	metaByID := make(map[string]engine.SessionMeta, len(metas))
	for _, m := range metas {
		metaByID[m.ID] = m
	}

	items := make([]api.ResumeItem, 0, len(activeRooms)+len(metas))
	seen := make(map[string]bool, len(activeRooms))
	for _, ar := range activeRooms {
		seen[ar.id] = true
		titleRaw := ar.title
		updatedAt := ar.updatedAt
		ws := curWorkDir
		if pm, ok := metaByID[ar.id]; ok {
			if strings.TrimSpace(pm.FirstText) != "" {
				titleRaw = pm.FirstText
			}
			if pm.UpdatedAt.After(updatedAt) {
				updatedAt = pm.UpdatedAt
			}
			if strings.TrimSpace(pm.Workspace) != "" {
				ws = pm.Workspace
			}
		}
		if updatedAt.IsZero() {
			updatedAt = time.Now()
		}
		items = append(items, api.ResumeItem{
			ID:        ar.id,
			Title:     formatResumeTitle(titleRaw),
			UpdatedAt: updatedAt.Local().Format("01-02 15:04"),
			Current:   ar.id == key.SessionID,
			Running:   true,
			Workspace: ws,
		})
	}
	for _, m := range metas {
		if seen[m.ID] {
			continue
		}
		items = append(items, api.ResumeItem{
			ID:        m.ID,
			Title:     formatResumeTitle(m.FirstText),
			UpdatedAt: m.UpdatedAt.Local().Format("01-02 15:04"),
			Current:   m.ID == key.SessionID,
			Workspace: m.Workspace,
		})
	}
	if len(items) == 0 {
		code := api.NoticeCodeResumeEmpty
		if allWorkspaces {
			code = api.NoticeCodeResumeEmptyAll
		}
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: code})
		return nil
	}
	return items
}

// workspaceMatches 精确匹配归一化后的工作目录；空标签视为兼容旧会话（Worker 子会话已在 Engine.ListSessions 过滤）。
func workspaceMatches(sessionWorkspace, currentWorkspace string) bool {
	sessionWorkspace = strings.TrimSpace(sessionWorkspace)
	if sessionWorkspace == "" {
		return true
	}
	currentWorkspace = strings.TrimSpace(currentWorkspace)
	if currentWorkspace == "" {
		return true
	}
	return filepath.Clean(sessionWorkspace) == filepath.Clean(currentWorkspace)
}

func formatStartupInfo(info engine.RuntimeInfo, agentID, sessionID string) api.StartupInfo {
	workDir := info.WorkDir
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(workDir, home) {
		workDir = "~" + workDir[len(home):]
	}
	return api.StartupInfo{
		Model:         info.Model,
		ContextWindow: info.ContextWindow,
		Endpoint:      info.Endpoint,
		CWD:           workDir,
		Tools:         info.Tools,
		Skills:        info.Skills,
		MCP:           info.MCP,
		Agent:         agentID,
		Session:       shortID(sessionID),
	}
}

func formatResumeTitle(raw string) string {
	text := strings.TrimSpace(strings.ReplaceAll(raw, "\n", " "))
	if text == "" {
		return "(no text message)"
	}
	if runes := []rune(text); len(runes) > 40 {
		return string(runes[:40]) + "…"
	}
	return text
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
