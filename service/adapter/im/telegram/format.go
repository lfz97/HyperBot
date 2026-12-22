package telegram

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

var (
	tgLinkPattern   = regexp.MustCompile(`\[([^\]\n]+)\]\(([^)\s]+)\)`)
	tgBoldPattern   = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	tgStrikePattern = regexp.MustCompile(`~~([^~\n]+)~~`)
	tgItalicPattern = regexp.MustCompile(`\*([^*\s\n](?:[^*\n]*[^*\s\n])?)\*`)
)

// utf16Len 计算字符串按 UTF-16 代码单元计数的长度（BMP 字符计 1，emoji 等增补平面字符计 2）。
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func isAllowedTelegramURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "tg://")
}

// markdownToTelegramHTML 将常见 Markdown 子集安全转换为 Telegram Bot API 支持的 HTML。
// 代码块与行内代码优先隔离转义；其余文本全部 HTML 转义；保留 snake_case 中的下划线不作斜体解释。
func markdownToTelegramHTML(md string) string {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	lines := strings.Split(md, "\n")

	var out []string
	var inFence bool
	var fenceLang string
	var fenceLines []string
	var quoteLines []string

	flushQuote := func() {
		if len(quoteLines) == 0 {
			return
		}
		rendered := make([]string, len(quoteLines))
		for i, ql := range quoteLines {
			rendered[i] = renderInlineHTML(ql)
		}
		out = append(out, "<blockquote>"+strings.Join(rendered, "\n")+"</blockquote>")
		quoteLines = nil
	}

	flushFence := func() {
		escaped := html.EscapeString(strings.Join(fenceLines, "\n"))
		if fenceLang != "" {
			out = append(out, `<pre><code class="language-`+html.EscapeString(fenceLang)+`">`+escaped+`</code></pre>`)
		} else {
			out = append(out, "<pre>"+escaped+"</pre>")
		}
		inFence = false
		fenceLang = ""
		fenceLines = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inFence {
			if strings.HasPrefix(trimmed, "```") && strings.TrimSpace(strings.TrimPrefix(trimmed, "```")) == "" {
				flushFence()
				continue
			}
			fenceLines = append(fenceLines, line)
			continue
		}

		if strings.HasPrefix(trimmed, "```") {
			flushQuote()
			inFence = true
			lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
			if sp := strings.IndexAny(lang, " \t"); sp >= 0 {
				lang = lang[:sp]
			}
			fenceLang = lang
			fenceLines = nil
			continue
		}

		if strings.HasPrefix(trimmed, ">") {
			q := strings.TrimPrefix(trimmed, ">")
			q = strings.TrimPrefix(q, " ")
			quoteLines = append(quoteLines, q)
			continue
		}
		flushQuote()

		if heading, ok := parseMarkdownHeading(trimmed); ok {
			out = append(out, "<b>"+renderInlineHTML(heading)+"</b>")
			continue
		}

		out = append(out, renderInlineHTML(line))
	}

	if inFence {
		flushFence()
	}
	flushQuote()
	return strings.Join(out, "\n")
}

func parseMarkdownHeading(trimmed string) (string, bool) {
	level := 0
	for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level >= len(trimmed) || trimmed[level] != ' ' {
		return "", false
	}
	content := strings.TrimSpace(trimmed[level+1:])
	if content == "" {
		return "", false
	}
	return content, true
}

func renderInlineHTML(s string) string {
	var slots []string
	stash := func(fragment string) string {
		idx := len(slots)
		slots = append(slots, fragment)
		return fmt.Sprintf("\x00TGSLOT%d\x00", idx)
	}

	// 1. 先提取行内代码 `...`，防止内部字符被其他规则二次解释。
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '`' {
			end := strings.IndexByte(s[i+1:], '`')
			if end >= 0 {
				code := s[i+1 : i+1+end]
				b.WriteString(stash("<code>" + html.EscapeString(code) + "</code>"))
				i += end + 2
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	cur := b.String()

	// 2. HTML 转义所有非代码正文，之后仅写入白名单标签。
	cur = html.EscapeString(cur)

	// 3. 提取链接 [label](url)，仅放行 http/https/tg 协议。
	cur = tgLinkPattern.ReplaceAllStringFunc(cur, func(match string) string {
		sub := tgLinkPattern.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		label := sub[1]
		rawURL := html.UnescapeString(sub[2])
		if !isAllowedTelegramURL(rawURL) {
			return match
		}
		return stash(`<a href="` + html.EscapeString(rawURL) + `">` + label + `</a>`)
	})

	// 4. 加粗、删除线、保守斜体（不碰 snake_case 下划线）。
	cur = tgBoldPattern.ReplaceAllString(cur, "<b>$1</b>")
	cur = tgStrikePattern.ReplaceAllString(cur, "<s>$1</s>")
	cur = tgItalicPattern.ReplaceAllString(cur, "<i>$1</i>")

	// 5. 还原占位符。
	for i := len(slots) - 1; i >= 0; i-- {
		token := fmt.Sprintf("\x00TGSLOT%d\x00", i)
		cur = strings.ReplaceAll(cur, token, slots[i])
	}
	return cur
}

func splitTextChunks(text string, maxRunes int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	runes := []rune(text)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return []string{text}
	}
	var chunks []string
	remaining := runes
	for len(remaining) > 0 {
		if len(remaining) <= maxRunes {
			if part := strings.TrimSpace(string(remaining)); part != "" {
				chunks = append(chunks, part)
			}
			break
		}
		cut := maxRunes
		for i := maxRunes - 1; i >= maxRunes/2; i-- {
			if remaining[i] == '\n' {
				cut = i + 1
				break
			}
		}
		if part := strings.TrimSpace(string(remaining[:cut])); part != "" {
			chunks = append(chunks, part)
		}
		remaining = remaining[cut:]
	}
	return chunks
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
			w := 1
			if runes[end] > 0xFFFF {
				w = 2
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
