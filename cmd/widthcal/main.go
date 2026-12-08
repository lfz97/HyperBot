package main

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
)

const target = 30

func cal(label, s string) {
	w := ansi.StringWidth(s)
	pad := target - w
	if pad < 1 {
		pad = 1
	}
	fmt.Printf("[%-4s] %s%s│← 第30列(按测量)\n", label, s, strings.Repeat(" ", pad))
}

func main() {
	fmt.Println("=== 终端宽度校准（在跑 TUI 的同一终端里执行）===")
	fmt.Println("内容行尾应顶到「│←」标记：没到=终端渲窄了，越过=渲宽了")
	fmt.Println()

	cal("基准", strings.Repeat("0123456789", 3))
	cal("中文", strings.Repeat("字", 15))
	cal("全角", strings.Repeat("？", 15))
	cal("对勾", strings.Repeat("✅", 15))
	cal("警告", strings.Repeat("⚠️", 15))
	cal("中点", strings.Repeat("·", 30))
	cal("省略", strings.Repeat("…", 30))
	cal("箭头", strings.Repeat("→", 30))
	cal("框线", strings.Repeat("─", 30))
	cal("混排", "项：Linux，lfz（测试）")

	fmt.Println()
	fmt.Println("=== 真实表格复现（glamour 同款配置）===")
	fmt.Println("（✅ 行与 OK 行的竖线应同列；错开=✅ 渲宽分歧）")
	fmt.Println()

	tbl := table.New().
		Width(116).
		Wrap(true).
		StyleFunc(func(_, col int) lipgloss.Style {
			return lipgloss.NewStyle().Inline(false).Margin(0, 1)
		}).
		Border(lipgloss.NormalBorder()).
		BorderTop(false).BorderLeft(false).BorderRight(false).BorderBottom(false).
		Headers("检查项", "状态", "结果").
		Row("运行环境", "✅", "Linux / amd64，用户 lfz，当前目录 /home/lfz/hyperbot").
		Row("系统时间", "✅", "2026-10-13 19:03（与日志时间戳一致）").
		Row("文件系统", "OK", "配置目录完整（hyperbot.yaml、skills、日志、memory.db）")
	fmt.Println(tbl.String())
}
