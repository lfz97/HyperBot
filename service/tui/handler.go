package tui

import (
	"strings"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
)

// keyMsgHandler 按模态浮层、主输入框的优先级分发按键事件。
func (t *TUI) keyMsgHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if modal := t.activeModal(); modal != nil {
		return modal.handleKey(t, m)
	}
	return t.mainKeyHandler(m, m.String())
}

// mainKeyHandler 处理主输入态的退出、提交、中断及文本输入事件。
func (t *TUI) mainKeyHandler(m tea.KeyPressMsg, input string) (tea.Model, tea.Cmd) {
	switch input {
	case "ctrl+c":
		return t, tea.Quit

	case "enter":
		text := strings.TrimSpace(t.ta.Value())
		if text == "" {
			return t, nil
		}

		res := t.dispatchSlash(text)
		if res.handled {
			// 命令附带待提交 prompt（如 /goal）提交失败时保留该 prompt 以便重试。
			if res.prompt != "" {
				if !t.client.SubmitInput(t.currentTarget(), res.prompt) {
					t.ta.SetValue(res.prompt)
				} else {
					t.ta.Reset()
				}
			} else if !res.keepInput {
				t.ta.Reset()
			}
			t.vp.GotoBottom()
			t.recalcComponentSize()
			return t, res.cmd
		}
		if !t.currentTarget().Valid() && !t.client.Bootstrap().HasModels {
			t.setLocalNotice(api.NoticeWarning, api.NoticeCodeNoModelConfigured, nil)
			t.openInitialModelSetup()
			return t, nil
		}
		if t.client.SubmitInput(t.currentTarget(), text) {
			t.ta.Reset()
		}
		t.vp.GotoBottom()
		t.recalcComponentSize()
		return t, nil

	case "esc":
		if t.sel.pressed {
			t.sel.clear()
			return t, nil
		}
		if t.running {
			if recalled, _ := t.client.InterruptAndDrainQueued(t.currentTarget()); len(recalled) > 0 {
				t.restoreToInput(recalled...)
			}
		} else if recalled := t.client.DrainQueued(t.currentTarget()); len(recalled) > 0 {
			t.restoreToInput(recalled...)
		}
		return t, nil

	case "up":
		if strings.TrimSpace(t.ta.Value()) == "" {
			if text, ok := t.client.PopLastQueued(t.currentTarget()); ok {
				t.restoreToInput(text)
				return t, nil
			}
		}

	case "alt+up":
		if text, ok := t.client.PopLastQueued(t.currentTarget()); ok {
			t.restoreToInput(text)
		}
		return t, nil
	}

	return t.updateMainInput(m)
}

func (t *TUI) updateMainInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	t.ta, cmd = t.ta.Update(msg)
	t.refilterSlashItems()
	t.recalcComponentSize()
	return t, cmd
}

// restoreToInput 将抽回的排队消息回填到输入框；已有草稿时拼在前面，避免覆盖未发送内容。
func (t *TUI) restoreToInput(items ...string) {
	parts := make([]string, 0, len(items)+1)
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if len(parts) == 0 {
		return
	}
	if draft := strings.TrimSpace(t.ta.Value()); draft != "" {
		parts = append(parts, draft)
	}
	t.ta.SetValue(strings.Join(parts, "\n\n"))
	t.refilterSlashItems()
	t.recalcComponentSize()
}

// slashToken 提取正在输入的斜杠命令前缀，含空白则返回 false。
func slashToken(text string) (string, bool) {
	if !strings.HasPrefix(text, "/") || strings.ContainsAny(text, " \t\n") {
		return "", false
	}
	return text, true
}

// refilterSlashItems 根据当前输入框内容重新过滤斜杠命令并更新浮层显隐。
func (t *TUI) refilterSlashItems() {
	tok, ok := slashToken(t.ta.Value())
	if !ok {
		t.slashPopup.switchVisibility(false)
		return
	}

	var matched []api.SkillItem
	for _, it := range t.fetchSlashItems() {
		if strings.HasPrefix(it.Cmd, tok) {
			matched = append(matched, it)
		}
	}
	if len(matched) == 0 {
		t.slashPopup.switchVisibility(false)
		return
	}
	t.slashPopup.setItems(matched)
	t.slashPopup.switchVisibility(true)
}
