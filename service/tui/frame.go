package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
)

// applyFrame 将拉取帧状态同步到主界面并续接下一轮拉取。
func (t *TUI) applyFrame(m frameMsg) (tea.Model, tea.Cmd) {
	cmds := []tea.Cmd{t.pullCmd()} // 必须无条件置于首位，否则拉取链会中断

	if m.running != t.running {
		t.running = m.running
		if m.running {
			cmds = append(cmds, t.bottom.spinner.Start())
		} else {
			t.bottom.spinner.Stop()
		}
	}

	// 流式尾段转为定稿时清理展开态；必须在帧迁移处判断，不可放到 composeView 重放路径。
	if _, was := spanByID(t.spans, tailThinkID); was {
		if _, still := spanByID(m.spans, tailThinkID); !still {
			t.expand.clearTail()
		}
	}
	t.todoText = m.todo
	t.queuedText = m.queued
	t.bottom.SetNotice(m.notice)
	t.spans = m.spans
	t.applyViewText(m.view)
	t.recalcComponentSize()

	// 仅当帧版本不旧于点击版本时消费锚点，防止在飞旧帧销毁新锚点。
	if a := t.anchor; a != nil && m.expandVer >= a.ver {
		t.anchor = nil
		if s, ok := spanByID(m.spans, a.id); ok {
			t.vp.SetYOffset(s.start - a.row)
		}
	}

	if m.fatal != nil && !t.fatalHandled {
		// 终态错误渲染后等待任意键退出，保证用户能看到完整诊断信息
		t.fatalHandled = true
		t.waitingKey = true
	}

	if m.bootField != nil {
		t.cfgPage.open(m.bootField, false)
	}
	t.recordBootstrapMeta(wireBootstrap{Agents: m.agents})
	if t.agentList != nil && t.agentList.isVisible() && len(m.agents) > 0 {
		t.agentList.updateItems(m.agents)
	}
	if m.bootCreateAgent && !t.currentTarget().valid() && t.agentCreate != nil {
		t.agentCreate.open(false)
	}
	if m.bootNeedsPick && !t.currentTarget().valid() && len(t.agents) > 0 {
		t.openStartupAgentPicker()
	}
	// 网关就绪且无需选 Agent 时由 TUI 生成首个会话 ID 并建立视图目标（Gateway 不预建房间）
	if m.bootAgent != "" && !t.currentTarget().valid() {
		t.setTarget(sessionTarget{
			agentID:   m.bootAgent,
			userID:    t.userID,
			sessionID: newSessionID(),
		})
		t.resetExpand()
	}

	return t, tea.Batch(cmds...)
}

// applyViewText 将视图全文写入 viewport 并维持底部跟随。
func (t *TUI) applyViewText(text string) {
	t.viewText = text
	wasBottom := t.vp.AtBottom() // 须在 SetContent 前读取，否则内容增长后会被误判为不在底部
	t.vp.SetContent(strings.TrimRight(text, "\n"))
	if wasBottom {
		t.vp.GotoBottom()
	}
}

// componentWidth 返回去除左右留白后的内容可用列宽。
func (t *TUI) componentWidth() int {
	return t.width - t.leftPadding - t.rightPadding
}
