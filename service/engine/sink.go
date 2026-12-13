package engine

import (
	"errors"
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
	RecSlash   = "slash"
	RecWarn    = "warn"
	RecError   = "error"
	RecSummary = "summary"
)

const (
	NoticeNone            = "none"
	NoticeNewConversation = "new_conversation"
	NoticeCancelled       = "cancelled"
	NoticeSuccess         = "success"
	NoticeWarning         = "warning"
	NoticeClear           = "cleared"

	NoticeSourceTaskRun = "taskrun_guard"
)

// ErrEngineNotReady 表示引擎尚未完成初始化或运行时服务未就绪。
var ErrEngineNotReady = errors.New("engine is not ready")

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
	CWD           string
	Tools         int
	Skills        int
	MCP           int
}

// SessionMeta 描述持久化会话列表的元数据（原始未截断文本与时间戳）。
type SessionMeta struct {
	ID        string
	FirstText string
	UpdatedAt time.Time
}

// SessionSnapshot 描述恢复会话时加载的完整历史记录与待办清单快照。
type SessionSnapshot struct {
	ID      string
	Records []Record
	Todos   []todo.Item
}

// TurnRequest 描述发起单轮执行的参数。
type TurnRequest struct {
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
	OnRecord(sessionID string, rec Record)
	OnDiscardDeltas(sessionID string)
	OnTodoSnapshot(sessionID string, items []todo.Item)
	OnNotice(sessionID string, n Notice)
}

type sinkHolder struct {
	ptr atomic.Pointer[EngineSink]
}

func (h *sinkHolder) set(s EngineSink) {
	if h == nil {
		return
	}
	if s == nil {
		h.ptr.Store(nil)
		return
	}
	h.ptr.Store(&s)
}

func (h *sinkHolder) load() EngineSink {
	if h == nil {
		return nil
	}
	p := h.ptr.Load()
	if p == nil {
		return nil
	}
	return *p
}

func (h *sinkHolder) emitRecord(sessionID string, rec Record) {
	s := h.load()
	if s == nil {
		return
	}
	s.OnRecord(sessionID, cloneRecord(rec))
}

func (h *sinkHolder) emitTyped(sessionID, typ, text string) {
	h.emitRecord(sessionID, Record{Type: typ, Text: text})
}

func (h *sinkHolder) emitMessage(sessionID, typ string, msg model.Message) {
	h.emitRecord(sessionID, Record{Type: typ, Msg: &msg})
}

func (h *sinkHolder) emitDiscardDeltas(sessionID string) {
	s := h.load()
	if s == nil {
		return
	}
	s.OnDiscardDeltas(sessionID)
}

func (h *sinkHolder) emitTodo(sessionID string, items []todo.Item) {
	s := h.load()
	if s == nil {
		return
	}
	var cp []todo.Item
	if items != nil {
		cp = append([]todo.Item(nil), items...)
	}
	s.OnTodoSnapshot(sessionID, cp)
}

func (h *sinkHolder) emitNotice(sessionID string, n Notice) {
	s := h.load()
	if s == nil {
		return
	}
	if n.SetAt.IsZero() {
		n.SetAt = time.Now()
	}
	n.Params = cloneParams(n.Params)
	s.OnNotice(sessionID, n)
}

// emitChoice 将模型响应 choice 清洗（过滤内部标记消息）后按流式或定稿形式推送至 sink。
func (h *sinkHolder) emitChoice(sessionID string, choice model.Choice, isPartial, stream bool) {
	if h.load() == nil {
		return
	}
	if isHiddenUserRecord(choice.Message) {
		return
	}
	// reasoning 一律输出，不做展示过滤：实时与 /resume 重放共用同一条路径。
	if stream {
		d := choice.Delta
		if d.Content != "" || d.ReasoningContent != "" || len(d.ToolCalls) != 0 || d.Role == model.RoleTool {
			h.emitMessage(sessionID, RecDelta, d)
		}
	}
	if !isPartial {
		m := choice.Message
		if strings.TrimSpace(m.Content) != "" || len(m.ToolCalls) != 0 || m.Role == model.RoleTool {
			h.emitMessage(sessionID, RecMessage, m)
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

func cloneParams(params map[string]string) map[string]string {
	if len(params) == 0 {
		return nil
	}
	cp := make(map[string]string, len(params))
	for k, v := range params {
		cp[k] = v
	}
	return cp
}

// cloneMessage 复制消息的可变容器；记录发布后按不可变对象处理。
func cloneMessage(m model.Message) model.Message {
	out := m
	out.ContentParts = append([]model.ContentPart(nil), m.ContentParts...)
	out.ToolCalls = append([]model.ToolCall(nil), m.ToolCalls...)
	for i := range out.ToolCalls {
		out.ToolCalls[i].Function.Arguments = append([]byte(nil), m.ToolCalls[i].Function.Arguments...)
		if m.ToolCalls[i].Index != nil {
			index := *m.ToolCalls[i].Index
			out.ToolCalls[i].Index = &index
		}
		if m.ToolCalls[i].ExtraFields != nil {
			out.ToolCalls[i].ExtraFields = make(map[string]any, len(m.ToolCalls[i].ExtraFields))
			for k, v := range m.ToolCalls[i].ExtraFields {
				out.ToolCalls[i].ExtraFields[k] = v
			}
		}
	}
	return out
}

// isHiddenUserRecord 判断 user 消息是否为内部注入的图片标记，应向外部隐藏。
func isHiddenUserRecord(msg model.Message) bool {
	return msg.Role == model.RoleUser && IsViewMarker(msg.Content)
}
