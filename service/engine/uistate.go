package engine

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"trpc.group/trpc-go/trpc-agent-go/session"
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
	BootBooting      = "booting"
	BootConfigNeeded = "config"
	BootReady        = "ready"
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

// Fatal 描述触发退出的进程终态错误。
type Fatal struct {
	Text string `json:"text"`
}

// RunState 描述暴露给 UI 的引擎运行状态快照。
type RunState struct {
	Running bool   `json:"running"`
	Fatal   *Fatal `json:"fatal"` // 非 nil 表示进程应退出
}

// SkillItem 描述技能命令与说明。
type SkillItem struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// notice 表示瞬时通知槽位。Code/Params 是结构化原因，展示文案由 TUI 拼装；
// SetAt 供消费端计算展示 TTL。
type notice struct {
	Kind   string            `json:"kind"`
	Code   string            `json:"code,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	Source string            `json:"source,omitempty"`
	SetAt  time.Time         `json:"setAt"`
}

// Version 返回消息日志的单调递增版本号。
func (e *Engine) Version() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.version
}

// Records 返回当前全部 JSON 格式消息日志的拷贝。
func (e *Engine) Records() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.records...)
}

// RunStateJSON 返回运行状态快照的 JSON 字符串。
func (e *Engine) RunStateJSON() string {
	e.mu.Lock()
	rs := RunState{
		Running: e.runState.Running,
		Fatal:   e.runState.Fatal,
	}
	e.mu.Unlock()
	b, err := json.Marshal(rs)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// NoticeJSON 返回当前通知槽位状态的 JSON 字符串。
func (e *Engine) NoticeJSON() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, err := json.Marshal(e.notice)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// FirstStartupJSON 返回启动状态及首次配置预填字段的 JSON 字符串。
func (e *Engine) FirstStartupJSON() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, err := json.Marshal(struct {
		State  string            `json:"state"`
		Fields map[string]string `json:"fields,omitempty"`
	}{e.bootState, e.firstStartupFields})
	if err != nil {
		return `{"state":"` + e.bootState + `"}`
	}
	return string(b)
}

// StartupInfo 描述启动横幅展示的环境与会话摘要（排版由 TUI 决定）。
type StartupInfo struct {
	Model         string `json:"model"`
	ContextWindow int    `json:"contextWindow"`
	Endpoint      string `json:"endpoint"`
	CWD           string `json:"cwd"`
	Tools         int    `json:"tools"`
	Skills        int    `json:"skills"`
	MCP           int    `json:"mcp"`
	Session       string `json:"session"`
}

// StartupInfoJSON 返回启动横幅数据的 JSON 与就绪标记。
func (e *Engine) StartupInfoJSON() (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.startupOK {
		return "", false
	}
	b, err := json.Marshal(e.startup)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// TodoJSON 返回当前待办清单快照（来源：session state 的 todo_write 状态）。
// 全部完成的清单在用户提交下一条输入后隐藏，由引擎统一决定可见性。
func (e *Engine) TodoJSON() string {
	v := e.Version()
	e.mu.Lock()
	if e.todoCacheVersion == v {
		js := e.todoCacheJSON
		e.mu.Unlock()
		return js
	}
	e.mu.Unlock()

	items := e.readTodos()
	var dismissed string
	e.mu.Lock()
	if e.todoDismissWanted {
		e.todoDismissWanted = false
		if len(items) > 0 && allTodosCompleted(items) {
			if b, err := json.Marshal(items); err == nil {
				e.todoDismissed = string(b)
			}
		}
	}
	dismissed = e.todoDismissed
	e.mu.Unlock()

	js := "[]"
	snapshot := ""
	if len(items) > 0 {
		if b, err := json.Marshal(items); err == nil {
			snapshot = string(b)
			js = snapshot
		}
	}
	if snapshot != "" && dismissed == snapshot && allTodosCompleted(items) {
		js = "[]"
	}

	e.mu.Lock()
	e.todoCacheVersion = v
	e.todoCacheJSON = js
	e.mu.Unlock()
	return js
}

// readTodos 从会话状态读取当前待办清单；运行期外也能读到最近一次写入。
func (e *Engine) readTodos() []todo.Item {
	cfg := e.config.snapshot()
	if cfg == nil || (*e).SessionService_p == nil || (*e).AgentRunner_p == nil {
		return nil
	}
	key := session.Key{
		AppName:   (*e).Agentname,
		UserID:    cfg.User.UserID,
		SessionID: (*(*e).AgentRunner_p).SessionId,
	}
	sess, err := (*e).SessionService_p.GetSession(context.Background(), key)
	if err != nil || sess == nil {
		return nil
	}
	items, err := todo.GetTodos(sess, "")
	if err != nil {
		return nil
	}
	return items
}

// requestTodoDismiss 在用户提交新输入时置位"已完成的清单应隐藏"请求。
// 真正的快照在 TodoJSON（pull goroutine）里生成，避免在 UI 线程读会话库。
// 只影响展示、不改 session：模型侧看到的清单状态不受展示策略影响。
func (e *Engine) requestTodoDismiss() {
	e.mu.Lock()
	e.todoDismissWanted = true
	e.mu.Unlock()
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

// SkillItemsJSON 返回技能帮助项列表的 JSON 字符串。
func (e *Engine) SkillItemsJSON() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.skills == nil {
		return "[]" // nil 切片会序列化成 null，契约要求空列表返回 []
	}
	b, err := json.Marshal(e.skills)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// SubmitInput 在空闲时提交用户输入并异步启动一轮对话，空输入或忙碌时返回 false。
func (e *Engine) SubmitInput(line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	if !e.beginTurn() {
		return false
	}
	e.startTurn(line)
	return true
}

// startTurn 在已占坑的前提下启动一轮 turn（记录输入、重建重试控制器、派发 goroutine）。
func (e *Engine) startTurn(line string) {
	// 必须在占坑后、启动 turn goroutine 前同步重建重试控制器，防止间隙内 Esc 写入旧控制器
	e.newTurnRetry()
	(*e).appendTyped(RecUser, line)
	e.requestTodoDismiss()
	// 同步分配并记录 requestID，确保提交后可立即响应 Interrupt
	reqID := uuid.NewString()
	(*e).setCurRequestID(reqID)
	go func() {
		defer e.turnWG.Done()
		e.turn(line, reqID)
	}()
}

// Interrupt 在运行期记录取消意图并尝试取消当前活跃 run，空闲时返回 false。
func (e *Engine) Interrupt() bool {
	e.mu.Lock()
	if !e.runState.Running {
		e.mu.Unlock()
		return false
	}
	// 无条件置位取消意图，兜底取消落在空窗期或事件流被截断的情况
	e.retry.cancelRequested = true
	id := e.curRequestID
	cancel := e.runCancel
	e.mu.Unlock()

	// 取消整轮 ctx：即便 Runner.Cancel 落在注册空窗期，Run 也会立即返回
	if cancel != nil {
		cancel()
	}
	if id != "" && (*e).AgentRunner_p != nil && (*(*e).AgentRunner_p).Runner != nil {
		(*(*e).AgentRunner_p).Runner.Cancel(id)
	}
	return true
}

// ResumeItem 描述会话恢复列表中的单个会话条目。
type ResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
}
