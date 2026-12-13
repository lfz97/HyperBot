package tui

import (
	"encoding/json"

	tea "charm.land/bubbletea/v2"
	"strings"
	"time"
)

// EngineView 定义 TUI 对引擎状态的拉取与操作提交接口。
type EngineView interface {
	Version() uint64
	Records() []string
	RunStateJSON() string
	NoticeJSON() string
	StartupInfoJSON() (string, bool)
	TodoJSON() string
	SkillItemsJSON() string
	SubmitInput(line string) bool
	Interrupt() bool
	NewConversation() bool // running 时拒绝并返回 false
	ClearRecords() bool    // running 时拒绝并返回 false
	ListResumeItems() string
	CheckoutSession(id string) error
	StartGoal(objective string) error // running 时拒绝
	ConfigJSON() string
	UpdateConfig(vals map[string]string) error
}

const noticeTTL = 4 * time.Second

// fetchRunState 拉取并解析运行状态快照，失败返回 false。
func (t *TUI) fetchRunState() (wireRunState, bool) {
	var rs wireRunState
	if err := json.Unmarshal([]byte(t.engine.RunStateJSON()), &rs); err != nil {
		return wireRunState{}, false
	}
	return rs, true
}

func (t *TUI) fetchStartupInfo() (wireStartupInfo, bool) {
	raw, ok := t.engine.StartupInfoJSON()
	if !ok {
		return wireStartupInfo{}, false
	}
	var info wireStartupInfo
	if json.Unmarshal([]byte(raw), &info) != nil {
		return wireStartupInfo{}, false
	}
	return info, true
}

// fetchTodo 拉取引擎侧待办清单快照（唯一真相，TUI 只负责渲染）。
func (t *TUI) fetchTodo() []todoItem {
	var items []todoItem
	if json.Unmarshal([]byte(t.engine.TodoJSON()), &items) != nil {
		return nil
	}
	return items
}

func (t *TUI) fetchVersion() uint64 { return t.engine.Version() }

func (t *TUI) fetchRecords() []string { return t.engine.Records() }

// fetchNotice 解析 TTL 内的临时通知，过期或无效时回落到底部提示。
func (t *TUI) fetchNotice(running bool, w int) string {
	var wn wireNotice
	if err := json.Unmarshal([]byte(t.engine.NoticeJSON()), &wn); err == nil {
		if setAt, err := time.Parse(time.RFC3339, wn.SetAt); err == nil &&
			wn.Kind != "none" && time.Since(setAt) < noticeTTL {
			return renderNotice(wn.Kind, wn.Code, wn.Params)
		}
	}
	return composeHint(running, w)
}

// fetchSkillItems 拉取并解析引擎技能命令列表。
func (t *TUI) fetchSkillItems() []slashItem {
	var items []slashItem
	_ = json.Unmarshal([]byte(t.engine.SkillItemsJSON()), &items)
	// 引擎只发布裸命令名，前缀归 TUI（斜杠语法是 UI 契约）。
	for i := range items {
		if items[i].Cmd != "" && !strings.HasPrefix(items[i].Cmd, "/") {
			items[i].Cmd = "/" + items[i].Cmd
		}
	}
	return items
}

func (t *TUI) submitInput(line string) bool { return t.engine.SubmitInput(line) }

func (t *TUI) interrupt() bool { return t.engine.Interrupt() }

func (t *TUI) newConversation() bool { return t.engine.NewConversation() }

func (t *TUI) clearRecords() bool { return t.engine.ClearRecords() }

func (t *TUI) startGoal(objective string) error { return t.engine.StartGoal(objective) }

// loadResumeItemsCmd 异步拉取可恢复会话列表，避免在 UI 线程读会话库。
func (t *TUI) loadResumeItemsCmd() tea.Cmd {
	return func() tea.Msg {
		var items []wireResumeItem
		if err := json.Unmarshal([]byte(t.engine.ListResumeItems()), &items); err != nil {
			return resumeLoadedMsg{err: err}
		}
		return resumeLoadedMsg{items: items}
	}
}

// checkoutSessionCmd 异步切换会话并重放历史，避免长会话阻塞输入。
func (t *TUI) checkoutSessionCmd(id string) tea.Cmd {
	return func() tea.Msg {
		return sessionCheckedOutMsg{err: t.engine.CheckoutSession(id)}
	}
}

// updateConfigCmd 异步保存配置并触发引擎启动或热重载（属于慢操作）。
func (t *TUI) updateConfigCmd(vals map[string]string) tea.Cmd {
	return func() tea.Msg {
		return configAppliedMsg{err: t.engine.UpdateConfig(vals)}
	}
}

// wireConfigState 对应配置阶段与模型表单字段快照。
type wireConfigState struct {
	State  string            `json:"state"` // booting | config | ready
	Fields map[string]string `json:"fields,omitempty"`
}

// fetchConfigState 拉取并解析配置状态与表单预填字段，失败返回 false。
func (t *TUI) fetchConfigState() (wireConfigState, bool) {
	var cs wireConfigState
	if err := json.Unmarshal([]byte(t.engine.ConfigJSON()), &cs); err != nil {
		return wireConfigState{}, false
	}
	return cs, true
}
