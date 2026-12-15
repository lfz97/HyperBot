package tui

import (
	"encoding/json"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// EngineView 定义 TUI 对网关的拉取与操作提交接口。
// Gateway 是无状态纯分发器：寻址三元组 (agentID, userID, sessionID) 由 TUI 自己持有并显式传入，
// 跨界只有 stdlib 类型与 JSON 文本。将来换 HTTP/WS 客户端实现同一接口即可多端并发。
type EngineView interface {
	BootstrapJSON() string
	Version(agentID, userID, sessionID string) uint64
	Records(agentID, userID, sessionID string) []string
	RunStateJSON(agentID, userID, sessionID string) string
	NoticeJSON(agentID, userID, sessionID string) string
	StartupInfoJSON(agentID, sessionID string) (string, bool)
	TodoJSON(agentID, userID, sessionID string) string
	SkillItemsJSON(agentID string) string
	SubmitInput(agentID, userID, sessionID, line string) bool
	Interrupt(agentID, userID, sessionID string) bool
	NewSession(agentID, userID, sessionID string) bool
	ClearRecords(agentID, userID, sessionID string) bool
	ListResumeItems(agentID, userID, currentSessionID string, includeAllWorkspaces bool) string
	OpenSession(agentID, userID, sessionID string) error
	StartGoal(agentID, userID, sessionID, objective string) error
	ConfigJSON(agentID string) string
	UpdateConfig(agentID string, vals map[string]string) error
}

const noticeTTL = 4 * time.Second

// fetchRunState 拉取并解析目标会话的运行状态快照，失败返回 false。
func (t *TUI) fetchRunState(tgt sessionTarget) (wireRunState, bool) {
	var rs wireRunState
	if err := json.Unmarshal([]byte(t.engine.RunStateJSON(tgt.agentID, tgt.userID, tgt.sessionID)), &rs); err != nil {
		return wireRunState{}, false
	}
	return rs, true
}

func (t *TUI) fetchStartupInfo(tgt sessionTarget) (wireStartupInfo, bool) {
	raw, ok := t.engine.StartupInfoJSON(tgt.agentID, tgt.sessionID)
	if !ok {
		return wireStartupInfo{}, false
	}
	var info wireStartupInfo
	if json.Unmarshal([]byte(raw), &info) != nil {
		return wireStartupInfo{}, false
	}
	return info, true
}

// fetchTodo 拉取目标会话的待办清单快照（唯一真相，TUI 只负责渲染）。
func (t *TUI) fetchTodo(tgt sessionTarget) []todoItem {
	var items []todoItem
	if json.Unmarshal([]byte(t.engine.TodoJSON(tgt.agentID, tgt.userID, tgt.sessionID)), &items) != nil {
		return nil
	}
	return items
}

func (t *TUI) fetchVersion(tgt sessionTarget) uint64 {
	return t.engine.Version(tgt.agentID, tgt.userID, tgt.sessionID)
}

func (t *TUI) fetchRecords(tgt sessionTarget) []string {
	return t.engine.Records(tgt.agentID, tgt.userID, tgt.sessionID)
}

// fetchNotice 解析 TTL 内的临时通知，过期或无效时回落到底部提示。
func (t *TUI) fetchNotice(tgt sessionTarget, running bool, w int) string {
	var wn wireNotice
	raw := t.engine.NoticeJSON(tgt.agentID, tgt.userID, tgt.sessionID)
	if err := json.Unmarshal([]byte(raw), &wn); err == nil {
		if setAt, err := time.Parse(time.RFC3339, wn.SetAt); err == nil &&
			wn.Kind != "none" && time.Since(setAt) < noticeTTL {
			return renderNotice(wn.Kind, wn.Code, wn.Params)
		}
	}
	return composeHint(running, w)
}

// fetchSkillItems 拉取并解析指定 Agent 的技能命令列表。
func (t *TUI) fetchSkillItems(agentID string) []slashItem {
	var items []slashItem
	_ = json.Unmarshal([]byte(t.engine.SkillItemsJSON(agentID)), &items)
	// 网关只发布裸命令名，前缀归 TUI（斜杠语法是 UI 契约）。
	for i := range items {
		if items[i].Cmd != "" && !strings.HasPrefix(items[i].Cmd, "/") {
			items[i].Cmd = "/" + items[i].Cmd
		}
	}
	return items
}

func (t *TUI) submitInput(line string) bool {
	tgt := t.currentTarget()
	return t.engine.SubmitInput(tgt.agentID, tgt.userID, tgt.sessionID, line)
}

func (t *TUI) interrupt() bool {
	tgt := t.currentTarget()
	return t.engine.Interrupt(tgt.agentID, tgt.userID, tgt.sessionID)
}

func (t *TUI) clearRecords() bool {
	tgt := t.currentTarget()
	return t.engine.ClearRecords(tgt.agentID, tgt.userID, tgt.sessionID)
}

func (t *TUI) startGoal(objective string) error {
	tgt := t.currentTarget()
	return t.engine.StartGoal(tgt.agentID, tgt.userID, tgt.sessionID, objective)
}

// newConversation 由 TUI 生成新会话 ID 并让网关建房间，成功后本地切换目标。
func (t *TUI) newConversation() bool {
	tgt := t.currentTarget()
	id := newSessionID()
	if !t.engine.NewSession(tgt.agentID, tgt.userID, id) {
		return false
	}
	tgt.sessionID = id
	t.setTarget(tgt)
	return true
}

// fetchBootstrap 拉取启动态、默认寻址值与 Agent 列表。
func (t *TUI) fetchBootstrap() (wireBootstrap, bool) {
	var bs wireBootstrap
	if err := json.Unmarshal([]byte(t.engine.BootstrapJSON()), &bs); err != nil {
		return wireBootstrap{}, false
	}
	return bs, true
}

// loadResumeItemsCmd 异步拉取可恢复会话列表，避免在 UI 线程读会话库。
// includeAllWorkspaces=false 时只列当前 workspace 的会话。
func (t *TUI) loadResumeItemsCmd(includeAllWorkspaces bool) tea.Cmd {
	tgt := t.currentTarget()
	return func() tea.Msg {
		var items []wireResumeItem
		raw := t.engine.ListResumeItems(tgt.agentID, tgt.userID, tgt.sessionID, includeAllWorkspaces)
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			return resumeLoadedMsg{err: err}
		}
		return resumeLoadedMsg{items: items}
	}
}

// openSessionCmd 异步打开目标会话（新建或从存储重放历史），避免长会话阻塞输入。
// 三元组在构造 cmd 时值捕获，结果消息带回目标，避免与后续切换竞争。
func (t *TUI) openSessionCmd(tgt sessionTarget) tea.Cmd {
	return func() tea.Msg {
		return sessionCheckedOutMsg{err: t.engine.OpenSession(tgt.agentID, tgt.userID, tgt.sessionID), target: tgt}
	}
}

// updateConfigCmd 异步保存配置并触发网关启动或热重载（属于慢操作）。
func (t *TUI) updateConfigCmd(agentID string, vals map[string]string) tea.Cmd {
	return func() tea.Msg {
		return configAppliedMsg{err: t.engine.UpdateConfig(agentID, vals)}
	}
}

// wireConfigState 对应配置阶段与模型表单字段快照。
type wireConfigState struct {
	State  string            `json:"state"` // booting | config | ready
	Fields map[string]string `json:"fields,omitempty"`
}

// fetchConfigState 拉取并解析配置状态与表单预填字段，失败返回 false。
func (t *TUI) fetchConfigState(agentID string) (wireConfigState, bool) {
	var cs wireConfigState
	if err := json.Unmarshal([]byte(t.engine.ConfigJSON(agentID)), &cs); err != nil {
		return wireConfigState{}, false
	}
	return cs, true
}
