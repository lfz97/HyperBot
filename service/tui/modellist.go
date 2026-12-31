package tui

import (
	"fmt"
	"strconv"
	"strings"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	modelBoxWidth  = 84
	modelBoxHeight = 16
	modelMinTextW  = 24
	modelColGap    = 2

	modelTitle    = "Select Model  (↑/↓ select · enter switch · e edit · d del · esc cancel)"
	modelAddLabel = "+ Add model"
)

// modelList 管理 /model 模型选择、编辑入口与新增入口浮层的状态与列对齐渲染。
type modelList struct {
	items      []api.ModelPreset
	visible    bool
	busy       bool
	errText    string
	scrollList // index 0..len(items)-1 为已有预设，len(items) 为 "+ Add model"
}

func newModelList() *modelList { return &modelList{scrollList: newScrollList()} }

func (m *modelList) isVisible() bool { return m.visible }

func (m *modelList) boxSize() (int, int) { return modelBoxWidth, modelBoxHeight }

func (m *modelList) rowCount() int { return len(m.items) + 1 }

func (m *modelList) isAddSelected() bool { return m.index == len(m.items) }

func (m *modelList) selectedPreset() (api.ModelPreset, bool) {
	if m.index < 0 || m.index >= len(m.items) {
		return api.ModelPreset{}, false
	}
	return m.items[m.index], true
}

func (m *modelList) open(items []api.ModelPreset) {
	m.items = append([]api.ModelPreset(nil), items...)
	m.index = 0
	for i, it := range m.items {
		if it.Current {
			m.index = i
			break
		}
	}
	m.busy = false
	m.errText = ""
	m.visible = true
}

func (m *modelList) setItems(items []api.ModelPreset) {
	prev, hadPrev := m.selectedPreset()
	m.items = append([]api.ModelPreset(nil), items...)
	m.errText = ""
	if hadPrev {
		for i, it := range m.items {
			if it.Preset == prev.Preset {
				m.index = i
				return
			}
		}
	}
	for i, it := range m.items {
		if it.Current {
			m.index = i
			return
		}
	}
	if m.index >= m.rowCount() {
		m.index = max(0, m.rowCount()-1)
	}
	if m.index < 0 {
		m.index = 0
	}
}

// openModelPicker 拉取最新模型预设列表并打开 /model 选择浮层。
func (t *TUI) openModelPicker() {
	t.modelList.open(t.client.Models(t.currentTarget().AgentID))
}

// handleKey 模态处理 /model 浮层的上下选择、Enter 切换/新增、e 编辑、d 删除与 Esc 关闭。
func (m *modelList) handleKey(t *TUI, msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := msg.String()

	if m.busy {
		return busyModalKey(t, input)
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		m.visible = false
		m.errText = ""
		return t, nil
	case "down":
		m.moveDown(m.rowCount())
		return t, nil
	case "up":
		m.moveUp(m.rowCount())
		return t, nil
	case "enter":
		if m.isAddSelected() {
			m.visible = false
			m.errText = ""
			t.modelPage.openAdd(true)
			return t, nil
		}
		if sel, ok := m.selectedPreset(); ok {
			m.busy = true
			m.errText = ""
			return t, t.switchModelCmd(t.currentTarget().AgentID, sel.Preset)
		}
		return t, nil
	case "e", "E":
		if sel, ok := m.selectedPreset(); ok {
			fields, found := t.client.ModelPresetFields(sel.Preset)
			if !found {
				m.errText = fmt.Sprintf("failed to load model preset %q", sel.Preset)
				return t, nil
			}
			m.visible = false
			m.errText = ""
			t.modelPage.openEdit(sel.Preset, fields, true)
		}
		return t, nil
	case "d", "D":
		if sel, ok := m.selectedPreset(); ok {
			m.busy = true
			m.errText = ""
			return t, t.deleteModelPresetCmd(sel.Preset)
		}
		return t, nil
	}
	return t, nil
}

func (m *modelList) handlePaste(t *TUI, _ tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t, nil
}

// View 按动态列对齐样式渲染 /model 选择浮层。
func (m *modelList) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(modelBoxWidth, modelBoxHeight, modelMinTextW, termWidth, termHeight)

	body := m.renderItems(textW)
	errBlock := ""
	errLines := 0
	if m.errText != "" {
		errs := renderModalError(m.errText, textW)
		errBlock = "\n" + strings.Join(errs, "\n") + "\n"
		errLines = 1 + len(errs)
	}

	// 行数：预设行 + (有预设时 1 空行) + "+ Add model" 行 + 标题与空行 + 错误行
	extraSep := 0
	if len(m.items) > 0 {
		extraSep = 1
	}
	contentH := len(m.items) + extraSep + 1 + titleHeight + errLines
	focusLine := m.index + titleHeight
	if m.isAddSelected() {
		focusLine = len(m.items) + extraSep + titleHeight
	}
	content := modelTitle + strings.Repeat("\n", titleHeight) + body + errBlock
	return m.renderViewport(textW, textH, contentH, focusLine, content)
}

type modelColumns struct {
	presetW int
	modelW  int
	apiW    int
	ctxW    int
	visionW int
}

func formatModelContext(n int) string {
	if n <= 0 {
		return "-"
	}
	if n >= 1000 {
		if n%1000 == 0 {
			return fmt.Sprintf("%dk", n/1000)
		}
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return strconv.Itoa(n)
}

func computeModelColumns(items []api.ModelPreset, availW int) modelColumns {
	var cols modelColumns
	if len(items) == 0 || availW <= 0 {
		return cols
	}

	presetNatural := 0
	modelNatural := 0
	apiNatural := 0
	ctxNatural := 0
	hasVision := false
	for _, it := range items {
		presetNatural = max(presetNatural, lipgloss.Width(it.Preset))
		modelNatural = max(modelNatural, lipgloss.Width(it.Model))
		apiNatural = max(apiNatural, lipgloss.Width(it.APIType))
		ctxNatural = max(ctxNatural, lipgloss.Width(formatModelContext(it.ContextWindow)))
		if it.Vision {
			hasVision = true
		}
	}

	maxPresetW := min(18, max(6, availW/3))
	cols.presetW = min(presetNatural, maxPresetW)
	if cols.presetW < 1 {
		cols.presetW = 1
	}
	cols.apiW = apiNatural
	cols.ctxW = ctxNatural
	if hasVision {
		cols.visionW = lipgloss.Width("vision")
	}

	minModelW := min(modelNatural, 10)

	metaW := func() int {
		w := 0
		if cols.apiW > 0 {
			w += modelColGap + cols.apiW
		}
		if cols.ctxW > 0 {
			w += modelColGap + cols.ctxW
		}
		if cols.visionW > 0 {
			w += modelColGap + cols.visionW
		}
		return w
	}

	// 窄终端按优先级依次隐藏次要列（vision -> context -> apitype），保护 preset 与 model 不折行。
	for cols.presetW+modelColGap+minModelW+metaW() > availW {
		switch {
		case cols.visionW > 0:
			cols.visionW = 0
		case cols.ctxW > 0:
			cols.ctxW = 0
		case cols.apiW > 0:
			cols.apiW = 0
		default:
			goto doneDrop
		}
	}
doneDrop:
	budget := availW - cols.presetW - modelColGap - metaW()
	if budget < 1 {
		budget = 1
	}
	cols.modelW = min(modelNatural, budget)
	return cols
}

func fitCellRight(s string, w int) string {
	if w <= 0 {
		return ""
	}
	out, sw := truncateW(s, w)
	if sw < w {
		return strings.Repeat(" ", w-sw) + out
	}
	return out
}

func (m *modelList) renderItems(textW int) string {
	availW := max(1, textW-modalRowPrefixW) // 扣除左侧 "▶ " / "  "
	cols := computeModelColumns(m.items, availW)
	gap := strings.Repeat(" ", modelColGap)

	var b strings.Builder
	for i, it := range m.items {
		selected := i == m.index

		presetCell := padRightW(it.Preset, cols.presetW)
		var meta strings.Builder
		if cols.modelW > 0 {
			meta.WriteString(gap)
			meta.WriteString(padRightW(it.Model, cols.modelW))
		}
		if cols.apiW > 0 {
			meta.WriteString(gap)
			meta.WriteString(padRightW(it.APIType, cols.apiW))
		}
		if cols.ctxW > 0 {
			meta.WriteString(gap)
			meta.WriteString(fitCellRight(formatModelContext(it.ContextWindow), cols.ctxW))
		}
		if cols.visionW > 0 && it.Vision {
			meta.WriteString(gap)
			meta.WriteString("vision")
		}
		metaStr := strings.TrimRight(meta.String(), " ")

		if selected {
			line := strings.TrimRight(presetCell+metaStr, " ")
			b.WriteString(renderSelectableRow(line, true) + "\n")
		} else {
			line := colorText(cFgBase, presetCell)
			if metaStr != "" {
				line += colorText(cFgMuted, metaStr)
			}
			b.WriteString(renderSelectableRow(line, false) + "\n")
		}
	}

	if len(m.items) > 0 {
		b.WriteByte('\n')
	}
	addSelected := m.isAddSelected()
	addBody := modelAddLabel
	if !addSelected {
		addBody = colorText(cFgSubtle, modelAddLabel)
	}
	b.WriteString(renderSelectableRow(addBody, addSelected) + "\n")
	return b.String()
}
