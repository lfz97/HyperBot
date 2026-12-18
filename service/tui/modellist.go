package tui

import (
	"fmt"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	modelBoxWidth  = 84
	modelBoxHeight = 16
	modelMinTextW  = 24
	modelColGap    = 2

	modelTitle    = "Select Model  (↑/↓ select · enter switch · e edit · esc cancel)"
	modelAddLabel = "+ Add model"
)

// modelList 管理 /model 模型选择、编辑入口与新增入口浮层的状态与列对齐渲染。
type modelList struct {
	items   []wireModelPreset
	index   int // 0..len(items)-1 为已有预设，len(items) 为 "+ Add model"
	visible bool
	busy    bool
	errText string
	vp      viewport.Model
}

func newModelList() *modelList { return &modelList{vp: NewPrettyViewport(0, 1)} }

func (m *modelList) isVisible() bool { return m != nil && m.visible }

func (m *modelList) rowCount() int { return len(m.items) + 1 }

func (m *modelList) isAddSelected() bool { return m.index == len(m.items) }

func (m *modelList) selectedPreset() (wireModelPreset, bool) {
	if m.index < 0 || m.index >= len(m.items) {
		return wireModelPreset{}, false
	}
	return m.items[m.index], true
}

func (m *modelList) open(items []wireModelPreset) {
	m.items = append([]wireModelPreset(nil), items...)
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

func (m *modelList) moveUp() {
	n := m.rowCount()
	if n == 0 {
		return
	}
	m.index = (m.index - 1 + n) % n
}

func (m *modelList) moveDown() {
	n := m.rowCount()
	if n == 0 {
		return
	}
	m.index = (m.index + 1) % n
}

// openModelPicker 拉取最新模型预设列表并打开 /model 选择浮层。
func (t *TUI) openModelPicker() {
	if t.modelList == nil {
		return
	}
	t.modelList.open(t.fetchModels(t.currentTarget().agentID))
}

// modelKeyHandler 模态处理 /model 浮层的上下选择、Enter 切换/新增、e 编辑与 Esc 关闭。
func (t *TUI) modelKeyHandler(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := msg.String()
	ml := t.modelList

	if ml.busy {
		if input == "ctrl+c" {
			return t, tea.Quit
		}
		return t, nil
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		ml.visible = false
		ml.errText = ""
		return t, nil
	case "down":
		ml.moveDown()
		return t, nil
	case "up":
		ml.moveUp()
		return t, nil
	case "enter":
		if ml.isAddSelected() {
			ml.visible = false
			ml.errText = ""
			if t.cfgPage != nil {
				t.cfgPage.openAdd(true)
			}
			return t, nil
		}
		if sel, ok := ml.selectedPreset(); ok {
			ml.busy = true
			ml.errText = ""
			return t, t.switchModelCmd(t.currentTarget().agentID, sel.Preset)
		}
		return t, nil
	case "e", "E":
		if sel, ok := ml.selectedPreset(); ok {
			fields, found := t.fetchModelPresetFields(sel.Preset)
			if !found {
				ml.errText = fmt.Sprintf("failed to load model preset %q", sel.Preset)
				return t, nil
			}
			ml.visible = false
			ml.errText = ""
			if t.cfgPage != nil {
				t.cfgPage.openEdit(sel.Preset, fields, true)
			}
		}
		return t, nil
	}
	return t, nil
}

// View 按动态列对齐样式渲染 /model 选择浮层。
func (m *modelList) View(termWidth, termHeight int) string {
	boxW := min(modelBoxWidth, termWidth)
	boxH := min(modelBoxHeight, termHeight)
	st := overlayBoxStyle.Width(boxW).Height(boxH)
	textW := max(boxW-st.GetHorizontalFrameSize(), modelMinTextW)
	textH := max(1, boxH-st.GetVerticalFrameSize())

	body := m.renderItems(textW)
	errBlock := ""
	errLines := 0
	if m.errText != "" {
		wrapped := strings.Split(wrapStatusText(m.errText, textW-2), "\n")
		var eb strings.Builder
		eb.WriteByte('\n')
		for i, ln := range wrapped {
			prefix := "  "
			if i == 0 {
				prefix = "✗ "
			}
			eb.WriteString(colorText(cError, prefix+ln) + "\n")
		}
		errBlock = eb.String()
		errLines = 1 + len(wrapped)
	}

	// 行数：预设行 + (有预设时 1 空行) + "+ Add model" 行 + 标题与空行 + 错误行
	extraSep := 0
	if len(m.items) > 0 {
		extraSep = 1
	}
	contentH := len(m.items) + extraSep + 1 + titleHeight + errLines
	vpH := min(contentH, textH)
	m.vp.SetWidth(textW)
	m.vp.SetHeight(vpH)
	m.vp.SetContent(modelTitle + strings.Repeat("\n", titleHeight) + body + errBlock)

	focusLine := m.index + titleHeight
	if m.isAddSelected() {
		focusLine = len(m.items) + extraSep + titleHeight
	}
	m.vp.EnsureVisible(focusLine, 0, 0)
	return m.vp.View()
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

func computeModelColumns(items []wireModelPreset, availW int) modelColumns {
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
	if minModelW < 4 && modelNatural > 0 {
		minModelW = min(modelNatural, 4)
	}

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

func fitCellLeft(s string, w int) string {
	if w <= 0 {
		return ""
	}
	sw := lipgloss.Width(s)
	if sw > w {
		s, sw = truncateByWidth(s, w)
	}
	if sw < w {
		s += strings.Repeat(" ", w-sw)
	}
	return s
}

func fitCellRight(s string, w int) string {
	if w <= 0 {
		return ""
	}
	sw := lipgloss.Width(s)
	if sw > w {
		s, sw = truncateByWidth(s, w)
	}
	if sw < w {
		s = strings.Repeat(" ", w-sw) + s
	}
	return s
}

func (m *modelList) renderItems(textW int) string {
	availW := max(1, textW-2) // 扣除左侧 "▶ " / "  "
	cols := computeModelColumns(m.items, availW)
	gap := strings.Repeat(" ", modelColGap)

	var b strings.Builder
	for i, it := range m.items {
		selected := i == m.index
		prefix := "  "
		if selected {
			prefix = "▶ "
		}

		presetCell := fitCellLeft(it.Preset, cols.presetW)
		var meta strings.Builder
		if cols.modelW > 0 {
			meta.WriteString(gap)
			meta.WriteString(fitCellLeft(it.Model, cols.modelW))
		}
		if cols.apiW > 0 {
			meta.WriteString(gap)
			meta.WriteString(fitCellLeft(it.APIType, cols.apiW))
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
			b.WriteString(prefix + lipgloss.NewStyle().Foreground(lipgloss.Color("62")).Bold(true).Render(line) + "\n")
		} else {
			line := colorText(cFgBase, presetCell)
			if metaStr != "" {
				line += colorText(cFgMuted, metaStr)
			}
			b.WriteString(prefix + line + "\n")
		}
	}

	if len(m.items) > 0 {
		b.WriteByte('\n')
	}
	addSelected := m.isAddSelected()
	addPrefix := "  "
	addBody := colorText(cFgSubtle, modelAddLabel)
	if addSelected {
		addPrefix = "▶ "
		addBody = lipgloss.NewStyle().Foreground(lipgloss.Color("62")).Bold(true).Render(modelAddLabel)
	}
	b.WriteString(addPrefix + addBody + "\n")
	return b.String()
}
