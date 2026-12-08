package tui

import (
	"bytes"
	"fmt"
	"image/color"
	"io"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/x/ansi"
)

// codeStyle 构建代码块语法高亮主题样式。
var codeStyle = sync.OnceValue(func() *chroma.Style {
	s, _ := chroma.NewStyle("hyperbot", chroma.StyleEntries{
		chroma.Text:          "#BFBCC8",
		chroma.Comment:       "#605F6B",
		chroma.Keyword:       "#00A4FF",
		chroma.KeywordType:   "#4FBEFE",
		chroma.LiteralString: "#E8FE96",
		chroma.LiteralNumber: "#00FFB2",
		chroma.Name:          "#BFBCC8",
		chroma.NameFunction:  "#12C78F",
		chroma.NameClass:     "#6B50FF",
		chroma.NameBuiltin:   "#FF60FF",
		chroma.NameTag:       "#FF60FF",
		chroma.NameAttribute: "#4FBEFE",
		chroma.Operator:      "#BFBCC8",
		chroma.Punctuation:   "#E8FE96",
	})
	return s
})

// lexerFor 按文件名匹配并回退内容分析获取 chroma lexer。
func lexerFor(filename, source string) chroma.Lexer {
	l := lexers.Match(filename)
	if l == nil {
		l = lexers.Analyse(source)
	}
	if l == nil {
		l = lexers.Fallback
	}
	return l
}

// highlightCode 对源码执行 24-bit ANSI 语法高亮，可选为每个 token 注入底色。
func highlightCode(source, filename string, bg color.Color) string {
	l := lexerFor(filename, source)
	// 禁用 EnsureLF: true，避免 chroma v2.27.0 触发 "unknown state" panic。
	it, err := l.Tokenise(nil, source)
	if err != nil {
		return source
	}
	var buf bytes.Buffer
	if err := chromaFormatter(bg).Format(&buf, codeStyle(), it); err != nil {
		return source
	}
	return buf.String()
}

// chromaFormatter 无底色时复用 terminal16m，指定底色时逐 token 渲染以防 reset 冲掉底色。
func chromaFormatter(bg color.Color) chroma.Formatter {
	if bg == nil {
		if f := formatters.Get("terminal16m"); f != nil {
			return f
		}
		return formatters.Fallback
	}
	return chroma.FormatterFunc(func(w io.Writer, style *chroma.Style, it chroma.Iterator) error {
		for token := it(); token != chroma.EOF; token = it() {
			entry := style.Get(token.Type)
			s := lipgloss.NewStyle().Background(bg)
			if entry.Bold == chroma.Yes {
				s = s.Bold(true)
			}
			if entry.Underline == chroma.Yes {
				s = s.Underline(true)
			}
			if entry.Italic == chroma.Yes {
				s = s.Italic(true)
			}
			if entry.Colour.IsSet() {
				s = s.Foreground(lipgloss.Color(entry.Colour.String()))
			}
			if _, err := io.WriteString(w, s.Render(token.Value)); err != nil {
				return err
			}
		}
		return nil
	})
}

// codeBlockLines 渲染带右对齐行号的高亮代码块并按上限截断。
func codeBlockLines(path, content string, startLine, avail int) []string {
	if avail < 10 {
		avail = 10
	}
	if startLine < 1 {
		startLine = 1
	}
	lines := strings.Split(cleanBlock(content), "\n")
	total := len(lines)
	if total > blockMaxLines {
		lines = lines[:blockMaxLines]
	}
	// 整段高亮后再按行拆分，保持多行语法状态连续。
	hl := strings.Split(highlightCode(strings.Join(lines, "\n"), path, nil), "\n")
	if len(hl) < len(lines) {
		hl = lines
	}
	maxLine := startLine + len(lines) - 1
	numW := len(fmt.Sprintf("%d", maxLine))
	bodyW := avail - numW - 2
	if bodyW < 4 {
		bodyW = 4
	}
	var out []string
	for i, ln := range hl {
		num := colorText(cFgMostSubtle, fmt.Sprintf("%*d", numW, startLine+i))
		body := ansi.Truncate(ln, bodyW, "…")
		out = append(out, num+"  "+body)
	}
	if total > blockMaxLines {
		note := fmt.Sprintf("… %d lines total, showing first %d", total, blockMaxLines)
		out = append(out, colorText(cFgMostSubtle,
			fmt.Sprintf("%*s  %s", numW, "", truncateRunes(note, bodyW))))
	}
	return out
}
