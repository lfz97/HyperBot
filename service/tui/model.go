package tui

// wire JSON 形状（与引擎侧 uistate.go 的 schema 对齐）+ 前端 UI 条目 + 事件循环消息；
// 引擎访问的封装在 engine.go，事件循环在 tui.go。

import (
	"encoding/json"
)

// ── 跨界 JSON 形状（与引擎侧 uistate.go 的 wire schema 对齐）──────────

// wireFatal / wireRunState 运行状态快照。
type wireFatal struct {
	Text    string `json:"text"`
	Style   string `json:"style"` // plain | error | success | exit
	WaitKey bool   `json:"waitKey"`
}

type wireRunState struct {
	Running  bool       `json:"running"`
	Awaiting bool       `json:"awaiting"` // ask_user 待答：run 已结束，等用户操作
	Fatal    *wireFatal `json:"fatal"`
}

// wireAskBatch / wireAskQuestion / wireAskOption 与引擎侧 AskBatch 对齐：
// AskJSON 的跨界快照，TUI 据此开关 ask 模态。
type wireAskBatch struct {
	ID        string            `json:"id"`
	Questions []wireAskQuestion `json:"questions"`
}

type wireAskQuestion struct {
	ID            string          `json:"id"`
	Text          string          `json:"question"`
	Options       []wireAskOption `json:"options,omitempty"`
	AllowFreeText bool            `json:"allowFreeText"`
}

type wireAskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// wireAskAnswer / wireAskReply 是 TUI 回传引擎的答案形状（与 ask.go 对齐）。
type wireAskAnswer struct {
	QuestionID string   `json:"questionId"`
	Selected   []string `json:"selected,omitempty"`
	FreeText   string   `json:"freeText,omitempty"`
	Answered   bool     `json:"answered"`
}

type wireAskReply struct {
	ID      string          `json:"id"`
	Answers []wireAskAnswer `json:"answers"`
}

// wireNotice 通知栏槽位快照。
type wireNotice struct {
	Kind  string `json:"kind"` // none | new_conversation | cancelled | success | warning
	Text  string `json:"text"`
	SetAt string `json:"setAt"` // RFC3339
}

// wireRecord 消息日志记录：type 承载消息类型。
//   - delta / message：msg 为框架 model.Message 原样（框架自带 json 标签，两端同型收发）
//   - user / slash / warn / error / summary：text 为语义原文
type wireRecord struct {
	Type string          `json:"type"`
	Msg  json.RawMessage `json:"msg,omitempty"`
	Text string          `json:"text,omitempty"`
}

// wireToolCall 待结果的工具调用缓冲条目（按 ToolCall.ID 索引）。
type wireToolCall struct {
	name string
	args string
}

// ── 前端 UI 条目 ─────────────────────────────────────────

// slashItem 斜杠命令浮层的一行：既是引擎 SkillItemsJSON 的解码形状，
// 也是前端内置命令的浮层行类型（后者不跨界，不带 wire 前缀）。
type slashItem struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// ── 事件循环消息 ─────────────────────────────────────────

// frameMsg 一帧渲染结果（全部为已渲染的最终形态文本），
// 由 pullCmd 在框架的 cmd goroutine 上产出、经标准 Elm 消息通道送进 Update。
type frameMsg struct {
	view      string      // 消息区全文（含横幅/终态，glamour 已渲染、lipgloss 已上色）
	spans     []blockSpan // 可折叠块行号索引（与 view 同帧产出，点击命中用）
	expandVer uint64      // 视图重组起点的展开状态版本（锚点据此判新旧）
	todo      string      // 清单栏渲染结果（空串=无清单）
	notice    string      // 底部通知渲染结果（含 TTL 兜底）
	running   bool        // agent 是否在运行（spinner 开关依据）
	fatal     *wireFatal
	bootField map[string]string // 非nil=首次启动待配置（config 态，携带预填值；一次性开页信号）
	ask       *wireAskBatch     // 非nil=ask_user 待答（按 batch ID 开/关模态）
}

// pullSkipMsg 坏帧保活消息。pullCmd 的 fn 绝不能返回 nil（nil 不会触发
// Update 的续链分支，链会静默断掉）——解析失败时返回它，Update 只续链、
// 什么都不应用。
type pullSkipMsg struct{}

// wireResumeItem 会话恢复弹框条目（与引擎侧 uistate.go 的 ResumeItem 对齐）。
type wireResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
}
