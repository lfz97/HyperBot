package tui

import (
	"math"
	"strings"
	"time"

	sp "charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/lucasb-eyer/go-colorful"
)

var (
	defaultDynamicSpinner []string = []string{
		"••••••••    ",
		" ••••••••   ",
		"  ••••••••  ",
		"   •••••••• ",
		"    ••••••••",
		"•    •••••••",
		"••    ••••••",
		"•••    •••••",
		"••••    ••••",
		"•••••    •••",
		"••••••    ••",
		"•••••••    •",
	}
	defaultStaticSpinner = lipgloss.NewStyle().
				Foreground(lipgloss.Color(colorful.Hsv(hueCenter, satBase, staticVal).Hex())).
				Render(strings.Repeat("•", 12))
)

const colorSteps = 36

// 渐变色相围绕输入框边框紫 (hue=240°) 往返偏移。
const (
	hueCenter = 240.0
	hueSwing  = 20.0
	satBase   = 0.56
	valBase   = 0.84
	staticVal = 0.55 // 静态轨明度低于边框，空闲时不抢视觉
)

// borderHue 计算当前相位对应的边框同系色相。
func borderHue(phase int) float64 {
	return hueCenter + hueSwing*math.Sin(2*math.Pi*float64(phase%360)/360)
}

// spinner 封装底部动态圆点动画与静态占位视图。
type spinner struct {
	spinner   sp.Model
	isRunning bool
	phase     int
	static    string
}

func NewSpinner(frames []string, static string, fps time.Duration) *spinner {
	return &spinner{
		spinner: sp.New(
			sp.WithSpinner(sp.Spinner{
				Frames: frames,
				FPS:    fps,
			}),
			sp.WithStyle(lipgloss.NewStyle().Foreground(lipgloss.Color("205")))),
		static: static,
	}
}

// Start 进入运行态并启动动画 tick 链。
func (s *spinner) Start() tea.Cmd {
	s.isRunning = true
	return s.spinner.Tick
}

// Stop 退出运行态，待处理帧将停止续链。
func (s *spinner) Stop() {
	s.isRunning = false
}

func (s *spinner) Update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case sp.TickMsg:
		if s.isRunning {
			var cmd tea.Cmd
			s.spinner, cmd = s.spinner.Update(m)

			s.phase += 360 / colorSteps
			c := colorful.Hsv(borderHue(s.phase), satBase, valBase)
			s.spinner.Style = lipgloss.NewStyle().Foreground(lipgloss.Color(c.Hex()))

			return cmd
		}
	}

	return nil
}

func (s *spinner) View() string {
	if s.isRunning {
		return s.spinner.View()
	} else {
		return s.static
	}

}
