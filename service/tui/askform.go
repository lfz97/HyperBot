package tui

// ask_user 模态：覆盖在最上层的问答表单。数据由引擎 AskJSON 经帧携带
// （frameMsg.ask），答案经 AnswerAskJSON 回传；Esc 取消走 CancelAsk。
//
// 交互约定：
//   - ↑/↓ 在当前问题的选项间移动；tab / ← / → 切换问题；
//   - enter 选定选项（最后一行为"自定义回答"，进入内联输入）；
//   - 每题答完后自动跳到下一个未答问题，全部答完自动提交；
//   - esc 在选项态取消整个表单（回填"未回答"并续跑）；在自定义输入态
//     先退回选项，再按一次才取消。

import (
	"encoding/json"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

const (
	askBoxWidth  = 92 //盒子总宽（含边框、padding）
	askBoxHeight = 30 //盒子总高上限（实际问题/选项受引擎侧上限约束）
	askMinTextW  = 24 //终端极窄时的兜底文本宽
	askMaxTextLn = 8  //问题正文最多展示行数（超出截断）
)

type askForm struct {
	batch   wireAskBatch
	tab     int
	cursor  []int
	answers map[string]wireAskAnswer
	editing bool
	input   textinput.Model
	visible bool
}

func newAskForm() *askForm {
	input := textinput.New()
	input.Prompt = "› " //自定义输入行的行首标记（默认样式的光标可见）
	input.Placeholder = ""
	input.CharLimit = 2000
	return &askForm{input: input, answers: map[string]wireAskAnswer{}}
}

func (a *askForm) isVisible() bool { return a != nil && a.visible }

// open 打开新批次：所有状态归零，焦点回到第一题。
func (a *askForm) open(batch wireAskBatch) {
	a.batch = batch
	a.tab = 0
	a.cursor = make([]int, len(batch.Questions))
	a.answers = make(map[string]wireAskAnswer, len(batch.Questions))
	a.editing = false
	a.input.Reset()
	a.input.Blur()
	a.visible = len(batch.Questions) > 0
}

// close 关闭并清空（提交/取消后调用）。
func (a *askForm) close() {
	a.visible = false
	a.editing = false
	a.input.Reset()
	a.input.Blur()
	a.batch = wireAskBatch{}
	a.cursor = nil
	a.answers = map[string]wireAskAnswer{}
}

func (a *askForm) current() *wireAskQuestion {
	if a.tab < 0 || a.tab >= len(a.batch.Questions) {
		return nil
	}
	return &a.batch.Questions[a.tab]
}

// rowCount 当前问题的可选行数（选项 + 可选的自定义行）。
func (a *askForm) rowCount(q *wireAskQuestion) int {
	n := len(q.Options)
	if q.AllowFreeText {
		n++
	}
	return n
}

func (a *askForm) onFreeTextRow(q *wireAskQuestion) bool {
	return q != nil && q.AllowFreeText && a.cursorAt() == len(q.Options)
}

func (a *askForm) cursorAt() int {
	if a.tab < 0 || a.tab >= len(a.cursor) {
		return 0
	}
	return a.cursor[a.tab]
}

// move 在当前问题的行之间循环移动。
func (a *askForm) move(delta int) {
	q := a.current()
	if q == nil {
		return
	}
	rows := a.rowCount(q)
	if rows <= 0 {
		return
	}
	a.cursor[a.tab] = (a.cursorAt() + delta + rows) % rows
}

// switchTab 切换问题并把光标对齐到已有答案（若有）。
func (a *askForm) switchTab(delta int) {
	n := len(a.batch.Questions)
	if n <= 1 {
		return
	}
	a.editing = false
	a.input.Blur()
	a.tab = (a.tab + delta + n) % n
	a.syncCursor(a.tab)
}

func (a *askForm) syncCursor(idx int) {
	if idx < 0 || idx >= len(a.batch.Questions) || idx >= len(a.cursor) {
		return
	}
	q := &a.batch.Questions[idx]
	a.cursor[idx] = 0
	ans, ok := a.answers[q.ID]
	if !ok {
		return
	}
	if len(ans.Selected) > 0 {
		for i, o := range q.Options {
			if o.Label == ans.Selected[0] {
				a.cursor[idx] = i
				return
			}
		}
	}
	if strings.TrimSpace(ans.FreeText) != "" && q.AllowFreeText {
		a.cursor[idx] = len(q.Options)
	}
}

// startEdit 进入自定义输入（保留已有自由文本）。
func (a *askForm) startEdit() tea.Cmd {
	a.editing = true
	a.input.Reset()
	if q := a.current(); q != nil {
		if ans, ok := a.answers[q.ID]; ok && ans.FreeText != "" {
			a.input.SetValue(ans.FreeText)
		}
	}
	return a.input.Focus()
}

// commitOption 记录选项答案并推进。
func (a *askForm) commitOption() {
	q := a.current()
	if q == nil || a.cursorAt() >= len(q.Options) {
		return
	}
	a.answers[q.ID] = wireAskAnswer{
		QuestionID: q.ID,
		Selected:   []string{q.Options[a.cursorAt()].Label},
		Answered:   true,
	}
	a.advance()
}

// commitFreeText 记录自由文本答案并推进。
func (a *askForm) commitFreeText(text string) {
	q := a.current()
	if q == nil {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	a.answers[q.ID] = wireAskAnswer{
		QuestionID: q.ID,
		FreeText:   text,
		Answered:   true,
	}
	a.editing = false
	a.input.Reset()
	a.input.Blur()
	a.advance()
}

// advance 跳到下一个未答问题；全部答完则停在原地（由调用方提交）。
func (a *askForm) advance() {
	n := len(a.batch.Questions)
	if n == 0 {
		return
	}
	for i := 1; i <= n; i++ {
		idx := (a.tab + i) % n
		if !a.answers[a.batch.Questions[idx].ID].Answered {
			a.tab = idx
			a.syncCursor(idx)
			return
		}
	}
}

// complete 是否每题都有答案。
func (a *askForm) complete() bool {
	if len(a.batch.Questions) == 0 {
		return false
	}
	for _, q := range a.batch.Questions {
		ans, ok := a.answers[q.ID]
		if !ok || !ans.Answered {
			return false
		}
	}
	return true
}

func (a *askForm) answeredCount() int {
	n := 0
	for _, q := range a.batch.Questions {
		if a.answers[q.ID].Answered {
			n++
		}
	}
	return n
}

// reply 组装回传形状（按批次顺序，缺失项标记未回答）。
func (a *askForm) reply() wireAskReply {
	reply := wireAskReply{ID: a.batch.ID}
	for _, q := range a.batch.Questions {
		ans, ok := a.answers[q.ID]
		if !ok {
			ans = wireAskAnswer{QuestionID: q.ID}
		}
		ans.QuestionID = q.ID
		reply.Answers = append(reply.Answers, ans)
	}
	return reply
}

// ── 按键语义 ─────────────────────────────────────────────

// askKeyHandler 模态期间全量接管按键（不漏进 textarea）。
func (t *TUI) askKeyHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.String() {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		if t.ask.editing {
			// 自定义输入态先退回选项；再按一次才取消整个表单。
			t.ask.editing = false
			t.ask.input.Reset()
			t.ask.input.Blur()
			return t, nil
		}
		if t.engine.CancelAsk() {
			t.ask.close()
		}
		return t, nil
	}

	if t.ask.editing {
		if m.String() == "enter" {
			text := strings.TrimSpace(t.ask.input.Value())
			if text == "" {
				return t, nil
			}
			t.ask.commitFreeText(text)
			if t.ask.complete() {
				t.submitAsk()
			}
			return t, nil
		}
		var cmd tea.Cmd
		t.ask.input, cmd = t.ask.input.Update(m)
		return t, cmd
	}

	switch m.String() {
	case "up":
		t.ask.move(-1)
	case "down":
		t.ask.move(1)
	case "tab", "right":
		t.ask.switchTab(1)
	case "shift+tab", "left":
		t.ask.switchTab(-1)
	case "enter":
		q := t.ask.current()
		if q == nil {
			return t, nil
		}
		if t.ask.onFreeTextRow(q) {
			return t, t.ask.startEdit()
		}
		t.ask.commitOption()
		if t.ask.complete() {
			t.submitAsk()
		}
	}
	return t, nil
}

// submitAsk 提交答案；失败时保留弹框（引擎已写 notice），用户可重试。
func (t *TUI) submitAsk() bool {
	raw, err := json.Marshal(t.ask.reply())
	if err != nil {
		return false
	}
	if !t.engine.AnswerAskJSON(string(raw)) {
		return false
	}
	t.ask.close()
	return true
}

// ── 渲染 ────────────────────────────────────────────────

// View 渲染表单内容（尺寸夹取由 overlayCentered 负责）。
func (a *askForm) View(termWidth, termHeight int) string {
	if !a.isVisible() {
		return ""
	}
	boxW := min(askBoxWidth, termWidth)
	if boxW <= 0 {
		return ""
	}
	textW := boxW - overlayBoxStyle.GetHorizontalFrameSize()
	if textW < askMinTextW {
		textW = askMinTextW
	}
	a.input.SetWidth(max(10, textW-2))

	q := a.current()
	if q == nil {
		return ""
	}

	lines := make([]string, 0, askBoxHeight)
	hint := "↑/↓ select · tab switch · enter confirm · esc cancel"
	if a.editing {
		hint = "enter submit · esc back"
	}
	lines = append(lines, colorText(cInfo, "Ask User")+"  "+colorText(cFgMuted, hint))
	// 题目较多时不做整行标签（会撑破盒子），用页脚的 N/M 表示进度；
	// tab 键仍可逐题切换。
	if n := len(a.batch.Questions); n > 1 && n <= 6 {
		lines = append(lines, a.tabLine())
	}
	lines = append(lines, "")

	lines = append(lines, askWrapLines(q.Text, textW, askMaxTextLn)...)
	lines = append(lines, "")

	for i, opt := range q.Options {
		selected := i == a.cursorAt()
		prefix := "  "
		optLabel, _ := truncateByWidth(opt.Label, max(10, textW-2))
		label := optLabel
		if selected {
			prefix = "▶ "
			label = colorText(cPrimary, label)
		} else {
			label = colorText(cFgBase, label)
		}
		lines = append(lines, prefix+label)
		if opt.Description != "" {
			desc, _ := truncateByWidth(opt.Description, max(10, textW-4))
			lines = append(lines, "    "+colorText(cFgMuted, desc))
		}
	}
	if q.AllowFreeText {
		selected := a.cursorAt() == len(q.Options) && !a.editing
		label := "✎ 自定义回答…"
		if selected {
			lines = append(lines, "▶ "+colorText(cPrimary, label))
		} else {
			lines = append(lines, "  "+colorText(cFgMuted, label))
		}
	}

	if a.editing {
		lines = append(lines, "")
		lines = append(lines, a.input.View())
	}

	lines = append(lines, "")
	lines = append(lines, colorText(cFgMostSubtle, fmt.Sprintf(
		"question %d/%d · answered %d/%d",
		a.tab+1, len(a.batch.Questions), a.answeredCount(), len(a.batch.Questions),
	)))
	return strings.Join(lines, "\n")
}

// tabLine 多题时的标签行：▶ 当前、✓ 已答。
func (a *askForm) tabLine() string {
	parts := make([]string, 0, len(a.batch.Questions))
	for i, q := range a.batch.Questions {
		mark := " "
		if a.answers[q.ID].Answered {
			mark = "✓"
		}
		label := fmt.Sprintf("%s Q%d", mark, i+1)
		if i == a.tab {
			parts = append(parts, colorText(cPrimary, "["+label+"]"))
		} else {
			parts = append(parts, colorText(cFgMuted, " "+label+" "))
		}
	}
	return strings.Join(parts, " ")
}

// askWrapLines 按宽度折行并限制行数（超长问题截断，避免把选项挤出盒子）。
func askWrapLines(text string, width, maxLines int) []string {
	wrapped := wrapStatusText(text, max(10, width))
	lines := strings.Split(wrapped, "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		lines[maxLines-1] += " …"
	}
	return lines
}
