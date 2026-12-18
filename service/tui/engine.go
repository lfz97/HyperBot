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
	QueuedJSON(agentID, userID, sessionID string) string
	SkillItemsJSON(agentID string) string
	SubmitInput(agentID, userID, sessionID, line string) bool
	Interrupt(agentID, userID, sessionID string) bool
	PopLastQueued(agentID, userID, sessionID string) (string, bool)
	DrainQueued(agentID, userID, sessionID string) []string
	InterruptAndDrainQueued(agentID, userID, sessionID string) ([]string, bool)
	NewSession(agentID, userID, sessionID string) bool
	ClearRecords(agentID, userID, sessionID string) bool
	ListResumeItems(agentID, userID, currentSessionID string, allWorkspaces bool) string
	CheckoutSession(agentID, userID, sessionID string) error
	StartGoal(agentID, userID, sessionID, objective string) error
	ConfigJSON(agentID string) string
	UpdateConfig(agentID string, vals map[string]string) error
	ModelsJSON(agentID string) string
	ModelPresetJSON(preset string) string
	SwitchModel(agentID, preset string) error
	SaveModelPreset(agentID, preset string, vals map[string]string, isNew bool) error
	Reload(agentID string) error
	CreateAgent(name string) (string, error)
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

// fetchQueued 拉取目标会话的待发送排队消息快照（唯一真相，TUI 只负责渲染）。
func (t *TUI) fetchQueued(tgt sessionTarget) []string {
	var items []string
	if json.Unmarshal([]byte(t.engine.QueuedJSON(tgt.agentID, tgt.userID, tgt.sessionID)), &items) != nil {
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
func (t *TUI) setLocalNotice(kind, code string, params map[string]string) {
	n := wireNotice{
		Kind:   kind,
		Code:   code,
		Params: params,
		SetAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	t.localNotice.Store(&n)
}

func (t *TUI) fetchNotice(tgt sessionTarget, running bool, w int) string {
	var best *wireNotice
	var bestAt time.Time
	pick := func(n *wireNotice) {
		if n == nil || n.Kind == "" || n.Kind == "none" {
			return
		}
		at, err := time.Parse(time.RFC3339Nano, n.SetAt)
		if err != nil || time.Since(at) >= noticeTTL {
			return
		}
		if best == nil || !at.Before(bestAt) {
			best = n
			bestAt = at
		}
	}
	var wn wireNotice
	raw := t.engine.NoticeJSON(tgt.agentID, tgt.userID, tgt.sessionID)
	if err := json.Unmarshal([]byte(raw), &wn); err == nil {
		pick(&wn)
	}
	pick(t.localNotice.Load())
	if best != nil {
		return renderNotice(best.Kind, best.Code, best.Params)
	}
	return composeHintForWidth(running, bottomRightAvailWidth(w, t.currentAgentLabelSnapshot()))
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

func (t *TUI) popLastQueued() (string, bool) {
	tgt := t.currentTarget()
	return t.engine.PopLastQueued(tgt.agentID, tgt.userID, tgt.sessionID)
}

func (t *TUI) drainQueued() []string {
	tgt := t.currentTarget()
	return t.engine.DrainQueued(tgt.agentID, tgt.userID, tgt.sessionID)
}

func (t *TUI) interruptAndDrainQueued() ([]string, bool) {
	tgt := t.currentTarget()
	return t.engine.InterruptAndDrainQueued(tgt.agentID, tgt.userID, tgt.sessionID)
}

func (t *TUI) clearRecords() bool {
	tgt := t.currentTarget()
	return t.engine.ClearRecords(tgt.agentID, tgt.userID, tgt.sessionID)
}

func (t *TUI) startGoal(objective string) error {
	tgt := t.currentTarget()
	return t.engine.StartGoal(tgt.agentID, tgt.userID, tgt.sessionID, objective)
}

// newConversation 由 TUI 生成新会话 ID 并让网关建房间，成功后本地切换目标；运行中拒绝新建。
func (t *TUI) newConversation() bool {
	if t.running {
		t.setLocalNotice("warning", "busy_new", nil)
		return false
	}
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

// syncBootstrapMeta 从网关同步最新 Agent 列表。
func (t *TUI) syncBootstrapMeta() (wireBootstrap, bool) {
	bs, ok := t.fetchBootstrap()
	if !ok {
		return wireBootstrap{}, false
	}
	t.recordBootstrapMeta(bs)
	return bs, true
}

func (t *TUI) recordBootstrapMeta(bs wireBootstrap) {
	if len(bs.Agents) > 0 || bs.State == "ready" {
		t.agents = bs.Agents
		t.syncBottomAgent()
	}
}

// loadResumeItemsCmd 异步拉取可恢复会话列表，避免在 UI 线程读会话库。
// includeAllWorkspaces=false 时只列当前工作目录的会话；true 时列全部工作目录。
func (t *TUI) loadResumeItemsCmd(includeAllWorkspaces, fromToggle bool) tea.Cmd {
	tgt := t.currentTarget()
	return func() tea.Msg {
		var items []wireResumeItem
		raw := t.engine.ListResumeItems(tgt.agentID, tgt.userID, tgt.sessionID, includeAllWorkspaces)
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			return resumeLoadedMsg{err: err, allWorkspaces: includeAllWorkspaces, fromToggle: fromToggle}
		}
		return resumeLoadedMsg{items: items, allWorkspaces: includeAllWorkspaces, fromToggle: fromToggle}
	}
}

// checkoutSessionCmd 异步水合历史会话（/resume 选用），避免长会话阻塞输入。
// 三元组在构造 cmd 时值捕获，结果消息带回目标，避免与后续切换竞争。
func (t *TUI) checkoutSessionCmd(tgt sessionTarget) tea.Cmd {
	return func() tea.Msg {
		return sessionCheckedOutMsg{err: t.engine.CheckoutSession(tgt.agentID, tgt.userID, tgt.sessionID), target: tgt}
	}
}

// updateConfigCmd 异步保存配置并触发网关启动或受影响 Agent 重建（属于慢操作）。
func (t *TUI) updateConfigCmd(agentID string, vals map[string]string) tea.Cmd {
	return func() tea.Msg {
		return configAppliedMsg{err: t.engine.UpdateConfig(agentID, vals)}
	}
}

// reloadCmd 异步执行网关配置与目录显式重载（/reload 重载当前 Agent，/reload all 传空串重载全部 Agent）。
func (t *TUI) reloadCmd(agentID string) tea.Cmd {
	return func() tea.Msg {
		return reloadDoneMsg{agentID: agentID, err: t.engine.Reload(agentID)}
	}
}

// createAgentCmd 异步按名称创建首个 Agent 并登记到网关目录。
func (t *TUI) createAgentCmd(name string) tea.Cmd {
	return func() tea.Msg {
		id, err := t.engine.CreateAgent(name)
		return agentCreatedMsg{agentID: id, err: err}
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

// fetchModels 拉取并解析全部脱敏模型预设列表。
func (t *TUI) fetchModels(agentID string) []wireModelPreset {
	var items []wireModelPreset
	_ = json.Unmarshal([]byte(t.engine.ModelsJSON(agentID)), &items)
	return items
}

// fetchModelPresetFields 拉取指定模型预设的 7 项可编辑表单字段。
func (t *TUI) fetchModelPresetFields(preset string) (map[string]string, bool) {
	var resp struct {
		Preset string            `json:"preset"`
		Fields map[string]string `json:"fields,omitempty"`
	}
	if err := json.Unmarshal([]byte(t.engine.ModelPresetJSON(preset)), &resp); err != nil || len(resp.Fields) == 0 {
		return nil, false
	}
	return resp.Fields, true
}

// switchModelCmd 异步切换当前 Agent 的模型预设（写回 agent.json 并进程内热换）。
func (t *TUI) switchModelCmd(agentID, preset string) tea.Cmd {
	return func() tea.Msg {
		return modelSwitchedMsg{preset: preset, err: t.engine.SwitchModel(agentID, preset)}
	}
}

// saveModelPresetCmd 异步新增或更新模型预设（新增时自动切换当前 Agent 并热换）。
func (t *TUI) saveModelPresetCmd(agentID, preset string, vals map[string]string, isNew bool) tea.Cmd {
	return func() tea.Msg {
		return modelSavedMsg{preset: preset, isNew: isNew, err: t.engine.SaveModelPreset(agentID, preset, vals, isNew)}
	}
}
