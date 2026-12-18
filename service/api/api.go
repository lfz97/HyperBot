package api

import (
	"strings"
	"time"
)

const (
	BootBooting      = "booting"
	BootConfigNeeded = "config"
	BootReady        = "ready"
)

const (
	RecDelta   = "delta"
	RecMessage = "message"
	RecUser    = "user"
	RecWarn    = "warn"
	RecError   = "error"
	RecSummary = "summary"
	RecSlash   = "slash"
)

const (
	NoticeNone            = "none"
	NoticeSuccess         = "success"
	NoticeWarning         = "warning"
	NoticeNewConversation = "new_conversation"
	NoticeCancelled       = "cancelled"
	NoticeClear           = "cleared"
)

const (
	TodoPending    = "pending"
	TodoInProgress = "in_progress"
	TodoCompleted  = "completed"
)

// SessionKey 唯一标识客户端与网关之间共享的会话寻址三元组。
type SessionKey struct {
	AgentID   string `json:"agentId"`
	UserID    string `json:"userId"`
	SessionID string `json:"sessionId"`
}

// Valid 判断会话三元组是否已具备渲染与调度所需的主键。
func (k SessionKey) Valid() bool {
	return k.AgentID != "" && k.SessionID != ""
}

// Normalize 去除寻址三元组各字段的首尾空白字符。
func (k SessionKey) Normalize() SessionKey {
	k.AgentID = strings.TrimSpace(k.AgentID)
	k.UserID = strings.TrimSpace(k.UserID)
	k.SessionID = strings.TrimSpace(k.SessionID)
	return k
}

// RunState 描述暴露给 UI 的运行状态快照。
type RunState struct {
	Running bool `json:"running"`
}

// Notice 表示网关向客户端发布的运行期或本地交互通知。
type Notice struct {
	Kind   string            `json:"kind"`
	Code   string            `json:"code,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	SetAt  time.Time         `json:"setAt"`
}

// StartupInfo 描述启动横幅展示的环境与会话摘要。
type StartupInfo struct {
	Model         string `json:"model"`
	ContextWindow int    `json:"contextWindow"`
	Endpoint      string `json:"endpoint"`
	CWD           string `json:"cwd"`
	Tools         int    `json:"tools"`
	Skills        int    `json:"skills"`
	MCP           int    `json:"mcp"`
	Agent         string `json:"agent"`
	Session       string `json:"session"`
}

// ResumeItem 描述会话恢复列表中的单个历史会话条目。
type ResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
	Workspace string `json:"workspace"`
}

// AgentSummary 描述客户端切换 Agent 所需的最小摘要。
type AgentSummary struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Model   string `json:"model"`
	Running bool   `json:"running,omitempty"`
}

// BootstrapState 描述网关启动态与可选 Agent 列表。
type BootstrapState struct {
	State  string         `json:"state"`
	Agents []AgentSummary `json:"agents"`
}

// ModelPreset 描述 /model 选择浮层中的单个脱敏模型预设摘要。
type ModelPreset struct {
	Preset        string `json:"preset"`
	Model         string `json:"model"`
	APIType       string `json:"apitype"`
	ContextWindow int    `json:"contextWindow"`
	Vision        bool   `json:"vision"`
	Current       bool   `json:"current,omitempty"`
}

// ConfigState 描述启动配置阶段与预填字段快照。
type ConfigState struct {
	State  string            `json:"state"`
	Fields map[string]string `json:"fields,omitempty"`
}

// SkillItem 表示斜杠命令或技能帮助列表中的单个条目。
type SkillItem struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// TodoItem 表示待办清单中的单个任务项。
type TodoItem struct {
	Content    string `json:"content"`
	ActiveForm string `json:"activeForm"`
	Status     string `json:"status"`
}

// ToolFunction 描述工具调用的函数名与 JSON 字符串参数。
type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

// ToolCallSpec 描述模型消息中的单条工具调用声明。
type ToolCallSpec struct {
	ID       string       `json:"id,omitempty"`
	Function ToolFunction `json:"function,omitempty"`
}

// Message 描述会话记录中的单条对话或工具消息。
type Message struct {
	Role             string         `json:"role"`
	Content          string         `json:"content,omitempty"`
	ToolID           string         `json:"tool_id,omitempty"`
	ToolCalls        []ToolCallSpec `json:"tool_calls,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
}

// Record 描述时间线上的单条展示记录。
type Record struct {
	Type string   `json:"type"`
	Msg  *Message `json:"msg,omitempty"`
	Text string   `json:"text,omitempty"`
	Cmd  string   `json:"cmd,omitempty"`
}

// Client 定义 UI 客户端消费网关状态与提交交互操作的共享纯 Go 契约。
type Client interface {
	Bootstrap() BootstrapState
	Version(key SessionKey) uint64
	Records(key SessionKey) []Record
	RunState(key SessionKey) RunState
	Notice(key SessionKey) Notice
	StartupInfo(agentID, sessionID string) (StartupInfo, bool)
	Todo(key SessionKey) []TodoItem
	Queued(key SessionKey) []string
	SkillItems(agentID string) []SkillItem
	SubmitInput(key SessionKey, line string) bool
	PopLastQueued(key SessionKey) (string, bool)
	DrainQueued(key SessionKey) []string
	InterruptAndDrainQueued(key SessionKey) ([]string, bool)
	NewSession(key SessionKey) bool
	ClearRecords(key SessionKey) bool
	ListResumeItems(key SessionKey, allWorkspaces bool) []ResumeItem
	CheckoutSession(key SessionKey) error
	StartGoal(key SessionKey, objective string) error
	ConfigState(agentID string) ConfigState
	UpdateConfig(agentID string, vals map[string]string) error
	Models(agentID string) []ModelPreset
	ModelPresetFields(preset string) (map[string]string, bool)
	SwitchModel(agentID, preset string) error
	SaveModelPreset(agentID, preset string, vals map[string]string, isNew bool) error
	Reload(agentID string) error
	CreateAgent(name string) (string, error)
}
