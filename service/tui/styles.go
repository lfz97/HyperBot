package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// 展开 tab 为 4 空格，避免宽度测量计为 0 列而终端按制表位展开导致超宽。
const tabSpaces = "    "

const (
	hexPrimary       = "#6B50FF"
	hexInfo          = "#00A4FF"
	hexSuccess       = "#00FFB2"
	hexSuccessSubtle = "#12C78F"
	hexError         = "#EB4268"
	hexWarning       = "#F5EF34"
	hexFgBase        = "#ECEBF0"
	hexFgSubtle      = "#BFBCC8"
	hexFgMuted       = "#858392"
	hexFgMostSubtle  = "#605F6B"
	hexOnPrimary     = "#FFFAF1"
	hexUserFg        = "#DDD8FF"

	hexRuleBorder    = "#3A3943"
	hexCodeInlineBg  = "#333333"
	hexCodeBlockBg   = "#262626"
	hexSyntaxType    = "#4FBEFE"
	hexSyntaxString  = "#E8FE96"
	hexSyntaxAccent  = "#FF60FF"
	hexSyntaxReserve = "#FF84FF"
)

var (
	cPrimary       = lipgloss.Color(hexPrimary)
	cAccent        = lipgloss.Color("62")
	cInfo          = lipgloss.Color(hexInfo)
	cSuccess       = lipgloss.Color(hexSuccess)
	cSuccessSubtle = lipgloss.Color(hexSuccessSubtle)
	cError         = lipgloss.Color(hexError)
	cWarning       = lipgloss.Color(hexWarning)
	cFgBase        = lipgloss.Color(hexFgBase)
	cFgSubtle      = lipgloss.Color(hexFgSubtle)
	cFgMuted       = lipgloss.Color(hexFgMuted)
	cFgMostSubtle  = lipgloss.Color(hexFgMostSubtle)
	cOnPrimary     = lipgloss.Color(hexOnPrimary)
	cUserFg        = lipgloss.Color(hexUserFg)

	cToolLineIn  = cFgMostSubtle
	cToolLineOut = cSuccessSubtle

	cDiffAddBg    = lipgloss.Color("#303a30")
	cDiffAddGutBg = lipgloss.Color("#293229")
	cDiffDelBg    = lipgloss.Color("#3a3030")
	cDiffDelGutBg = lipgloss.Color("#332929")
)

func leftBorderStyle(c color.Color) lipgloss.Style {
	return lipgloss.NewStyle().
		PaddingLeft(1).
		BorderLeft(true).
		BorderStyle(lipgloss.NormalBorder()).
		BorderForeground(c)
}

var selectedItemStyle = lipgloss.NewStyle().Foreground(cAccent).Bold(true)

// selectionStyle 定义视口鼠标拖选时的反色高亮样式（主色底 + 浅色前景，适配代码块与 diff 背景）。
var selectionStyle = lipgloss.NewStyle().Background(cPrimary).Foreground(cOnPrimary)

var msgIndent = lipgloss.NewStyle().PaddingLeft(2)

var userBar = leftBorderStyle(cPrimary)

// thinkingQuote 生成指定宽度的思考块引用样式。
func thinkingQuote(w int) lipgloss.Style {
	return leftBorderStyle(cFgMostSubtle).
		Foreground(cFgMuted).
		Width(w - 1) // 扣除左边框 1 列
}

var errorTag = lipgloss.NewStyle().Padding(0, 1).Background(cError).Foreground(cOnPrimary)

var agentBadgeStyle = lipgloss.NewStyle().
	Foreground(cSuccess).
	Bold(true)

// agentBadge 渲染底部状态栏中当前 Agent 的绿色高亮名称。
func agentBadge(name string) string {
	return agentBadgeStyle.Render(name)
}

// normalizePlainText 剥除 ANSI 控制序列、统一换行符并展开 tab。
func normalizePlainText(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "")
	return strings.ReplaceAll(s, "\t", tabSpaces) // 展开 tab 以防终端制表位导致实宽越界
}

// wrapStatusText 清洗控制序列并展开 tab 后按宽度折行状态消息。
func wrapStatusText(s string, limit int) string {
	s = strings.TrimSpace(normalizePlainText(s))
	if limit < 10 {
		limit = 10
	}
	return ansi.Wrap(s, limit, "")
}

// wrapUserText 清洗控制序列、展开 tab 并保留缩进与换行后按宽度折行用户输入。
func wrapUserText(s string, limit int) string {
	s = strings.TrimRight(normalizePlainText(s), "\n")
	if limit < 10 {
		limit = 10
	}
	return ansi.Wrap(s, limit, "")
}

// truncateW 按终端显示列宽截断文本并补省略号，返回截断后文本与显示宽度。
func truncateW(s string, maxW int) (string, int) {
	if maxW <= 0 {
		return "", 0
	}
	if ansi.StringWidth(s) <= maxW {
		return s, ansi.StringWidth(s)
	}
	out := ansi.Truncate(s, maxW, "…")
	return out, ansi.StringWidth(out)
}

// padRightW 将文本截断并右补空格至 w 显示列。
func padRightW(s string, w int) string {
	if w <= 0 {
		return ""
	}
	out, sw := truncateW(s, w)
	if gap := w - sw; gap > 0 {
		return out + strings.Repeat(" ", gap)
	}
	return out
}

// renderModalError 将模态错误信息按宽度折行并生成带 `✗ ` 前缀的高亮行。
func renderModalError(errText string, textW int) []string {
	wrapped := strings.Split(wrapStatusText(errText, textW-2), "\n")
	out := make([]string, len(wrapped))
	for i, ln := range wrapped {
		prefix := "  "
		if i == 0 {
			prefix = "✗ "
		}
		out[i] = colorText(cError, prefix+ln)
	}
	return out
}

// colorLines 逐行包裹前景色，避免跨行 SGR 状态残留。
func colorLines(c color.Color, s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = colorText(c, ln)
	}
	return strings.Join(lines, "\n")
}

var errorTagW = lipgloss.Width(errorTag.Render("ERROR"))

// errText 渲染带 ERROR 徽章及悬挂缩进的多行错误消息。
func errText(text string, w int) string {
	limit := w - errorTagW - 1
	if limit < 10 {
		limit = 10
	}
	indent := strings.Repeat(" ", errorTagW+1)
	var lines []string
	for i, ln := range strings.Split(wrapStatusText(text, limit), "\n") {
		if i == 0 {
			lines = append(lines, errorTag.Render("ERROR")+" "+colorText(cFgSubtle, ln))
		} else {
			lines = append(lines, indent+colorText(cFgSubtle, ln))
		}
	}
	return strings.Join(lines, "\n")
}

func warnText(text string, w int) string {
	return colorLines(cWarning, wrapStatusText(text, w))
}

func slashEcho(text string) string {
	return colorText(cFgMuted, text)
}

func summaryText(text string, w int) string {
	return colorLines(cSuccessSubtle, wrapStatusText("summary generated:\n"+text, w))
}

// toolHeader 渲染工具块单行头部，截断工具名以防折行破坏点击行号定位。
func toolHeader(name string, expanded bool, limit int) string {
	arrow := "▸"
	if expanded {
		arrow = "▾"
	}
	prefix := colorText(cFgMostSubtle, arrow) + " "
	maxName := limit - 2
	if maxName < 1 {
		maxName = 1
	}
	return prefix + colorText(cInfo, ansi.Truncate(name, maxName, "…"))
}

// compactLine 剥除 ANSI、折叠换行为空格并展开 tab，输出单行纯文本。
func compactLine(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", tabSpaces)
	s = strings.ReplaceAll(s, "  ", " ")
	return strings.TrimSpace(s)
}

func noticeWarning(text string) string {
	return colorText(cWarning, text)
}

func noticeSub(text string) string {
	return colorText(cFgMuted, text)
}

const todoBarFrameW = 2 // 左竖线 1 列 + 左内边距 1 列

// todoBarBox 生成 TodoBar 容器样式（左竖线对齐输入框与消息流，全完成时切为绿色）。
func todoBarBox(allDone bool) lipgloss.Style {
	borderColor := cFgMostSubtle
	if allDone {
		borderColor = cSuccessSubtle
	}
	return leftBorderStyle(borderColor)
}

const queuedBarFrameW = 2 // 左竖线 1 列 + 左内边距 1 列

// queuedBarBox 生成待发队列区容器样式（左主色竖线，与用户消息块及 TodoBar 对齐）。
func queuedBarBox() lipgloss.Style {
	return leftBorderStyle(cPrimary)
}

// todoStyledLine 渲染带独立图标色与正文样式的单行文本。
func todoStyledLine(icon string, iconColor color.Color, body string, bodyColor color.Color, bold, strike bool) string {
	s := lipgloss.NewStyle().Foreground(bodyColor)
	if bold {
		s = s.Bold(true)
	}
	if strike {
		s = s.Strikethrough(true)
	}
	if icon == "" {
		return s.Render(body)
	}
	return colorText(iconColor, icon) + " " + s.Render(body)
}

func colorText(c color.Color, text string) string {
	return lipgloss.NewStyle().Foreground(c).Render(text)
}

func boldText(c color.Color, text string) string {
	return lipgloss.NewStyle().Foreground(c).Bold(true).Render(text)
}

// diffKindBg 返回 diff 行类型对应的行号列与内容列底色（ctx 返回 nil）。
func diffKindBg(kind string) (gut, con color.Color) {
	switch kind {
	case "add":
		return cDiffAddGutBg, cDiffAddBg
	case "del":
		return cDiffDelGutBg, cDiffDelBg
	}
	return nil, nil
}

// diffCell 渲染前景与底色同格样式，避免内层 reset 打断条纹底色。
func diffCell(fg, bg color.Color, text string) string {
	s := lipgloss.NewStyle().Foreground(fg)
	if bg != nil {
		s = s.Background(bg)
	}
	return s.Render(text)
}

// bgCell 渲染纯底色填充格以维持整行 diff 条纹连续。
func bgCell(bg color.Color, text string) string {
	return lipgloss.NewStyle().Background(bg).Render(text)
}

// bgSGRSeq 提取底色起始 SGR 序列，供 diff 折行续行手动续接底色。
func bgSGRSeq(c color.Color) string {
	pre, _, _ := strings.Cut(lipgloss.NewStyle().Background(c).Render("X"), "X")
	return pre
}
