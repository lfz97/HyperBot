package tui

import (
	"strings"
	"time"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
)

const noticeTTL = 4 * time.Second

// setLocalNotice 记录纯客户端交互产生的短时通知（以当前 UTC 时间参与 TTL 与时间戳比较）。
func (t *TUI) setLocalNotice(kind, code string, params map[string]string) {
	t.localNotice.Store(&api.Notice{
		Kind:   kind,
		Code:   code,
		Params: params,
		SetAt:  time.Now().UTC(),
	})
}

// fetchNotice 比较网关通知与本地通知时间戳，返回有效期内最新一条的渲染文本或底部操作提示。
func (t *TUI) fetchNotice(tgt api.SessionKey, running bool, w int) string {
	var best *api.Notice
	pick := func(n *api.Notice) {
		if n == nil || n.Kind == "" || n.Kind == api.NoticeNone {
			return
		}
		if n.SetAt.IsZero() || time.Since(n.SetAt) >= noticeTTL {
			return
		}
		if best == nil || !n.SetAt.Before(best.SetAt) {
			best = n
		}
	}
	wn := t.client.Notice(tgt)
	pick(&wn)
	pick(t.localNotice.Load())
	if best != nil {
		return renderNotice(best.Kind, best.Code, best.Params)
	}
	return composeHintForWidth(running, bottomRightAvailWidth(w, t.currentAgentLabelSnapshot()))
}

// fetchSkillItems 拉取指定 Agent 的技能命令列表并补全斜杠前缀。
func (t *TUI) fetchSkillItems(agentID string) []api.SkillItem {
	items := t.client.SkillItems(agentID)
	if len(items) == 0 {
		return nil
	}
	out := make([]api.SkillItem, len(items))
	// 网关只发布裸命令名，前缀归 TUI（斜杠语法是 UI 契约）。
	for i, it := range items {
		if it.Cmd != "" && !strings.HasPrefix(it.Cmd, "/") {
			it.Cmd = "/" + it.Cmd
		}
		out[i] = it
	}
	return out
}

// newConversation 由 TUI 生成新会话 ID 并让网关建房间，成功后本地切换目标；运行中拒绝新建。
func (t *TUI) newConversation() bool {
	if t.running {
		t.setLocalNotice(api.NoticeWarning, api.NoticeCodeBusyNew, nil)
		return false
	}
	tgt := t.currentTarget()
	tgt.SessionID = newSessionID()
	if !t.client.NewSession(tgt) {
		return false
	}
	t.setTarget(tgt)
	return true
}

// syncBootstrapMeta 从网关同步最新 Agent 列表。
func (t *TUI) syncBootstrapMeta() api.BootstrapState {
	bs := t.client.Bootstrap()
	t.recordBootstrapMeta(bs)
	return bs
}

func (t *TUI) recordBootstrapMeta(bs api.BootstrapState) {
	if len(bs.Agents) > 0 || bs.Ready {
		t.agents = bs.Agents
		t.syncBottomAgent()
	}
}

// loadResumeItemsCmd 异步拉取可恢复会话列表，避免在 UI 线程读会话库。
// includeAllWorkspaces=false 时只列当前工作目录的会话；true 时列全部工作目录。
func (t *TUI) loadResumeItemsCmd(includeAllWorkspaces, fromToggle bool) tea.Cmd {
	tgt := t.currentTarget()
	return func() tea.Msg {
		return resumeLoadedMsg{
			items:         t.client.ListResumeItems(tgt, includeAllWorkspaces),
			allWorkspaces: includeAllWorkspaces,
			fromToggle:    fromToggle,
		}
	}
}

// checkoutSessionCmd 异步水合历史会话（/resume 选用），避免长会话阻塞输入。
// 三元组在构造 cmd 时值捕获，结果消息带回目标，避免与后续切换竞争。
func (t *TUI) checkoutSessionCmd(tgt api.SessionKey) tea.Cmd {
	return func() tea.Msg {
		return sessionCheckedOutMsg{err: t.client.CheckoutSession(tgt), target: tgt}
	}
}

// reloadCmd 异步执行网关配置与目录显式重载（/reload 重载当前 Agent，/reload all 传空串重载全部 Agent）。
func (t *TUI) reloadCmd(agentID string) tea.Cmd {
	return func() tea.Msg {
		return reloadDoneMsg{err: t.client.Reload(agentID)}
	}
}

// createAgentCmd 异步按名称创建首个 Agent 并登记到网关目录。
func (t *TUI) createAgentCmd(name string) tea.Cmd {
	return func() tea.Msg {
		id, err := t.client.CreateAgent(name)
		return agentCreatedMsg{agentID: id, err: err}
	}
}

// deleteAgentCmd 异步删除指定 Agent 配置（保留磁盘 agents/<id>/ 目录）。
func (t *TUI) deleteAgentCmd(agentID string) tea.Cmd {
	return func() tea.Msg {
		return agentDeletedMsg{agentID: agentID, err: t.client.DeleteAgent(agentID)}
	}
}

// switchModelCmd 异步切换当前 Agent 的模型预设（写回 gateway.db 并进程内热换）。
func (t *TUI) switchModelCmd(agentID, preset string) tea.Cmd {
	return func() tea.Msg {
		return modelSwitchedMsg{err: t.client.SwitchModel(agentID, preset)}
	}
}

// saveModelPresetCmd 异步新增或更新模型预设（新增时自动切换当前 Agent 并热换）。
func (t *TUI) saveModelPresetCmd(agentID, preset string, fields map[string]string, isNew bool) tea.Cmd {
	return func() tea.Msg {
		return modelSavedMsg{err: t.client.SaveModelPreset(agentID, preset, fields, isNew)}
	}
}

// deleteModelPresetCmd 异步删除未被任何 Agent 引用的模型预设。
func (t *TUI) deleteModelPresetCmd(preset string) tea.Cmd {
	return func() tea.Msg {
		return modelDeletedMsg{err: t.client.DeleteModelPreset(preset)}
	}
}

// bindIMChannelCmd 异步将当前 Agent 绑定或切换到指定命名 IM 渠道。
func (t *TUI) bindIMChannelCmd(agentID, name string) tea.Cmd {
	return func() tea.Msg {
		return imListActionMsg{err: t.client.BindIMChannel(agentID, name)}
	}
}

// unbindIMChannelCmd 异步解除当前 Agent 的 IM 渠道绑定。
func (t *TUI) unbindIMChannelCmd(agentID string) tea.Cmd {
	return func() tea.Msg {
		return imListActionMsg{err: t.client.UnbindIMChannel(agentID)}
	}
}

// saveIMChannelCmd 异步新增（并绑定）或编辑命名 IM 渠道配置。
func (t *TUI) saveIMChannelCmd(agentID, name string, fields map[string]string, isNew bool) tea.Cmd {
	return func() tea.Msg {
		return imSavedMsg{err: t.client.SaveIMChannel(agentID, name, fields, isNew)}
	}
}

// deleteIMChannelCmd 异步删除未被绑定的命名 IM 渠道。
func (t *TUI) deleteIMChannelCmd(name string) tea.Cmd {
	return func() tea.Msg {
		return imListActionMsg{err: t.client.DeleteIMChannel(name), keepOpen: true}
	}
}

// saveIMRouteCmd 异步保存单条 IM 入站路由规则。
func (t *TUI) saveIMRouteCmd(route api.IMRoute) tea.Cmd {
	return func() tea.Msg {
		return imRouteSavedMsg{err: t.client.SaveIMRoute(route)}
	}
}

// deleteIMRouteCmd 异步删除单条 IM 入站路由规则。
func (t *TUI) deleteIMRouteCmd(channel, chatType, peerID string) tea.Cmd {
	return func() tea.Msg {
		return imRouteDeletedMsg{err: t.client.DeleteIMRoute(channel, chatType, peerID)}
	}
}

// loadRoomStatusCmd 异步拉取目标会话房间的实时缓冲区与在途 Worker 快照。
func (t *TUI) loadRoomStatusCmd(tgt api.SessionKey, auto bool) tea.Cmd {
	return func() tea.Msg {
		return roomStatusLoadedMsg{
			status: t.client.RoomStatus(tgt),
			target: tgt,
			auto:   auto,
		}
	}
}
