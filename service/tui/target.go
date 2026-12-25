package tui

import (
	"strings"

	"HyperBot/service/api"
	"github.com/google/uuid"
)

// currentTarget 原子读取当前目标快照。pull goroutine 每帧只读一次，
// 事件循环通过 setTarget 整体替换指针，二者无需共享互斥锁。
func (t *TUI) currentTarget() api.SessionKey {
	if p := t.target.Load(); p != nil {
		return *p
	}
	return api.SessionKey{}
}

// setTarget 切换视图目标、记住该 Agent 的会话游标并在 Agent 变更时通知持久化回调（last_agent）。
// 仅在事件循环内调用：cursor 与 lastSavedAgent 是事件循环私有状态。
func (t *TUI) setTarget(tgt api.SessionKey) {
	if tgt.Valid() {
		if t.cursor == nil {
			t.cursor = make(map[string]string)
		}
		t.cursor[tgt.AgentID] = tgt.SessionID
		if t.onAgentChange != nil && tgt.AgentID != t.lastSavedAgent {
			t.lastSavedAgent = tgt.AgentID
			t.onAgentChange(tgt.AgentID)
		}
	}
	t.target.Store(&tgt)
	t.sel.clear()
	t.syncBottomAgent()
}

// selectInitialAgentFrom 按优先序选择启动默认 Agent：tui.json 记住的 preferred -> "main" -> 首个可用 Agent。
func selectInitialAgentFrom(agents []api.AgentSummary, preferred string) string {
	if len(agents) == 0 {
		return ""
	}
	preferred = strings.TrimSpace(preferred)
	if preferred != "" {
		for _, a := range agents {
			if a.ID == preferred {
				return a.ID
			}
		}
	}
	for _, a := range agents {
		if a.ID == "main" {
			return a.ID
		}
	}
	return agents[0].ID
}

// currentAgentLabel 返回当前选中 Agent 的展示名（未配置展示名时回退 agentID）。
// 仅在事件循环内调用（读取 t.agents）。
func (t *TUI) currentAgentLabel() string {
	id := t.currentTarget().AgentID
	if id == "" {
		return ""
	}
	for _, a := range t.agents {
		if a.ID == id {
			if name := strings.TrimSpace(a.Name); name != "" {
				return name
			}
			break
		}
	}
	return id
}

// syncBottomAgent 把当前 Agent 展示名同步到底部状态栏并刷新原子快照。
func (t *TUI) syncBottomAgent() {
	label := t.currentAgentLabel()
	t.agentLabel.Store(&label)
	t.bottom.setAgentLabel(label)
}

// currentAgentLabelSnapshot 供 pull goroutine 无锁读取当前 Agent 展示名。
func (t *TUI) currentAgentLabelSnapshot() string {
	if p := t.agentLabel.Load(); p != nil {
		return *p
	}
	return ""
}

// sessionForAgent 返回该 Agent 上次的会话游标，没有则生成新会话 ID。
func (t *TUI) sessionForAgent(agentID string) string {
	if id := t.cursor[agentID]; id != "" {
		return id
	}
	return newSessionID()
}

func newSessionID() string { return uuid.NewString() }
