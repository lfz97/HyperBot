package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

const (
	maxQueuedInputs   = 3
	maxWorkerEvents   = 16
	maxDeferredInputs = 16
)

// noticeSlot 封装带 Source 定向清除语义的单槽位通知状态（房间与全局共用，由外层锁保护）。
type noticeSlot struct {
	current engine.Notice
}

func (s *noticeSlot) apply(n engine.Notice) {
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	if n.Kind == engine.NoticeNone && n.Source != "" {
		if s.current.Source == n.Source {
			s.current = engine.Notice{Kind: engine.NoticeNone, SetAt: n.SetAt}
		}
		return
	}
	s.current = n
}

// sessionRoom 持有单个会话的纯内存运行态与展示投影（不读写持久化存储）。
// 锁序约束：任何同时持有 Gateway.mu、sessionRoom.mu 与 eventBus.mu 的路径必须遵循 Gateway.mu -> sessionRoom.mu -> eventBus.mu。
type sessionRoom struct {
	mu sync.Mutex

	records        []api.Record
	notice         noticeSlot
	todos          []todo.Item
	todosDismissed bool

	queued         []string              // 用户交互插队（支持轮中 steer、TUI QueuedBar 展示及 ↑/ESC 撤回）
	queuedPaused   bool                  // 轮次失败后保留的用户草稿暂停自动续跑/steer，直至用户再次提交或清空
	inflightSteer  []string              // 在途用户 steer 备份
	workerEvents   []engine.TaskRunEvent // 异步 Worker 终态事件缓冲（独立于 queued/deferred，支持按 runID 撤回）
	inflightWorker []engine.TaskRunEvent // 在途 Worker 终态事件备份
	deferred       []string              // 后台定时/系统触发队列（不触发轮中 steer、不被 ↑/ESC 撤回，按 FIFO 轮间顺延执行）

	activeReqID     string
	activeCancel    context.CancelFunc
	activeSource    string
	activeTask      string
	activeStartedAt time.Time
	activePhase     string
	activeToolOrder []string
	activeToolNames map[string]string
	sessionOp       bool
	lastActive      time.Time
}

func newSessionRoom() *sessionRoom {
	return &sessionRoom{
		records:    []api.Record{},
		notice:     noticeSlot{current: engine.Notice{Kind: engine.NoticeNone}},
		lastActive: time.Now(),
	}
}

func (r *sessionRoom) touchLocked(now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	r.lastActive = now
}

func (r *sessionRoom) firstUserTextLocked() string {
	for _, rec := range r.records {
		if rec.Type != api.RecUser {
			continue
		}
		if text := strings.TrimSpace(rec.Text); text != "" {
			return text
		}
	}
	return ""
}

func (r *sessionRoom) appendRecordLocked(rec engine.Record) api.Record {
	ar := toAPIRecord(rec)
	r.records, ar = api.AppendRecord(r.records, ar)
	r.lastActive = time.Now()
	return ar
}

func (r *sessionRoom) discardTrailingDeltasLocked() bool {
	var trimmed bool
	r.records, trimmed = api.DiscardTrailingDeltas(r.records)
	if trimmed {
		r.lastActive = time.Now()
	}
	return trimmed
}

func (r *sessionRoom) clearRecordsLocked() {
	r.records = []api.Record{}
	r.lastActive = time.Now()
}

func (r *sessionRoom) hydrateLocked(records []engine.Record, todos []todo.Item) {
	cp := make([]api.Record, len(records))
	for i, rec := range records {
		cp[i] = toAPIRecord(rec)
	}
	r.records = cp
	r.storeTodosLocked(todos)
	r.clearQueuedLocked()
	r.clearWorkerEventsLocked()
	r.lastActive = time.Now()
}

func (r *sessionRoom) storeTodosLocked(items []todo.Item) {
	r.todos = slices.Clone(items)
	r.todosDismissed = false
	r.lastActive = time.Now()
}

// requestTodosDismissLocked 在用户提交新输入时将“全部完成”的清单快照标记为隐藏。
// 只影响展示策略，不触碰持久化会话状态；返回本次是否新触发了隐藏状态切换。
func (r *sessionRoom) requestTodosDismissLocked() bool {
	if !r.todosDismissed && allTodosCompleted(r.todos) {
		r.todosDismissed = true
		r.lastActive = time.Now()
		return true
	}
	return false
}

func (r *sessionRoom) todosSnapshotLocked() []api.TodoItem {
	if len(r.todos) == 0 || r.todosDismissed {
		return nil
	}
	return toAPITodos(r.todos)
}

func (r *sessionRoom) todosSnapshot() []api.TodoItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.todosSnapshotLocked()
}

func allTodosCompleted(items []todo.Item) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if it.Status != todo.StatusCompleted {
			return false
		}
	}
	return true
}

func (r *sessionRoom) applyNoticeLocked(n engine.Notice) {
	r.notice.apply(n)
	r.lastActive = time.Now()
}

func (r *sessionRoom) recordsSnapshot() []api.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

func (r *sessionRoom) noticeSnapshot() engine.Notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.notice.current
}

func (r *sessionRoom) isRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeReqID != ""
}

func (r *sessionRoom) beginActiveTurnLocked(reqID string, cancel context.CancelFunc, source, task string, now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	r.activeReqID = reqID
	r.activeCancel = cancel
	r.activeSource = source
	r.activeTask = task
	r.activeStartedAt = now
	r.activePhase = api.TurnPhaseWaitingModel
	r.activeToolOrder = nil
	r.activeToolNames = nil
}

func (r *sessionRoom) clearActiveTurnLocked() {
	r.activeReqID = ""
	r.activeCancel = nil
	r.activeSource = ""
	r.activeTask = ""
	r.activeStartedAt = time.Time{}
	r.activePhase = ""
	r.activeToolOrder = nil
	r.activeToolNames = nil
}

func (r *sessionRoom) markCancellingLocked() {
	if r.activeReqID != "" {
		r.activePhase = api.TurnPhaseCancelling
	}
}

func (r *sessionRoom) observeTurnRecordLocked(reqID string, rec engine.Record) {
	if r.activeReqID == "" || (reqID != "" && reqID != r.activeReqID) || r.activePhase == api.TurnPhaseCancelling {
		return
	}
	switch rec.Type {
	case engine.RecDelta:
		if rec.Msg == nil || (rec.Msg.Role != "" && rec.Msg.Role != model.RoleAssistant) || len(r.activeToolOrder) > 0 {
			return
		}
		if rec.Msg.Content != "" {
			r.activePhase = api.TurnPhaseResponding
		} else if rec.Msg.ReasoningContent != "" {
			r.activePhase = api.TurnPhaseThinking
		}
	case engine.RecMessage:
		if rec.Msg == nil {
			return
		}
		switch rec.Msg.Role {
		case model.RoleAssistant:
			if len(rec.Msg.ToolCalls) > 0 {
				if r.activeToolNames == nil {
					r.activeToolNames = make(map[string]string, len(rec.Msg.ToolCalls))
				}
				for i, call := range rec.Msg.ToolCalls {
					id := strings.TrimSpace(call.ID)
					if id == "" {
						id = fmt.Sprintf("call-%d", i+1)
					}
					name := strings.TrimSpace(call.Function.Name)
					if name == "" {
						name = "tool"
					}
					if _, exists := r.activeToolNames[id]; !exists {
						r.activeToolOrder = append(r.activeToolOrder, id)
					}
					r.activeToolNames[id] = name
				}
				r.activePhase = api.TurnPhaseToolRunning
				return
			}
			if len(r.activeToolOrder) == 0 {
				if strings.TrimSpace(rec.Msg.Content) != "" {
					r.activePhase = api.TurnPhaseResponding
				} else if strings.TrimSpace(rec.Msg.ReasoningContent) != "" {
					r.activePhase = api.TurnPhaseThinking
				}
			}
		case model.RoleTool:
			id := strings.TrimSpace(rec.Msg.ToolID)
			if id != "" && r.activeToolNames != nil {
				delete(r.activeToolNames, id)
				r.activeToolOrder = slices.DeleteFunc(r.activeToolOrder, func(existing string) bool {
					return existing == id
				})
			}
			if len(r.activeToolOrder) == 0 {
				r.activePhase = api.TurnPhaseWaitingModel
			} else {
				r.activePhase = api.TurnPhaseToolRunning
			}
		}
	case engine.RecWarn:
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rec.Text)), "retrying in ") {
			r.activeToolOrder = nil
			r.activeToolNames = nil
			r.activePhase = api.TurnPhaseRetrying
		}
	}
}

func (r *sessionRoom) activeToolNamesSnapshotLocked() []string {
	if len(r.activeToolOrder) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.activeToolOrder))
	for _, id := range r.activeToolOrder {
		if name := r.activeToolNames[id]; name != "" {
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (r *sessionRoom) todoProgressSnapshotLocked() *api.RoomTodoProgress {
	items := r.todosSnapshotLocked()
	if len(items) == 0 {
		return nil
	}
	prog := &api.RoomTodoProgress{Total: len(items)}
	for _, it := range items {
		switch it.Status {
		case api.TodoCompleted:
			prog.Completed++
		case api.TodoInProgress:
			if prog.InProgress == "" {
				label := strings.TrimSpace(it.ActiveForm)
				if label == "" {
					label = strings.TrimSpace(it.Content)
				}
				prog.InProgress = compactStatusRunes(label, 100)
			}
		}
	}
	return prog
}

func compactStatusRunes(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 || s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes]) + "…"
}

// enqueueQueuedLocked 在不超过上限时追加一条待发输入（须持有 r.mu）。
func (r *sessionRoom) enqueueQueuedLocked(line string) bool {
	if len(r.queued) >= maxQueuedInputs {
		return false
	}
	r.queued = append(r.queued, line)
	r.queuedPaused = false
	r.lastActive = time.Now()
	return true
}

// popLastQueuedLocked 弹出队尾一条待发输入（须持有 r.mu）。
func (r *sessionRoom) popLastQueuedLocked() (string, bool) {
	n := len(r.queued)
	if n == 0 {
		return "", false
	}
	text := r.queued[n-1]
	r.queued = r.queued[:n-1]
	if len(r.queued) == 0 {
		r.queuedPaused = false
	}
	r.lastActive = time.Now()
	return text, true
}

// drainQueuedLocked 取出并清空全部待发输入（须持有 r.mu）。
func (r *sessionRoom) drainQueuedLocked() []string {
	if len(r.queued) == 0 {
		r.queuedPaused = false
		return nil
	}
	out := slices.Clone(r.queued)
	r.queued = nil
	r.queuedPaused = false
	r.lastActive = time.Now()
	return out
}

// drainQueuedToInflightLocked 取出待发输入并记入 inflightSteer 备份（须持有 r.mu）；
// 若失败轮残留草稿处于暂停态则不参与 steer。
func (r *sessionRoom) drainQueuedToInflightLocked() []string {
	if len(r.queued) == 0 || r.queuedPaused {
		return nil
	}
	out := slices.Clone(r.queued)
	r.inflightSteer = append(r.inflightSteer, out...)
	r.queued = nil
	r.lastActive = time.Now()
	return out
}

// clearInflightSteerLocked 清除已确认消费或无需保留的 inflightSteer（须持有 r.mu）。
func (r *sessionRoom) clearInflightSteerLocked() {
	r.inflightSteer = nil
}

// restoreInflightSteerLocked 将未确认消费的 inflightSteer 放回队头（须持有 r.mu），返回是否有消息被恢复。
func (r *sessionRoom) restoreInflightSteerLocked() bool {
	if len(r.inflightSteer) == 0 {
		return false
	}
	restored := make([]string, 0, len(r.inflightSteer)+len(r.queued))
	restored = append(restored, r.inflightSteer...)
	restored = append(restored, r.queued...)
	r.queued = restored
	r.inflightSteer = nil
	r.lastActive = time.Now()
	return true
}

// clearQueuedLocked 清空待发队列及在途 steer 备份（须持有 r.mu）。
func (r *sessionRoom) clearQueuedLocked() {
	r.queued = nil
	r.queuedPaused = false
	r.inflightSteer = nil
}

// enqueueWorkerEventLocked 在不超过上限且未重复的前提下追加异步 Worker 终态事件（须持有 r.mu）。
func (r *sessionRoom) enqueueWorkerEventLocked(ev engine.TaskRunEvent) bool {
	id := strings.TrimSpace(ev.RunID)
	if id == "" {
		return false
	}
	ev.RunID = id
	for _, existing := range r.workerEvents {
		if existing.RunID == id {
			return false
		}
	}
	for _, existing := range r.inflightWorker {
		if existing.RunID == id {
			return false
		}
	}
	if len(r.workerEvents) >= maxWorkerEvents {
		return false
	}
	r.workerEvents = append(r.workerEvents, ev)
	r.lastActive = time.Now()
	return true
}

// dismissWorkerEventLocked 按 runID 从尚未消费的 workerEvents 中移除指定项（须持有 r.mu）。
func (r *sessionRoom) dismissWorkerEventLocked(runID string) bool {
	id := strings.TrimSpace(runID)
	if id == "" || len(r.workerEvents) == 0 {
		return false
	}
	idx := -1
	for i, ev := range r.workerEvents {
		if ev.RunID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	r.workerEvents = slices.Delete(r.workerEvents, idx, idx+1)
	if len(r.workerEvents) == 0 {
		r.workerEvents = nil
	}
	r.lastActive = time.Now()
	return true
}

// drainWorkerEventsToInflightLocked 取出待注入 Worker 终态事件并记入 inflightWorker 备份（须持有 r.mu）。
func (r *sessionRoom) drainWorkerEventsToInflightLocked() []engine.TaskRunEvent {
	if len(r.workerEvents) == 0 {
		return nil
	}
	out := slices.Clone(r.workerEvents)
	r.inflightWorker = append(r.inflightWorker, out...)
	r.workerEvents = nil
	r.lastActive = time.Now()
	return out
}

// clearInflightWorkerLocked 清除已确认消费或无需保留的 inflightWorker（须持有 r.mu）。
func (r *sessionRoom) clearInflightWorkerLocked() {
	r.inflightWorker = nil
}

// restoreInflightWorkerLocked 将未确认消费的 inflightWorker 按 RunID 去重放回队头（须持有 r.mu）。
func (r *sessionRoom) restoreInflightWorkerLocked() bool {
	if len(r.inflightWorker) == 0 {
		return false
	}
	seen := make(map[string]bool, len(r.inflightWorker)+len(r.workerEvents))
	restored := make([]engine.TaskRunEvent, 0, len(r.inflightWorker)+len(r.workerEvents))
	for _, ev := range r.inflightWorker {
		if !seen[ev.RunID] {
			seen[ev.RunID] = true
			restored = append(restored, ev)
		}
	}
	for _, ev := range r.workerEvents {
		if !seen[ev.RunID] {
			seen[ev.RunID] = true
			restored = append(restored, ev)
		}
	}
	r.workerEvents = restored
	r.inflightWorker = nil
	r.lastActive = time.Now()
	return true
}

// drainWorkerEventsLocked 取出并清空全部待注入 Worker 终态事件（须持有 r.mu）。
func (r *sessionRoom) drainWorkerEventsLocked() []engine.TaskRunEvent {
	if len(r.workerEvents) == 0 {
		return nil
	}
	out := slices.Clone(r.workerEvents)
	r.workerEvents = nil
	r.lastActive = time.Now()
	return out
}

// clearWorkerEventsLocked 清空待注入 Worker 终态事件与在途备份（须持有 r.mu）。
func (r *sessionRoom) clearWorkerEventsLocked() {
	r.workerEvents = nil
	r.inflightWorker = nil
}

// enqueueDeferredLocked 在不超过上限时追加一条后台顺延触发消息（须持有 r.mu）。
func (r *sessionRoom) enqueueDeferredLocked(line string) bool {
	if len(r.deferred) >= maxDeferredInputs {
		return false
	}
	r.deferred = append(r.deferred, line)
	r.lastActive = time.Now()
	return true
}

// popFirstDeferredLocked 按 FIFO 弹出队头一条后台顺延触发消息（须持有 r.mu）。
func (r *sessionRoom) popFirstDeferredLocked() (string, bool) {
	if len(r.deferred) == 0 {
		return "", false
	}
	text := r.deferred[0]
	r.deferred = r.deferred[1:]
	if len(r.deferred) == 0 {
		r.deferred = nil
	}
	r.lastActive = time.Now()
	return text, true
}

// clearDeferredLocked 清空后台顺延队列（须持有 r.mu）。
func (r *sessionRoom) clearDeferredLocked() {
	r.deferred = nil
}

func (r *sessionRoom) deferredCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.deferred)
}

func (r *sessionRoom) roomStateLocked(reset bool) *api.RoomState {
	return &api.RoomState{
		Running:  r.activeReqID != "",
		Queued:   slices.Clone(r.queued),
		Deferred: len(r.deferred),
		Reset:    reset,
	}
}

func (r *sessionRoom) queuedSnapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queued) == 0 {
		return nil
	}
	return slices.Clone(r.queued)
}
