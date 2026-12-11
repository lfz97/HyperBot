package engine

import (
	"context"
	"encoding/json"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/model"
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
	Fatal   *Fatal `json:"fatal"`
}

// SkillItem 描述技能命令与说明。
type SkillItem struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// notice 表示瞬时通知槽位。展示文案由 TUI 拼装。
type notice struct {
	Kind   string            `json:"kind"`
	Code   string            `json:"code,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	Source string            `json:"source,omitempty"`
	SetAt  time.Time         `json:"setAt"`
}

// wireRecord 是 EngineView 的消息日志协议；内部记录统一在此转换为 JSON。
type wireRecord struct {
	Type string         `json:"type"`
	Msg  *model.Message `json:"msg,omitempty"`
	Text string         `json:"text,omitempty"`
	Cmd  string         `json:"cmd,omitempty"`
}

func marshalRecord(rec record) string {
	b, err := json.Marshal(wireRecord{
		Type: rec.typ,
		Msg:  rec.msg,
		Text: rec.text,
		Cmd:  rec.cmd,
	})
	if err != nil {
		return ""
	}
	return string(b)
}

// Version 返回消息日志的单调递增版本号。
func (e *Engine) Version() uint64 { return e.view.currentVersion() }

// Records 返回当前全部 JSON 格式消息日志的拷贝。
func (e *Engine) Records() []string {
	records := e.view.recordsSnapshot()
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, marshalRecord(rec))
	}
	return out
}

// RunStateJSON 返回运行状态快照的 JSON 字符串。
func (e *Engine) RunStateJSON() string {
	rs := RunState{Running: e.turns.isRunning(), Fatal: e.view.fatalSnapshot()}
	b, err := json.Marshal(rs)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// NoticeJSON 返回当前通知槽位状态的 JSON 字符串。
func (e *Engine) NoticeJSON() string {
	b, err := json.Marshal(e.view.noticeSnapshot())
	if err != nil {
		return "{}"
	}
	return string(b)
}

// FirstStartupJSON 返回启动状态及首次配置预填字段的 JSON 字符串。
func (e *Engine) FirstStartupJSON() string {
	state, fields := e.view.firstStartupSnapshot()
	b, err := json.Marshal(struct {
		State  string            `json:"state"`
		Fields map[string]string `json:"fields,omitempty"`
	}{state, fields})
	if err != nil {
		return `{"state":"` + state + `"}`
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
	info, ok := e.view.startupSnapshot()
	if !ok {
		return "", false
	}
	b, err := json.Marshal(info)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// TodoJSON 返回当前待办清单快照（来源：session state 的 todo_write 状态）。
func (e *Engine) TodoJSON() string {
	version := e.Version()
	if js, ok := e.view.cachedTodo(version); ok {
		return js
	}

	items := e.readTodos()
	js := "[]"
	snapshot := ""
	if len(items) > 0 {
		if b, err := json.Marshal(items); err == nil {
			snapshot = string(b)
			js = snapshot
		}
	}
	dismissed := e.view.takeTodoDismiss(snapshot, allTodosCompleted(items))
	if snapshot != "" && dismissed == snapshot && allTodosCompleted(items) {
		js = "[]"
	}

	e.view.cacheTodo(version, js)
	return js
}

// readTodos 从会话状态读取当前待办清单；运行期外也能读到最近一次写入。
func (e *Engine) readTodos() []todo.Item {
	cfg := e.runtime.config.snapshot()
	if cfg == nil || e.runtime.sessionService == nil || e.runtime.agentRunner == nil {
		return nil
	}
	key := session.Key{
		AppName:   e.runtime.agentName,
		UserID:    cfg.User.UserID,
		SessionID: e.runtime.agentRunner.SessionId,
	}
	sess, err := e.runtime.sessionService.GetSession(context.Background(), key)
	if err != nil || sess == nil {
		return nil
	}
	items, err := todo.GetTodos(sess, "")
	if err != nil {
		return nil
	}
	return items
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
	skills := e.view.skillsSnapshot()
	if skills == nil {
		return "[]"
	}
	b, err := json.Marshal(skills)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// SubmitInput 在空闲时提交用户输入并异步启动一轮对话，空输入或忙碌时返回 false。
func (e *Engine) SubmitInput(line string) bool { return e.submit(line) }

// Interrupt 在运行期取消当前轮次，空闲时返回 false。
func (e *Engine) Interrupt() bool { return e.interrupt() }

// ResumeItem 描述会话恢复列表中的单个会话条目。
type ResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
}
