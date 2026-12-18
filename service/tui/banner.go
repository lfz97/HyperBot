package tui

import (
	"fmt"
	"strconv"
	"strings"

	"HyperBot/service/api"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	bannerGradientFrom = "#4FC3F7"
	bannerGradientTo   = "#A78BFA"

	bannerTitle     = "HyperBot"
	bannerVersion   = "v4"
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

// banner 持有启动横幅字标与结构化系统信息。
type banner struct {
	logo []string
	info api.StartupInfo
}

func newBanner(info api.StartupInfo) *banner {
	return &banner{
		logo: bannerLogo,
		info: info,
	}
}

// infoPairs 返回横幅右侧展示的顺序化 (label, value) 键值偶。
func (b *banner) infoPairs() [][2]string {
	return [][2]string{
		{"model", fmt.Sprintf("%s %d", b.info.Model, b.info.ContextWindow)},
		{"endpoint", b.info.Endpoint},
		{"cwd", b.info.CWD},
		{"tools", fmt.Sprintf("%d · skills %d · mcp %d", b.info.Tools, b.info.Skills, b.info.MCP)},
		{"session", fmt.Sprintf("%s · %s", b.info.Agent, b.info.Session)},
	}
}

// infoLines 把结构化数据排版为"label  value"信息行（排版归 TUI）。
func (b *banner) infoLines() []string {
	pairs := b.infoPairs()
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = fmt.Sprintf("%-13s%s", p[0], p[1])
	}
	return out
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

	pairs := b.infoPairs()
	stats := make([]string, 0, len(pairs))
	for _, p := range pairs {
		label := fmt.Sprintf("%-13s", p[0])
		if p[1] == "" {
			stats = append(stats, colorText(cFgMuted, label))
		} else {
			stats = append(stats, colorText(cFgMuted, label)+colorText(cFgSubtle, p[1]))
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
			right, _ := truncateW(stats[i], rightW)
			s.WriteString(padRightW(lcell, bannerLogoW) + gap + right)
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
		out, _ := truncateW(s, width)
		return out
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

// headlines 直接从结构化数据生成紧凑模式摘要行。
func (b *banner) headlines() []string {
	line2 := fmt.Sprintf("%s %d", b.info.Model, b.info.ContextWindow)
	if line2 != "" {
		line2 += fmt.Sprintf(" · tools %d · skills %d · mcp %d", b.info.Tools, b.info.Skills, b.info.MCP)
	}
	return []string{
		brandText(bannerTitle + " " + bannerVersion),
		subText(line2),
		subText(b.info.CWD),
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
		return padRightW(styleFn(plain), w)
	}
	padL := (w - pw) / 2
	padR := w - pw - padL
	return strings.Repeat(" ", padL) + styleFn(plain) + strings.Repeat(" ", padR)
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

// composeBanner 生成带前后空行的启动横幅文本。
func composeBanner(info api.StartupInfo, width int) string {
	b := newBanner(info)
	return "\n" + b.compose(width) + "\n\n"
}
