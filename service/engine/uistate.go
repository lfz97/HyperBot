package engine

import (
	"encoding/json"
	"strings"
	"time"

	"HyperBot/service/engine/tools"

	"github.com/google/uuid"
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

// notice 表示瞬时通知槽位，SetAt 供消费端计算展示 TTL。
type notice struct {
	Kind   string    `json:"kind"`
	Source string    `json:"source,omitempty"`
	Text   string    `json:"text"`
	SetAt  time.Time `json:"setAt"`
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

// StartupInfo 返回启动横幅信息行及其就绪标记。
func (e *Engine) StartupInfo() ([]string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.startup, e.startupOK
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

// ToolMappersJSON 返回工具参数与结果展示字段映射表的 JSON 字符串。
func (e *Engine) ToolMappersJSON() string {
	ms := tools.GetParamMapper()
	if ms == nil {
		return "[]"
	}
	b, err := json.Marshal(*ms)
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
	if !e.tryClaimRunning() {
		return false
	}
	// 必须在占坑后、启动 turn goroutine 前同步重建重试控制器，防止间隙内 Esc 写入旧控制器
	e.newTurnRetry()
	(*e).appendTyped(RecUser, line)
	// 同步分配并记录 requestID，确保提交后可立即响应 Interrupt
	reqID := uuid.NewString()
	(*e).setCurRequestID(reqID)
	go e.turn(line, reqID)
	return true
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
	e.mu.Unlock()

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
