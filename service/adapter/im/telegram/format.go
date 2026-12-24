package telegram

import (
	"bytes"
	"html"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

var telegramMarkdownParser = goldmark.New(
	goldmark.WithExtensions(extension.Strikethrough),
)

// utf16Len 计算字符串按 UTF-16 代码单元计数的长度（BMP 字符计 1，emoji 等增补平面字符计 2）。
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		w := utf16.RuneLen(r)
		if w < 0 {
			w = 1
		}
		n += w
	}
	return n
}

func isAllowedTelegramURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "tg://")
}

// markdownToTelegramHTML 将 CommonMark + 删除线通过 goldmark AST 安全转换为 Telegram Bot API 支持的 HTML。
// 仅输出 Telegram 白名单标签（b, i, s, code, pre, blockquote, a），所有文本与属性均做 HTML 转义；
// 非 http/https/tg 协议链接按原文转义输出；保留 snake_case 下划线不作斜体解释。
func markdownToTelegramHTML(md string) string {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	src := []byte(md)
	doc := telegramMarkdownParser.Parser().Parse(text.NewReader(src))
	r := &tgHTMLRenderer{src: src}
	r.renderChildren(doc)
	return strings.TrimRight(r.buf.String(), "\n")
}

type tgHTMLRenderer struct {
	src       []byte
	buf       bytes.Buffer
	listDepth int
}

func (r *tgHTMLRenderer) renderChildren(n ast.Node) {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		r.renderNode(c)
	}
}

func (r *tgHTMLRenderer) writeBlockSep(n ast.Node) {
	if n.NextSibling() != nil {
		r.buf.WriteString("\n\n")
	}
}

func (r *tgHTMLRenderer) renderNode(n ast.Node) {
	switch node := n.(type) {
	case *ast.Document:
		r.renderChildren(node)

	case *ast.Heading:
		r.buf.WriteString("<b>")
		r.renderChildren(node)
		r.buf.WriteString("</b>")
		r.writeBlockSep(node)

	case *ast.Paragraph:
		r.renderChildren(node)
		if r.listDepth == 0 {
			r.writeBlockSep(node)
		}

	case *ast.TextBlock:
		r.renderChildren(node)

	case *ast.Blockquote:
		inner := &tgHTMLRenderer{src: r.src}
		inner.renderChildren(node)
		content := strings.TrimRight(inner.buf.String(), "\n")
		r.buf.WriteString("<blockquote>")
		r.buf.WriteString(content)
		r.buf.WriteString("</blockquote>")
		r.writeBlockSep(node)

	case *ast.FencedCodeBlock:
		lang := strings.TrimSpace(string(node.Language(r.src)))
		if sp := strings.IndexAny(lang, " \t"); sp >= 0 {
			lang = lang[:sp]
		}
		code := collectBlockLines(node, r.src)
		code = strings.TrimSuffix(code, "\n")
		escaped := html.EscapeString(code)
		if lang != "" {
			r.buf.WriteString(`<pre><code class="language-`)
			r.buf.WriteString(html.EscapeString(lang))
			r.buf.WriteString(`">`)
			r.buf.WriteString(escaped)
			r.buf.WriteString("</code></pre>")
		} else {
			r.buf.WriteString("<pre>")
			r.buf.WriteString(escaped)
			r.buf.WriteString("</pre>")
		}
		r.writeBlockSep(node)

	case *ast.CodeBlock:
		code := strings.TrimSuffix(collectBlockLines(node, r.src), "\n")
		r.buf.WriteString("<pre>")
		r.buf.WriteString(html.EscapeString(code))
		r.buf.WriteString("</pre>")
		r.writeBlockSep(node)

	case *ast.List:
		r.listDepth++
		idx := node.Start
		if idx <= 0 {
			idx = 1
		}
		for item := node.FirstChild(); item != nil; item = item.NextSibling() {
			if node.IsOrdered() {
				r.buf.WriteString(strconv.Itoa(idx))
				r.buf.WriteString(". ")
				idx++
			} else {
				r.buf.WriteString("• ")
			}
			r.renderChildren(item)
			if item.NextSibling() != nil {
				r.buf.WriteByte('\n')
			}
		}
		r.listDepth--
		if r.listDepth == 0 {
			r.writeBlockSep(node)
		}

	case *ast.ListItem:
		r.renderChildren(node)

	case *ast.ThematicBreak:
		r.buf.WriteString("---")
		r.writeBlockSep(node)

	case *ast.HTMLBlock:
		r.buf.WriteString(html.EscapeString(strings.TrimSuffix(collectBlockLines(node, r.src), "\n")))
		r.writeBlockSep(node)

	case *ast.RawHTML:
		for i := 0; i < node.Segments.Len(); i++ {
			seg := node.Segments.At(i)
			r.buf.WriteString(html.EscapeString(string(seg.Value(r.src))))
		}

	case *ast.Text:
		r.buf.WriteString(html.EscapeString(string(node.Segment.Value(r.src))))
		if node.HardLineBreak() || node.SoftLineBreak() {
			r.buf.WriteByte('\n')
		}

	case *ast.String:
		r.buf.WriteString(html.EscapeString(string(node.Value)))

	case *ast.CodeSpan:
		r.buf.WriteString("<code>")
		r.buf.WriteString(html.EscapeString(string(node.Text(r.src))))
		r.buf.WriteString("</code>")

	case *ast.Emphasis:
		tag := "i"
		if node.Level == 2 {
			tag = "b"
		}
		r.buf.WriteByte('<')
		r.buf.WriteString(tag)
		r.buf.WriteByte('>')
		r.renderChildren(node)
		r.buf.WriteString("</")
		r.buf.WriteString(tag)
		r.buf.WriteByte('>')

	case *east.Strikethrough:
		r.buf.WriteString("<s>")
		r.renderChildren(node)
		r.buf.WriteString("</s>")

	case *ast.Link:
		rawURL := string(node.Destination)
		if isAllowedTelegramURL(rawURL) {
			r.buf.WriteString(`<a href="`)
			r.buf.WriteString(html.EscapeString(rawURL))
			r.buf.WriteString(`">`)
			r.renderChildren(node)
			r.buf.WriteString("</a>")
		} else {
			r.buf.WriteByte('[')
			r.renderChildren(node)
			r.buf.WriteString("](")
			r.buf.WriteString(html.EscapeString(rawURL))
			r.buf.WriteByte(')')
		}

	case *ast.Image:
		alt := &tgHTMLRenderer{src: r.src}
		alt.renderChildren(node)
		rawURL := string(node.Destination)
		if isAllowedTelegramURL(rawURL) {
			r.buf.WriteString(`<a href="`)
			r.buf.WriteString(html.EscapeString(rawURL))
			r.buf.WriteString(`">`)
			if alt.buf.Len() > 0 {
				r.buf.Write(alt.buf.Bytes())
			} else {
				r.buf.WriteString(html.EscapeString(rawURL))
			}
			r.buf.WriteString("</a>")
		} else {
			r.buf.Write(alt.buf.Bytes())
		}

	case *ast.AutoLink:
		rawURL := string(node.URL(r.src))
		label := string(node.Label(r.src))
		if isAllowedTelegramURL(rawURL) {
			r.buf.WriteString(`<a href="`)
			r.buf.WriteString(html.EscapeString(rawURL))
			r.buf.WriteString(`">`)
			r.buf.WriteString(html.EscapeString(label))
			r.buf.WriteString("</a>")
		} else {
			r.buf.WriteString(html.EscapeString(label))
		}

	default:
		r.renderChildren(node)
	}
}

func collectBlockLines(n ast.Node, src []byte) string {
	var b strings.Builder
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(src))
	}
	return b.String()
}

func splitUTF16Chunks(text string, maxUnits int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if maxUnits <= 0 || utf16Len(text) <= maxUnits {
		return []string{text}
	}

	var chunks []string
	runes := []rune(text)
	start := 0
	for start < len(runes) {
		units := 0
		end := start
		lastNL := -1
		for end < len(runes) {
			w := utf16.RuneLen(runes[end])
			if w < 0 {
				w = 1
			}
			if units+w > maxUnits {
				break
			}
			units += w
			if runes[end] == '\n' {
				lastNL = end + 1
			}
			end++
		}
		if end == start {
			end = start + 1
		} else if end < len(runes) && lastNL > start+(end-start)/2 {
			end = lastNL
		}
		if part := strings.TrimSpace(string(runes[start:end])); part != "" {
			chunks = append(chunks, part)
		}
		start = end
	}
	return chunks
}
