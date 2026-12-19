package tui

import "HyperBot/service/api"

// wireToolCall 暂存待匹配结果的工具调用信息。
type wireToolCall struct {
	name string
	args string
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
	bootField       map[string]string  // 非 nil 表示首次启动待配置，触发一次开页
	bootAgent       string             // 非空表示网关已就绪，TUI 据此建立自己的首个视图目标
	bootNeedsPick   bool               // true 表示启动就绪后应先展示 Agent 选择浮层
	bootCreateAgent bool               // true 表示磁盘尚无任何 Agent，启动后引导创建
	agents          []api.AgentSummary // 网关 Agent 列表，供 /agent 选择浮层使用
}

// resumeLoadedMsg 携带异步拉取的 /resume 候选列表。
type resumeLoadedMsg struct {
	items         []api.ResumeItem
	allWorkspaces bool
	fromToggle    bool
}

// sessionCheckedOutMsg 携带异步会话切换结果与目标三元组（成功时由事件循环落地）。
type sessionCheckedOutMsg struct {
	err    error
	target api.SessionKey
}

// configAppliedMsg 携带配置保存与引擎装配/热重载结果。
type configAppliedMsg struct {
	err error
}

// reloadDoneMsg 携带显式 /reload 执行结果。
type reloadDoneMsg struct {
	err error
}

// agentCreatedMsg 携带引导创建 Agent 的执行结果。
type agentCreatedMsg struct {
	agentID string
	err     error
}

// modelSwitchedMsg 携带 /model 切换预设的执行结果。
type modelSwitchedMsg struct {
	err error
}

// modelSavedMsg 携带 /model 新增或编辑预设的执行结果（与 configAppliedMsg 共用处理分支）。
type modelSavedMsg = configAppliedMsg

// imSavedMsg 携带 /im 新增或编辑渠道配置的执行结果。
type imSavedMsg struct {
	err error
}

// imListActionMsg 携带 /im 列表操作（绑定、解绑、删除）的执行结果。
type imListActionMsg struct {
	err error
}

// pullSkipMsg 用于拉取解析失败时保活 tick 链，防止返回 nil 断链。
type pullSkipMsg struct{}
