package engine

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

const (
	RecDelta   = "delta"
	RecMessage = "message"
	RecUser    = "user"
	RecSystem  = "system"
	RecWarn    = "warn"
	RecError   = "error"
	RecSummary = "summary"
)

const (
	NoticeNone    = "none"
	NoticeSuccess = "success"
	NoticeWarning = "warning"

	NoticeCodeSessionDBDirFailed   = "session_db_dir_failed"
	NoticeCodeSessionServiceFailed = "session_service_failed"
)

// ErrEngineNotReady 表示引擎尚未完成初始化或运行时服务未就绪。
var ErrEngineNotReady = errors.New("engine is not ready")

// ErrSessionNotFound 表示目标会话在持久化存储中不存在（区别于读取失败）。
var ErrSessionNotFound = errors.New("session does not exist")

// EventScope 标识回调事件所属的会话与请求上下文。
type EventScope struct {
	UserID    string
	SessionID string
	RequestID string
}

// Record 描述引擎向 Gateway 发出的单条会话时间线记录。
type Record struct {
	Type string
	Msg  *model.Message
	Text string
	Cmd  string
}

// Notice 表示引擎产生的结构化运行期通知，展示文案与过期策略由下游决定。
type Notice struct {
	Kind   string            `json:"kind"`
	Code   string            `json:"code,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	Source string            `json:"source,omitempty"`
	SetAt  time.Time         `json:"setAt"`
}

// SkillItem 描述技能命令与说明。
type SkillItem struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// RuntimeInfo 描述引擎当前的环境与能力统计（原始值，不做展示格式化）。
type RuntimeInfo struct {
	Model         string
	ContextWindow int
	Endpoint      string
	WorkDir       string
	Tools         int
	Skills        int
	MCP           int
}

// SessionMeta 描述持久化会话列表的元数据（原始未截断文本与时间戳）。
type SessionMeta struct {
	ID        string
	FirstText string
	UpdatedAt time.Time
	Workspace string
}

// SessionSnapshot 描述恢复会话时加载的完整历史记录与待办清单快照。
type SessionSnapshot struct {
	ID      string
	Records []Record
	Todos   []todo.Item
}

// TurnRequest 描述发起单轮执行的参数。
type TurnRequest struct {
	UserID    string
	SessionID string
	RequestID string
	Prompt    string
}

// TurnOutcome 描述单轮执行的终态结果。
type TurnOutcome string

const (
	TurnOutcomeCompleted TurnOutcome = "completed"
	TurnOutcomeCancelled TurnOutcome = "cancelled"
	TurnOutcomeFailed    TurnOutcome = "failed"
)

// EngineSink 定义引擎向上层（Gateway）推送领域记录、快照与通知的唯一回调契约。
type EngineSink interface {
	OnRecord(scope EventScope, rec Record)
	OnDiscardDeltas(scope EventScope)
	OnTodoSnapshot(scope EventScope, items []todo.Item)
	OnNotice(scope EventScope, n Notice)
}

// SteerSink 是 EngineSink 的可选扩展接口，供上层（Gateway）在安全边界提供排队用户输入并接收消费/回滚通知。
type SteerSink interface {
	DrainSteer(scope EventScope) []string
	OnSteerConsumed(scope EventScope)
	RestoreSteer(scope EventScope)
}

// TaskRunSink 是 EngineSink 的可选扩展接口，供上层（Gateway）管理异步 Worker 终态事件缓冲与主动唤醒。
type TaskRunSink interface {
	OnTaskRunCompleted(scope EventScope, ev TaskRunEvent)
	DismissTaskRunEvent(scope EventScope, runID string)
	DrainWorkerEvents(scope EventScope) []TaskRunEvent
	OnWorkerEventsConsumed(scope EventScope)
	RestoreWorkerEvents(scope EventScope)
}

type sinkHolder struct {
	ptr atomic.Pointer[EngineSink]
}

func (h *sinkHolder) set(s EngineSink) {
	if s == nil {
		h.ptr.Store(nil)
		return
	}
	h.ptr.Store(&s)
}

func (h *sinkHolder) load() EngineSink {
	p := h.ptr.Load()
	if p == nil {
		return nil
	}
	return *p
}

func (h *sinkHolder) emitRecord(scope EventScope, rec Record) {
	s := h.load()
	if s == nil {
		return
	}
	s.OnRecord(scope, cloneRecord(rec))
}

func (h *sinkHolder) emitTyped(scope EventScope, typ, text string) {
	h.emitRecord(scope, Record{Type: typ, Text: text})
}

func (h *sinkHolder) emitMessage(scope EventScope, typ string, msg model.Message) {
	h.emitRecord(scope, Record{Type: typ, Msg: &msg})
}

func (h *sinkHolder) emitDiscardDeltas(scope EventScope) {
	s := h.load()
	if s == nil {
		return
	}
	s.OnDiscardDeltas(scope)
}

func (h *sinkHolder) emitTodo(scope EventScope, items []todo.Item) {
	s := h.load()
	if s == nil {
		return
	}
	s.OnTodoSnapshot(scope, slices.Clone(items))
}

func (h *sinkHolder) emitNotice(scope EventScope, n Notice) {
	s := h.load()
	if s == nil {
		return
	}
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	if len(n.Params) == 0 {
		n.Params = nil
	} else {
		n.Params = maps.Clone(n.Params)
	}
	s.OnNotice(scope, n)
}

func (h *sinkHolder) drainSteer(scope EventScope) []string {
	ss, ok := h.load().(SteerSink)
	if !ok {
		return nil
	}
	return ss.DrainSteer(scope)
}

func (h *sinkHolder) emitSteerConsumed(scope EventScope) {
	ss, ok := h.load().(SteerSink)
	if !ok {
		return
	}
	ss.OnSteerConsumed(scope)
}

func (h *sinkHolder) restoreSteer(scope EventScope) {
	ss, ok := h.load().(SteerSink)
	if !ok {
		return
	}
	ss.RestoreSteer(scope)
}

func (h *sinkHolder) emitTaskRunCompleted(scope EventScope, ev TaskRunEvent) {
	ts, ok := h.load().(TaskRunSink)
	if !ok {
		return
	}
	ts.OnTaskRunCompleted(scope, ev)
}

func (h *sinkHolder) dismissTaskRunEvent(scope EventScope, runID string) {
	ts, ok := h.load().(TaskRunSink)
	if !ok {
		return
	}
	ts.DismissTaskRunEvent(scope, runID)
}

func (h *sinkHolder) drainWorkerEvents(scope EventScope) []TaskRunEvent {
	ts, ok := h.load().(TaskRunSink)
	if !ok {
		return nil
	}
	return ts.DrainWorkerEvents(scope)
}

func (h *sinkHolder) emitWorkerEventsConsumed(scope EventScope) {
	ts, ok := h.load().(TaskRunSink)
	if !ok {
		return
	}
	ts.OnWorkerEventsConsumed(scope)
}

func (h *sinkHolder) restoreWorkerEvents(scope EventScope) {
	ts, ok := h.load().(TaskRunSink)
	if !ok {
		return
	}
	ts.RestoreWorkerEvents(scope)
}

// emitChoice 将模型响应 choice 清洗（统一解析内部信封标记）后按流式或定稿形式推送至 sink。
func (h *sinkHolder) emitChoice(scope EventScope, choice model.Choice, isPartial, stream bool) {
	if h.load() == nil {
		return
	}
	if choice.Message.Role == model.RoleUser {
		if !isPartial {
			for _, rec := range ParseUserMessage(choice.Message.Content).Records {
				h.emitRecord(scope, rec)
			}
		}
		return
	}
	// reasoning 一律输出，不做展示过滤：实时与 /resume 重放共用同一条路径。
	if stream {
		d := choice.Delta
		if d.Content != "" || d.ReasoningContent != "" || len(d.ToolCalls) != 0 || d.Role == model.RoleTool {
			h.emitMessage(scope, RecDelta, d)
		}
	}
	if !isPartial {
		m := choice.Message
		if strings.TrimSpace(m.Content) != "" || len(m.ToolCalls) != 0 || m.Role == model.RoleTool {
			h.emitMessage(scope, RecMessage, m)
		}
	}
}

func cloneRecord(rec Record) Record {
	if rec.Msg != nil {
		m := cloneMessage(*rec.Msg)
		rec.Msg = &m
	}
	return rec
}

// cloneMessage 复制消息的可变容器；记录发布后按不可变对象处理。
func cloneMessage(m model.Message) model.Message {
	out := m
	out.ContentParts = slices.Clone(m.ContentParts)
	out.ToolCalls = slices.Clone(m.ToolCalls)
	for i := range out.ToolCalls {
		out.ToolCalls[i].Function.Arguments = slices.Clone(m.ToolCalls[i].Function.Arguments)
		if m.ToolCalls[i].Index != nil {
			index := *m.ToolCalls[i].Index
			out.ToolCalls[i].Index = &index
		}
		out.ToolCalls[i].ExtraFields = maps.Clone(m.ToolCalls[i].ExtraFields)
	}
	return out
}

// isHiddenUserRecord 判断 user 消息是否为纯隐藏的内部注入标记（无任何展示记录）。
func isHiddenUserRecord(msg model.Message) bool {
	return msg.Role == model.RoleUser && len(ParseUserMessage(msg.Content).Records) == 0
}
