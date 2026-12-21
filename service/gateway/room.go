package gateway

import (
	"context"
	"slices"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

const maxQueuedInputs = 3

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
// 锁序约束：任何同时持有 Gateway.mu 与 sessionRoom.mu 的路径必须先锁 Gateway.mu，再锁 sessionRoom.mu。
type sessionRoom struct {
	mu sync.Mutex

	records       []api.Record
	version       uint64
	notice        noticeSlot
	todos         []todo.Item
	todoDismissed bool

	queued        []string
	inflightSteer []string

	activeReqID  string
	activeCancel context.CancelFunc
	sessionOp    bool
}

func newSessionRoom(ver uint64) *sessionRoom {
	return &sessionRoom{
		version: ver,
		records: []api.Record{},
		notice:  noticeSlot{current: engine.Notice{Kind: engine.NoticeNone}},
	}
}

func (r *sessionRoom) appendRecord(rec engine.Record, nextVer uint64) {
	r.mu.Lock()
	r.appendRecordLocked(rec, nextVer)
	r.mu.Unlock()
}

func (r *sessionRoom) appendRecordLocked(rec engine.Record, nextVer uint64) {
	r.records = append(r.records, toAPIRecord(rec))
	r.version = nextVer
}

func (r *sessionRoom) discardTrailingDeltas(nextVer uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	trimmed := len(r.records)
	for trimmed > 0 && r.records[trimmed-1].Type == api.RecDelta {
		trimmed--
	}
	if trimmed == len(r.records) {
		return false
	}
	r.records = r.records[:trimmed]
	r.version = nextVer
	return true
}

func (r *sessionRoom) clearRecordsLocked(nextVer uint64) {
	r.records = []api.Record{}
	r.version = nextVer
}

func (r *sessionRoom) hydrate(records []engine.Record, todos []todo.Item, nextVer uint64) {
	r.mu.Lock()
	r.hydrateLocked(records, todos, nextVer)
	r.mu.Unlock()
}

func (r *sessionRoom) hydrateLocked(records []engine.Record, todos []todo.Item, nextVer uint64) {
	cp := make([]api.Record, len(records))
	for i, rec := range records {
		cp[i] = toAPIRecord(rec)
	}
	r.records = cp
	r.storeTodoLocked(todos)
	r.clearQueuedLocked()
	r.version = nextVer
}

func (r *sessionRoom) storeTodo(items []todo.Item) {
	r.mu.Lock()
	r.storeTodoLocked(items)
	r.mu.Unlock()
}

func (r *sessionRoom) storeTodoLocked(items []todo.Item) {
	r.todos = slices.Clone(items)
	r.todoDismissed = false
}

// requestTodoDismissLocked 在用户提交新输入时将“全部完成”的清单快照标记为隐藏。
// 只影响展示策略，不触碰持久化会话状态；返回本次是否新触发了隐藏状态切换。
func (r *sessionRoom) requestTodoDismissLocked() bool {
	if !r.todoDismissed && allTodosCompleted(r.todos) {
		r.todoDismissed = true
		return true
	}
	return false
}

func (r *sessionRoom) todosSnapshotLocked() []api.TodoItem {
	if len(r.todos) == 0 || r.todoDismissed {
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

func (r *sessionRoom) applyNotice(n engine.Notice) {
	r.mu.Lock()
	r.applyNoticeLocked(n)
	r.mu.Unlock()
}

func (r *sessionRoom) applyNoticeLocked(n engine.Notice) {
	r.notice.apply(n)
}

func (r *sessionRoom) recordsSnapshot() []api.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

func (r *sessionRoom) versionSnapshot() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.version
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

// enqueueQueuedLocked 在不超过上限时追加一条待发输入（须持有 r.mu）。
func (r *sessionRoom) enqueueQueuedLocked(line string) bool {
	if len(r.queued) >= maxQueuedInputs {
		return false
	}
	r.queued = append(r.queued, line)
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
	return text, true
}

// drainQueuedLocked 取出并清空全部待发输入（须持有 r.mu）。
func (r *sessionRoom) drainQueuedLocked() []string {
	if len(r.queued) == 0 {
		return nil
	}
	out := slices.Clone(r.queued)
	r.queued = nil
	return out
}

// drainQueuedToInflightLocked 取出待发输入并记入 inflightSteer 备份（须持有 r.mu）。
func (r *sessionRoom) drainQueuedToInflightLocked() []string {
	if len(r.queued) == 0 {
		return nil
	}
	out := slices.Clone(r.queued)
	r.inflightSteer = append(r.inflightSteer, out...)
	r.queued = nil
	return out
}

// clearInflightSteerLocked 清除已确认消费或无需保留的 inflightSteer（须持有 r.mu）。
func (r *sessionRoom) clearInflightSteerLocked() {
	r.inflightSteer = nil
}

// restoreInflightSteerLocked 将未确认消费的 inflightSteer 放回队头（须持有 r.mu）。
func (r *sessionRoom) restoreInflightSteerLocked() {
	if len(r.inflightSteer) == 0 {
		return
	}
	restored := make([]string, 0, len(r.inflightSteer)+len(r.queued))
	restored = append(restored, r.inflightSteer...)
	restored = append(restored, r.queued...)
	r.queued = restored
	r.inflightSteer = nil
}

// clearQueuedLocked 清空待发队列及在途 steer 备份（须持有 r.mu）。
func (r *sessionRoom) clearQueuedLocked() {
	r.queued = nil
	r.inflightSteer = nil
}

func (r *sessionRoom) queuedSnapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queued) == 0 {
		return nil
	}
	return slices.Clone(r.queued)
}
