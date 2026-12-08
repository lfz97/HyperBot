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
		t.fatalHandled = true
		if m.fatal.WaitKey {
			t.waitingKey = true
		} else {
			return t, tea.Quit
		}
	}

	if m.bootField != nil {
		t.cfgPage.open(m.bootField)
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

// recalcPadding 设置内容区两侧固定留白，须在重算组件尺寸前调用。
func (t *TUI) recalcPadding() {
	const basePad = 2
	t.leftPadding = basePad
	t.rightPadding = basePad
}
