package tui

import (
	"encoding/json"
)

// wireFatal 描述引擎终态提示与退出交互方式。
type wireFatal struct {
	Text    string `json:"text"`
	Style   string `json:"style"` // plain | error | success | exit
	WaitKey bool   `json:"waitKey"`
}

// wireRunState 对应引擎侧运行状态快照。
type wireRunState struct {
	Running bool       `json:"running"`
	Fatal   *wireFatal `json:"fatal"`
}

// wireNotice 对应引擎侧通知栏快照。
type wireNotice struct {
	Kind  string `json:"kind"` // none | new_conversation | cancelled | success | warning
	Text  string `json:"text"`
	SetAt string `json:"setAt"` // RFC3339
}

// wireRecord 对应引擎消息日志的单条 JSON 记录。
type wireRecord struct {
	Type string          `json:"type"`
	Msg  json.RawMessage `json:"msg,omitempty"`
	Text string          `json:"text,omitempty"`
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
	view      string
	spans     []blockSpan
	expandVer uint64 // 视图重组起点展开版本，供锚点判定新旧
	todo      string
	notice    string
	running   bool
	fatal     *wireFatal
	bootField map[string]string // 非 nil 表示首次启动待配置，触发一次开页
}

// pullSkipMsg 用于拉取解析失败时保活 tick 链，防止返回 nil 断链。
type pullSkipMsg struct{}

// wireResumeItem 对应 /resume 候选列表的会话条目。
type wireResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
}
