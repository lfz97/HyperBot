package tui

import (
	"strings"
	"time"

	"HyperBot/service/api"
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

	t.recordBootstrapMeta(api.BootstrapState{Ready: true, Agents: m.agents})
	if t.agentList.isVisible() && len(m.agents) > 0 {
		t.agentList.updateItems(m.agents)
	}
	// 网关就绪且存在可用 Agent 时由 TUI 直接建立视图目标（跳过启动选择器）
	if m.bootAgent != "" && !t.currentTarget().Valid() {
		t.setTarget(api.SessionKey{
			AgentID:   m.bootAgent,
			UserID:    t.userID,
			SessionID: newSessionID(),
		})
		t.resetExpand()
	}
	if m.bootPromptModel {
		t.sel.clear()
		t.openInitialModelSetup()
	}
	if t.statusModal.isVisible() && !t.statusModal.busy &&
		time.Since(t.statusModal.lastRefresh) >= statusRefreshInterval {
		if tgt := t.currentTarget(); tgt.Valid() {
			t.statusModal.busy = true
			cmds = append(cmds, t.loadRoomStatusCmd(tgt, true))
		}
	}

	return t, tea.Batch(cmds...)
}

// openInitialModelSetup 在尚无可用模型时直接复用 /model 的可取消表单（已有未填满预设走编辑，否则走新增并预填 default）。
func (t *TUI) openInitialModelSetup() {
	if models := t.client.Models(t.currentTarget().AgentID); len(models) > 0 {
		preset := models[0].Preset
		for _, m := range models {
			if m.Current {
				preset = m.Preset
				break
			}
			if m.Preset == "default" {
				preset = m.Preset
			}
		}
		if fields, ok := t.client.ModelPresetFields(preset); ok {
			t.modelPage.openEdit(preset, fields, false)
			return
		}
	}
	t.modelPage.openAddWithPreset("default", false)
}

// applyViewText 将视图全文写入 viewport 并维持底部跟随。
func (t *TUI) applyViewText(text string) {
	t.viewText = text
	wasBottom := t.vp.AtBottom() // 须在 SetContent 前读取，否则内容增长后会被误判为不在底部
	t.vp.SetContent(strings.TrimRight(text, "\n"))
	if wasBottom && !t.sel.isDragging() {
		t.vp.GotoBottom()
	}
}

// componentWidth 返回去除左右留白后的内容可用列宽。
func (t *TUI) componentWidth() int {
	return t.width - t.leftPadding - t.rightPadding
}
