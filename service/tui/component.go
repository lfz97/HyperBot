package tui

import (
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// NewPrettyTextArea 创建并聚焦主输入框。
func NewPrettyTextArea(width int, height int, charLimit int) (textarea.Model, tea.Cmd) {
	ta := textarea.New()
	ta.SetWidth(width)
	ta.SetHeight(height)
	ta.CharLimit = charLimit
	ta.ShowLineNumbers = false
	ta.DynamicHeight = true
	ta.MinHeight = height
	ta.MaxHeight = height + 4
	// 解耦动态可见高度(MaxHeight=5)与内容视觉行上限，避免超过 5 行后 InsertNewline 被锁死。
	ta.MaxContentHeight = 100000

	// 重绑换行快捷键，防止默认的 enter 换行先于外部提交拦截生效。
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "alt+enter", "ctrl+j"))

	style := textarea.DefaultStyles(false)
	style.Focused.Base = lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("62")).
		Padding(0, 1).
		Foreground(cFgBase)
	style.Focused.Text = lipgloss.NewStyle().Foreground(cFgBase)
	style.Focused.CursorLine = lipgloss.NewStyle()

	ta.SetStyles(style)

	cmd := ta.Focus()
	return ta, cmd
}

// NewPrettyViewport 创建指定尺寸的展示视口。
func NewPrettyViewport(width int, height int) viewport.Model {
	vp := viewport.New()
	vp.SetHeight(height)
	vp.SetWidth(width)
	return vp
}

const titleHeight = 2 // 浮层标题与下方空行合计行数

// overlayBoxStyle 定义浮层通用边框与内边距，供渲染与尺寸扣减共用。
var overlayBoxStyle = lipgloss.NewStyle().
	Border(lipgloss.RoundedBorder()).
	BorderForeground(lipgloss.Color("62")).
	Padding(1, 2)

// recalcComponentSize 根据当前终端尺寸重算各主界面组件宽高。
func (t *TUI) recalcComponentSize() {
	if t.width <= 0 || t.height <= 0 {
		return
	}
	componentWidth := t.componentWidth()
	t.ta.SetWidth(componentWidth)
	t.vp.SetWidth(componentWidth)
	t.bottom.SetWidth(componentWidth)

	bottomHeight := lipgloss.Height(t.bottom.View())
	todoHeight := 0
	if t.todoText != "" {
		todoHeight = lipgloss.Height(t.todoText)
	}
	queuedHeight := 0
	if t.queuedText != "" {
		queuedHeight = lipgloss.Height(t.queuedText)
	}
	maxHeight := t.height - lipgloss.Height(t.ta.View()) - bottomHeight - todoHeight - queuedHeight
	if maxHeight < 1 {
		maxHeight = 1
	}
	viewportHeight := min(maxHeight, max(1, t.vp.TotalLineCount()+1)) // 未满屏时按内容高度+1行收缩
	wasBottom := t.vp.AtBottom()                                      // 须在 SetHeight 前记录，防止 todo 栏压矮视口后丢失贴底跟随
	t.vp.SetHeight(viewportHeight)
	if wasBottom {
		t.vp.GotoBottom()
	}
}

// draw 组合主界面各组件并叠加可见浮层。
func (t *TUI) blankCanvas() string {
	if t.width > 0 && t.height > 0 {
		return lipgloss.NewStyle().Width(t.width).Height(t.height).Render("")
	}
	return ""
}

func (t *TUI) draw() string {
	cfg := t.configPageView()
	// 首次启动未配置时以空白画布承载配置页，隐藏主界面组件。
	if cfg != "" && !t.cfgPage.dismissible {
		return t.overlayCentered(configBoxWidth, configBoxHeight, t.blankCanvas(), cfg)
	}
	if t.agentCreate != nil && t.agentCreate.isVisible() && !t.agentCreate.dismissible {
		return t.overlayCentered(agentCreateBoxWidth, agentCreateBoxHeight, t.blankCanvas(), t.agentCreate.View(t.width, t.height))
	}
	// 首次启动多 Agent 选择时同样以空白画布承载，未选定前隐藏主界面组件。
	if t.agentList != nil && t.agentList.isVisible() && !t.agentList.dismissible {
		return t.overlayCentered(agentBoxWidth, agentBoxHeight, t.blankCanvas(), t.agentList.View(t.width, t.height))
	}

	messageView := t.vp.View()
	textAreaView := t.ta.View()
	bottomView := t.bottom.View()
	leftPaddingView := lipgloss.NewStyle().Width(t.leftPadding).Height(t.height).Render("")
	rightPaddingView := lipgloss.NewStyle().Width(t.rightPadding).Height(t.height).Render("")

	blocks := []string{messageView}
	if t.todoText != "" {
		blocks = append(blocks, t.todoText)
	}
	if t.queuedText != "" {
		blocks = append(blocks, t.queuedText)
	}
	blocks = append(blocks, textAreaView, bottomView)
	content := lipgloss.JoinVertical(lipgloss.Left, blocks...)

	content = lipgloss.JoinHorizontal(lipgloss.Left, leftPaddingView, content, rightPaddingView)
	if t.slashPopup.isVisible() {
		content = t.overlayCentered(slashBoxWidth, slashBoxHeight, content, t.slashPopup.View(t.width, t.height))
	}
	if t.resume.isVisible() {
		content = t.overlayCentered(resumeBoxWidth, resumeBoxHeight, content, t.resume.View(t.width, t.height))
	}
	if t.agentList.isVisible() {
		content = t.overlayCentered(agentBoxWidth, agentBoxHeight, content, t.agentList.View(t.width, t.height))
	}
	if t.modelList.isVisible() {
		content = t.overlayCentered(modelBoxWidth, modelBoxHeight, content, t.modelList.View(t.width, t.height))
	}
	if t.agentCreate != nil && t.agentCreate.isVisible() {
		content = t.overlayCentered(agentCreateBoxWidth, agentCreateBoxHeight, content, t.agentCreate.View(t.width, t.height))
	}
	if cfg != "" {
		content = t.overlayCentered(configBoxWidth, configBoxHeight, content, cfg)
	}
	return content
}

// overlayCentered 将浮层内容居中叠加在背景图层上方。
func (t *TUI) overlayCentered(boxW, boxH int, back string, front string) string {
	boxW = min(boxW, t.width)
	boxH = min(lipgloss.Height(front)+overlayBoxStyle.GetVerticalFrameSize(), boxH, t.height)

	box := overlayBoxStyle.
		Width(boxW).
		Height(boxH).
		Render(front)
	x := max(0, (t.width-lipgloss.Width(box))/2)
	y := max(0, (t.height-lipgloss.Height(box))/2)

	content := lipgloss.NewCompositor(
		lipgloss.NewLayer(back),
		lipgloss.NewLayer(box).X(x).Y(y).Z(1),
	).Render()

	return content
}
