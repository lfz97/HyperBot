package tui

import (
	"encoding/json"
)

// wireFatal 描述引擎终态错误。
type wireFatal struct {
	Text string `json:"text"`
}

// wireRunState 对应引擎侧运行状态快照。
type wireRunState struct {
	Running bool       `json:"running"`
	Fatal   *wireFatal `json:"fatal"`
}

// wireNotice 对应引擎侧通知栏快照。
type wireNotice struct {
	Kind   string            `json:"kind"` // none | new_conversation | cancelled | success | warning
	Code   string            `json:"code,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	Source string            `json:"source,omitempty"`
	SetAt  string            `json:"setAt"` // RFC3339
}

// wireRecord 对应引擎消息日志的单条 JSON 记录。
type wireRecord struct {
	Type string          `json:"type"`
	Msg  json.RawMessage `json:"msg,omitempty"`
	Text string          `json:"text,omitempty"`
	Cmd  string          `json:"cmd,omitempty"`
}

// wireToolCall 暂存待匹配结果的工具调用信息。
type wireToolCall struct {
	name string
	args string
}

// slashItem 表示斜杠命令补全浮层的一条候选。
type slashItem struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// frameMsg 携带 pull 链产出的整帧渲染结果。
type frameMsg struct {
	view            string
	spans           []blockSpan
	expandVer       uint64 // 视图重组起点展开版本，供锚点判定新旧
	todo            string
	queued          string
	notice          string
	running         bool
	fatal           *wireFatal
	bootField       map[string]string // 非 nil 表示首次启动待配置，触发一次开页
	bootAgent       string            // 非空表示网关已就绪，TUI 据此建立自己的首个视图目标
	bootNeedsPick   bool              // true 表示启动就绪后应先展示 Agent 选择浮层
	bootCreateAgent bool              // true 表示磁盘尚无任何 Agent，启动后引导创建
	agents          []wireAgent       // 网关 Agent 列表，供 /agent 选择浮层使用
}

// resumeLoadedMsg 携带异步拉取的 /resume 候选列表。
type resumeLoadedMsg struct {
	items         []wireResumeItem
	err           error
	allWorkspaces bool
	fromToggle    bool
}

// sessionCheckedOutMsg 携带异步会话切换结果与目标三元组（成功时由事件循环落地）。
type sessionCheckedOutMsg struct {
	err    error
	target sessionTarget
}

// configAppliedMsg 携带配置保存与引擎装配/热重载结果。
type configAppliedMsg struct {
	err error
}

// reloadDoneMsg 携带显式 /reload 执行结果。
type reloadDoneMsg struct {
	agentID string
	err     error
}

// agentCreatedMsg 携带引导创建 Agent 的执行结果。
type agentCreatedMsg struct {
	agentID string
	err     error
}

// modelSwitchedMsg 携带 /model 切换预设的执行结果。
type modelSwitchedMsg struct {
	preset string
	err    error
}

// modelSavedMsg 携带 /model 新增或编辑预设的执行结果。
type modelSavedMsg struct {
	preset string
	isNew  bool
	err    error
}

// pullSkipMsg 用于拉取解析失败时保活 tick 链，防止返回 nil 断链。
type pullSkipMsg struct{}

// wireStartupInfo 对应网关侧启动横幅数据（排版由 TUI 决定）。
type wireStartupInfo struct {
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

// wireResumeItem 对应 /resume 候选列表的会话条目。
type wireResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
	Workspace string `json:"workspace"`
}

// wireAgent 对应 /agent 选择浮层的 Agent 摘要。
type wireAgent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Model   string `json:"model"`
	Running bool   `json:"running,omitempty"`
}

// wireBootstrap 对应网关启动态与 Agent 列表摘要。
type wireBootstrap struct {
	State  string      `json:"state"`
	Agents []wireAgent `json:"agents"`
}

// wireModelPreset 对应 /model 选择浮层的单个脱敏模型预设摘要。
type wireModelPreset struct {
	Preset        string `json:"preset"`
	Model         string `json:"model"`
	APIType       string `json:"apitype"`
	ContextWindow int    `json:"contextWindow"`
	Vision        bool   `json:"vision"`
	Current       bool   `json:"current,omitempty"`
}

// wireMessage 对应网关下发的单条对话消息（与 trpc model.Message 线协议对齐，不引入框架依赖）。
type wireMessage struct {
	Role             string             `json:"role"`
	Content          string             `json:"content,omitempty"`
	ToolID           string             `json:"tool_id,omitempty"`
	ToolCalls        []wireToolCallSpec `json:"tool_calls,omitempty"`
	ReasoningContent string             `json:"reasoning_content,omitempty"`
}

// wireToolCallSpec 对应模型消息中的单条工具调用声明。
type wireToolCallSpec struct {
	ID       string           `json:"id,omitempty"`
	Function wireToolFunction `json:"function,omitempty"`
}

// wireToolFunction 对应工具调用函数名与 JSON 字符串参数。
type wireToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}
