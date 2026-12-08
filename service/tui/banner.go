package tui

import (
	"fmt"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	bannerGradientFrom = "#4FC3F7"
	bannerGradientTo   = "#A78BFA"

	bannerTitle     = "HyperBot"
	bannerVersion   = "v3"
	bannerLogoGap   = 3
	bannerLogoW     = 19
	bannerRightMinW = 24 // 右栏宽度下限，低于则降级为紧凑布局
)

// bannerLogo 仅使用列宽恒为 1 的块元素，避免制表符在 CJK 终端按 2 列渲染导致错位。
var bannerLogo = []string{
	" ▄█▄           ▄█▄ ",
	"███████████████████",
	"█████  █████  █████",
	"▀█████████████████▀",
}

// banner 持有启动横幅字标与系统信息行。
type banner struct {
	logo []string
	info []string
}

func newBanner(infoLines []string) *banner {
	return &banner{
		logo: bannerLogo,
		info: infoLines,
	}
}

// compose 按可用宽度生成双栏或紧凑降级横幅文本。
func (b *banner) compose(width int) string {
	if twoCol := b.composeTwoCol(width); twoCol != "" {
		return twoCol
	}
	return b.composeCompact(width)
}

// composeTwoCol 渲染无边框双栏启动横幅，宽度不足时返回空串。
func (b *banner) composeTwoCol(width int) string {
	rightW := width - bannerLogoW - bannerLogoGap
	if rightW < bannerRightMinW {
		return ""
	}

	left := make([]string, 0, 1+len(b.logo))
	left = append(left, centerStyled(bannerTitle+" "+bannerVersion, bannerLogoW, brandText))
	left = append(left, b.coloredLogo()...)

	stats := make([]string, 0, len(b.info))
	for _, line := range b.info {
		if strings.TrimSpace(line) != "" {
			stats = append(stats, styleInfoLine(line))
		}
	}

	rows := max(len(left), len(stats))
	var s strings.Builder
	gap := strings.Repeat(" ", bannerLogoGap)
	for i := 0; i < rows; i++ {
		if i > 0 {
			s.WriteByte('\n')
		}
		var lcell string
		if i < len(left) {
			lcell = left[i]
		}
		if i < len(stats) {
			s.WriteString(fitWidth(lcell, bannerLogoW) + gap + clampWidth(stats[i], rightW))
		} else {
			s.WriteString(strings.TrimRight(lcell, " "))
		}
	}
	return s.String()
}

// composeCompact 渲染窄终端紧凑版启动横幅。
func (b *banner) composeCompact(width int) string {
	clamp := func(s string) string {
		if width <= 0 {
			return s
		}
		return clampWidth(s, width)
	}

	headlines := b.headlines()
	logo := b.coloredLogo()

	var s strings.Builder
	for i, row := range logo {
		line := row
		if i < len(headlines) && headlines[i] != "" {
			line += strings.Repeat(" ", bannerLogoGap) + headlines[i]
		}
		s.WriteString(clamp(line))
		if i < len(logo)-1 {
			s.WriteString("\n")
		}
	}
	return s.String()
}

// headlines 从信息行提取紧凑模式所需的摘要行。
func (b *banner) headlines() []string {
	m := make(map[string]string, len(b.info))
	for _, line := range b.info {
		if label, value := infoParts(line); label != "" {
			m[label] = value
		}
	}
	line2 := m["model"]
	if v := m["tools"]; v != "" {
		// 纯数字摘要前补回 tools 前缀以免丢失主语。
		if v[0] >= '0' && v[0] <= '9' {
			v = "tools " + v
		}
		if line2 != "" {
			line2 += " · "
		}
		line2 += v
	}
	return []string{
		brandText(bannerTitle + " " + bannerVersion),
		subText(line2),
		subText(m["cwd"]),
	}
}

// coloredLogo 生成纵向渐变上色的字标行。
func (b *banner) coloredLogo() []string {
	out := make([]string, len(b.logo))
	for i, row := range b.logo {
		t := 0.0
		if len(b.logo) > 1 {
			t = float64(i) / float64(len(b.logo)-1)
		}
		out[i] = colorText(lipgloss.Color(hexLerp(bannerGradientFrom, bannerGradientTo, t)), row)
	}
	return out
}

func brandText(text string) string {
	return lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color(bannerGradientFrom)).
		Render(text)
}

// centerStyled 按显示宽度对文本居中上色，超宽时截断补齐。
func centerStyled(plain string, w int, styleFn func(string) string) string {
	pw := ansi.StringWidth(plain)
	if pw >= w {
		return fitWidth(styleFn(plain), w)
	}
	padL := (w - pw) / 2
	padR := w - pw - padL
	return strings.Repeat(" ", padL) + styleFn(plain) + strings.Repeat(" ", padR)
}

// infoParts 按首个连续双空格拆分 "label  value" 信息行。
func infoParts(line string) (label, value string) {
	i := strings.Index(line, "  ")
	if i < 0 {
		return "", strings.TrimSpace(line)
	}
	return strings.TrimSpace(line[:i]), strings.TrimLeft(line[i:], " ")
}

// styleInfoLine 对齐并区分着色系统信息行的键与值。
func styleInfoLine(line string) string {
	i := strings.Index(line, "  ")
	if i < 0 {
		return subText(line)
	}
	valStart := i
	for valStart < len(line) && line[valStart] == ' ' {
		valStart++
	}
	labelPad := line[:valStart]
	value := line[valStart:]
	if value == "" {
		return colorText(cFgMuted, line)
	}
	return colorText(cFgMuted, labelPad) + colorText(cFgSubtle, value)
}

// hexLerp 对两个十六进制颜色执行线性插值。
func hexLerp(from, to string, t float64) string {
	parse := func(c string) (r, g, b float64) {
		c = strings.TrimPrefix(c, "#")
		if len(c) != 6 {
			return 0, 0, 0
		}
		rr, _ := strconv.ParseUint(c[0:2], 16, 8)
		gg, _ := strconv.ParseUint(c[2:4], 16, 8)
		bb, _ := strconv.ParseUint(c[4:6], 16, 8)
		return float64(rr), float64(gg), float64(bb)
	}
	r1, g1, b1 := parse(from)
	r2, g2, b2 := parse(to)
	r := uint8(r1 + (r2-r1)*t)
	g := uint8(g1 + (g2-g1)*t)
	b := uint8(b1 + (b2-b1)*t)
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

func subText(text string) string {
	return lipgloss.NewStyle().Foreground(cFgMuted).Render(text)
}

// fitWidth 将文本截断并右补空格至恰好 w 列。
func fitWidth(s string, w int) string {
	s = clampWidth(s, w)
	if pad := w - ansi.StringWidth(s); pad > 0 {
		s += strings.Repeat(" ", pad)
	}
	return s
}

// clampWidth 将文本截断至不超过 w 显示列。
func clampWidth(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if ansi.StringWidth(s) > w {
		s = ansi.Truncate(s, w-1, "…")
	}
	for ansi.StringWidth(s) > w {
		runes := []rune(s)
		if len(runes) == 0 {
			break
		}
		s = string(runes[:len(runes)-1])
	}
	return s
}

// composeBanner 生成带前后空行的启动横幅文本。
func composeBanner(infoLines []string, width int) string {
	b := newBanner(infoLines)
	return "\n" + b.compose(width) + "\n\n"
}
