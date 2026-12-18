package tui

import (
	"encoding/json"
	"fmt"
	"strings"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	xansi "github.com/charmbracelet/x/ansi"
)

// composeView 全量重放消息日志，生成整屏视图文本与可折叠块行号索引。
func (t *TUI) composeView(st *pullState) (string, []blockSpan) {
	recs := t.fetchRecords(st.target)
	var blocks []viewBlock
	if st.bannerDone {
		blocks = append(blocks, viewBlock{text: strings.Trim(st.banner, "\n")})
	}
	w := st.width

	tailReasoning := &strings.Builder{}
	tailContent := &strings.Builder{}
	toolBuf := map[string]*wireToolCall{}
	for i, line := range recs {
		var rec wireRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}

		if rec.Type == "delta" {
			var m wireMessage
			if rec.Msg == nil || json.Unmarshal(rec.Msg, &m) != nil {
				continue
			}
			if m.Role == "tool" {
				// delta 先到结果时立即消费缓冲，后续定稿不再命中。
				if entry, result := takeToolResult(&m, toolBuf); entry != nil {
					id := fmt.Sprintf("tool:%d", i)
					blocks = append(blocks, viewBlock{id: id, text: t.toolBlock(entry, result, id, w)})
				}
			} else {
				tailReasoning.WriteString(m.ReasoningContent)
				tailContent.WriteString(m.Content)
				bufferToolCalls(&m, toolBuf, false)
			}

		} else if rec.Type == "message" {
			var m wireMessage
			if rec.Msg == nil || json.Unmarshal(rec.Msg, &m) != nil {
				continue
			}
			if m.Role == "tool" {
				if entry, result := takeToolResult(&m, toolBuf); entry != nil {
					id := fmt.Sprintf("tool:%d", i)
					blocks = append(blocks, viewBlock{id: id, text: t.toolBlock(entry, result, id, w)})
				}
			} else {
				bufferToolCalls(&m, toolBuf, true)
				// 优先使用定稿思考内容，否则消费流式累积；尾段展开态仅在 applyFrame 清理。
				thinkID := fmt.Sprintf("think:%d", i)
				if m.ReasoningContent != "" {
					blocks = append(blocks, viewBlock{id: thinkID,
						text: t.thinkingBlock(m.ReasoningContent, thinkID, w)})
				} else if tailReasoning.Len() > 0 {
					blocks = append(blocks, viewBlock{id: thinkID,
						text: t.thinkingBlock(tailReasoning.String(), thinkID, w)})
				}
				tailReasoning.Reset()
				if strings.TrimSpace(m.Content) != "" {
					blocks = append(blocks, viewBlock{text: renderBody(m.Content, w)})
				}
				tailContent.Reset()
			}

		} else if rec.Type == "slash" {
			// slash 记录只携带命令名，"/" 前缀由 TUI 补。
			blocks = t.flushTailBlocks(blocks, tailReasoning, tailContent, w, fmt.Sprintf("think:%d", i))
			blocks = append(blocks, viewBlock{text: slashView(rec.Cmd, w)})
		} else if view := boundaryViews[rec.Type]; view != nil {
			// 边界记录前先冲刷流式尾段，并以当前记录序号固定其块 ID。
			blocks = t.flushTailBlocks(blocks, tailReasoning, tailContent, w, fmt.Sprintf("think:%d", i))
			blocks = append(blocks, viewBlock{text: view(rec.Text, w)})
		}
	}
	// 末尾活跃流式尾段暂用伪 ID，待定稿或边界记录冲刷。
	blocks = t.flushTailBlocks(blocks, tailReasoning, tailContent, w, tailThinkID)
	if st.lastFatal != nil && st.lastFatal.Text != "" {
		blocks = append(blocks, viewBlock{text: renderFatal(st.lastFatal.Text, w)})
	}
	st.todo = renderTodoBar(t.fetchTodo(st.target), w)
	return composeBlocks(blocks)
}

func slashView(cmd string, _ int) string {
	if cmd != "" && !strings.HasPrefix(cmd, "/") {
		cmd = "/" + cmd
	}
	return slashEcho(cmd)
}

func warnView(text string, w int) string { return msgIndent.Render(warnText(text, w-msgIndentW)) }

func errView(text string, w int) string { return msgIndent.Render(errText(text, w-msgIndentW)) }

func summaryView(text string, w int) string { return msgIndent.Render(summaryText(text, w-msgIndentW)) }

// boundaryViews 映射边界记录类型到对应的单块渲染函数。
var boundaryViews = map[string]func(text string, w int) string{
	"user":    userBlock,
	"warn":    warnView,
	"error":   errView,
	"summary": summaryView,
}

// bufferToolCalls 合并增量或定稿工具调用参数至 toolBuf；定稿消息会覆盖流式片段，避免参数重复拼接。
func bufferToolCalls(m *wireMessage, toolBuf map[string]*wireToolCall, overwrite bool) {
	for i, tc := range m.ToolCalls {
		key := tc.ID
		if key == "" {
			key = fmt.Sprintf("#%d", i)
		}
		entry := toolBuf[key]
		if entry == nil {
			entry = &wireToolCall{}
			toolBuf[key] = entry
		}
		if tc.Function.Name != "" {
			entry.name = tc.Function.Name
		}
		args := tc.Function.Arguments
		if overwrite {
			if args != "" {
				entry.args = args
			}
		} else {
			entry.args += args
		}
	}
}

// takeToolResult 按 ToolID 取出并消费已缓冲的工具调用，无匹配返回 nil。
func takeToolResult(m *wireMessage, toolBuf map[string]*wireToolCall) (*wireToolCall, string) {
	entry := toolBuf[m.ToolID]
	if entry == nil {
		return nil, ""
	}
	delete(toolBuf, m.ToolID)
	return entry, m.Content
}

// renderThinking 将思考文本渲染为带左竖线的纯文本引用块。
func renderThinking(r string, w int) string {
	gw := w - msgIndentW - thinkingFrameW
	if gw < 10 {
		gw = 10
	}
	return msgIndent.Render(thinkingQuote(gw).Render(r))
}

// userBlock 渲染带主色左竖线的纯文本用户消息块（原样保留字符、缩进与换行）。
func userBlock(text string, w int) string {
	gw := w - userBarFrameW
	if gw < 10 {
		gw = 10
	}
	return userBar.Render(colorLines(cUserFg, wrapUserText(text, gw)))
}

const msgIndentW = 2

const thinkingFrameW = 2

const userBarFrameW = 2

// renderBody 扣除左缩进宽度后用 glamour 渲染助手正文。
func renderBody(content string, w int) string {
	gw := w - msgIndentW
	if gw < 10 {
		gw = 10
	}
	out, err := renderMarkdownMain(content, gw)
	if err != nil {
		out = content
	}
	out = stripGlamourPad(out)
	return msgIndent.Render(strings.TrimRight(out, "\n"))
}

// stripGlamourPad 仅去除 glamour 首尾空行；不可用正则剥行尾填充，以免误删闭合 SGR 导致表格错位。
func stripGlamourPad(out string) string {
	return strings.Trim(out, "\n\r")
}

// renderNotice 按通知类型渲染底部单行提示文本；coded 通知的文案由 TUI 拼装。
func renderNotice(kind, code string, params map[string]string) string {
	switch kind {
	case "new_conversation":
		return noticeNewConversation()
	case "cancelled":
		return noticeCancelled()
	case "cleared":
		return noticeCleared()
	}
	text := noticeText(code, params)
	if text == "" {
		return ""
	}
	if kind == "success" {
		return noticeSuccess(text)
	}
	if kind == "warning" {
		return noticeWarning(text)
	}
	return noticeSub(text)
}

// noticeText 把引擎的结构化通知原因翻译成展示文案（含 UI 自己的命令名）。
func noticeText(code string, params map[string]string) string {
	p := func(k string) string { return params[k] }
	switch code {
	case "busy_new":
		return "agent is running, try /new later"
	case "busy_goal":
		return "agent is running, try /goal later"
	case "busy_clear":
		return "agent is running, try again later"
	case "busy_resume":
		return "agent is running, try /resume later"
	case "busy_reload":
		if ids := p("agents"); ids != "" {
			return "agent is running (" + ids + "), try /reload later"
		}
		return "agent is running, try /reload later"
	case "busy_config":
		if ids := p("agents"); ids != "" {
			return "agent is running (" + ids + "), try /model later"
		}
		return "agent is running, try /model later"
	case "busy_model":
		if ids := p("agents"); ids != "" {
			return "agent is running (" + ids + "), try /model later"
		}
		return "agent is running, try /model later"
	case "model_switched":
		if mdl := p("model"); mdl != "" {
			return "switched model to " + p("preset") + " (" + mdl + ")"
		}
		return "switched model to " + p("preset")
	case "model_added":
		if mdl := p("model"); mdl != "" {
			return "added model " + p("preset") + " (" + mdl + ")"
		}
		return "added model " + p("preset")
	case "model_updated":
		if mdl := p("model"); mdl != "" {
			return "updated model " + p("preset") + " (" + mdl + ")"
		}
		return "updated model " + p("preset")
	case "model_unknown":
		return "unknown model preset " + p("preset") + ", use /model to list them"
	case "model_switch_failed":
		return "failed to switch model: " + p("err")
	case "queue_full":
		if max := p("max"); max != "" {
			return "message queue full (max " + max + ")"
		}
		return "message queue full"
	case "agent_unknown":
		return "unknown agent " + p("id") + ", use /agent to list them"
	case "agent_switched":
		return "switched to agent " + p("id")
	case "agent_created":
		return "created agent " + p("id")
	case "agent_create_failed":
		return "failed to create agent: " + p("err")
	case "config_updated":
		return "config updated"
	case "config_reloaded":
		return "config reloaded"
	case "agent_reloaded":
		return "agent " + p("id") + " reloaded"
	case "reload_usage":
		return "usage: /reload [all]"
	case "goal_usage":
		return "usage: /goal <objective>"
	case "goal_started":
		return "goal started"
	case "goal_failed":
		return "failed to start goal: " + p("err")
	case "engine_not_ready":
		return "engine is not ready"
	case "resume_empty":
		return "no previous sessions in this workspace, try /resume all"
	case "resume_empty_all":
		return "no previous sessions"
	case "resume_failed":
		return "failed to read session list: " + p("err")
	case "resumed":
		return "resumed session " + p("id")
	case "obs_unsupported":
		return fmt.Sprintf("observability service %q is not supported, tracing disabled", p("service"))
	case "obs_start_failed":
		return "observability start failed (" + p("err") + "): tracing disabled"
	case "obs_enabled":
		return "langfuse tracing enabled"
	case "config_reload_failed":
		return "config reload failed, using previous config: " + p("err")
	case "agent_ignored":
		return "ignored invalid agent config: " + p("err")
	case "agent_start_failed":
		return "failed to start agent " + p("id") + ": " + p("err")
	case "session_db_dir_failed":
		return "sqlite session db directory create failed (" + p("err") + "), fallback to in-memory session service"
	case "session_service_failed":
		return "sqlite session service failed (" + p("err") + "), fallback to in-memory session service"
	case "boot_config_folder_created":
		return "config folder not found, created default"
	case "boot_skills_folder_created":
		return "skills folder not found, created default"
	case "boot_log_unwritable":
		return "log file not writable, framework logs discarded"
	case "taskrun_waiting":
		return "background Worker running; waiting for completion..."
	}
	return ""
}

const hintSpinnerW = 12 // 底部 spinner 固定占宽，hint 须扣除该宽度

// composeHint 按可用宽度逐档降级生成底部常驻操作提示。
func composeHint(running bool, w int) string {
	return composeHintForWidth(running, w-hintSpinnerW)
}

// composeHintForWidth 在给定右侧剩余宽度下逐档降级生成底部常驻操作提示。
func composeHintForWidth(running bool, avail int) string {
	full := "type / for commands · click ▸ to expand"
	if running {
		full = "esc to interrupt · " + full
	}
	short := "/ commands · click ▸"
	if running {
		short = "esc interrupt · / · click ▸"
	}
	tiny := "/ · ▸"
	if running {
		tiny = "esc · / · ▸"
	}
	for _, h := range []string{full, short, tiny} {
		if xansi.StringWidth(h) <= avail {
			return noticeSub(h)
		}
	}
	return noticeSub("▸")
}

// renderFatal 渲染并折行终端终态错误提示。
func renderFatal(text string, w int) string {
	return errText(text, w)
}

// newGlamourRenderer 创建终端 markdown 渲染器（过窄宽度回退至 80）。
func newGlamourRenderer(w int) (*glamour.TermRenderer, error) {
	if w < 40 {
		w = 80
	}
	return glamour.NewTermRenderer(
		glamour.WithStyles(markdownStyle()),
		glamour.WithWordWrap(w),
	)
}

// renderMarkdownMain 渲染助手 markdown 正文。
func renderMarkdownMain(content string, w int) (string, error) {
	r, err := newGlamourRenderer(w)
	if err != nil {
		return "", err
	}
	return r.Render(content)
}

const (
	crushMargin     = 2
	crushListIndent = 2
)

func hexOf(c string) *string { return &c }

func markdownStyle() ansi.StyleConfig {
	return ansi.StyleConfig{
		Document: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{Color: hexOf("#ECEBF0")},
		},
		BlockQuote: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{},
			Indent:         new(uint(crushMargin)),
			IndentToken:    new(string("│ ")),
		},
		List: ansi.StyleList{LevelIndent: crushListIndent},
		Heading: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				BlockSuffix: "\n",
				Color:       hexOf("#00A4FF"),
				Bold:        new(bool(true)),
			},
		},
		H1: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "# ",
				Color:  hexOf("#6B50FF"),
				Bold:   new(bool(true)),
			},
		},
		H2: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "## "}},
		H3: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "### "}},
		H4: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "#### "}},
		H5: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "##### "}},
		H6: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "###### ",
				Color:  hexOf("#12C78F"),
				Bold:   new(bool(false)),
			},
		},
		Strikethrough: ansi.StylePrimitive{CrossedOut: new(bool(true))},
		Emph:          ansi.StylePrimitive{Italic: new(bool(true))},
		Strong:        ansi.StylePrimitive{Bold: new(bool(true))},
		HorizontalRule: ansi.StylePrimitive{
			Color:  hexOf("#3A3943"),
			Format: "\n--------\n",
		},
		Item:        ansi.StylePrimitive{BlockPrefix: "• "},
		Enumeration: ansi.StylePrimitive{BlockPrefix: ". "},
		Task: ansi.StyleTask{
			StylePrimitive: ansi.StylePrimitive{},
			Ticked:         "[✓] ",
			Unticked:       "[ ] ",
		},
		Link:     ansi.StylePrimitive{Color: hexOf("#00A4FF"), Underline: new(bool(true))},
		LinkText: ansi.StylePrimitive{Color: hexOf("#12C78F"), Bold: new(bool(true))},
		Image:    ansi.StylePrimitive{Color: hexOf("#FF60FF"), Underline: new(bool(true))},
		ImageText: ansi.StylePrimitive{
			Color:  hexOf("#858392"),
			Format: "Image: {{.text}} →",
		},
		Code: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix:          " ",
				Suffix:          " ",
				Color:           hexOf("#EB4268"),
				BackgroundColor: hexOf("#333333"), // 纯中性灰，避免暗底终端泛蓝
			},
		},
		CodeBlock: ansi.StyleCodeBlock{
			StyleBlock: ansi.StyleBlock{
				StylePrimitive: ansi.StylePrimitive{Color: hexOf("#3A3943")},
				Margin:         new(uint(crushMargin)),
			},
			Chroma: &ansi.Chroma{
				Text:            ansi.StylePrimitive{Color: hexOf("#BFBCC8")},
				Error:           ansi.StylePrimitive{Color: hexOf("#FFFAF1"), BackgroundColor: hexOf("#EB4268")},
				Comment:         ansi.StylePrimitive{Color: hexOf("#605F6B")},
				CommentPreproc:  ansi.StylePrimitive{Color: hexOf("#FF60FF")},
				Keyword:         ansi.StylePrimitive{Color: hexOf("#00A4FF")},
				KeywordReserved: ansi.StylePrimitive{Color: hexOf("#FF84FF")},
				KeywordType:     ansi.StylePrimitive{Color: hexOf("#4FBEFE")},
				Operator:        ansi.StylePrimitive{Color: hexOf("#BFBCC8")},
				Punctuation:     ansi.StylePrimitive{Color: hexOf("#E8FE96")},
				Name:            ansi.StylePrimitive{Color: hexOf("#BFBCC8")},
				NameBuiltin:     ansi.StylePrimitive{Color: hexOf("#FF60FF")},
				NameTag:         ansi.StylePrimitive{Color: hexOf("#FF60FF")},
				NameAttribute:   ansi.StylePrimitive{Color: hexOf("#4FBEFE")},
				NameClass:       ansi.StylePrimitive{Color: hexOf("#6B50FF"), Underline: new(bool(true)), Bold: new(bool(true))},
				NameDecorator:   ansi.StylePrimitive{Color: hexOf("#F5EF34")},
				NameFunction:    ansi.StylePrimitive{Color: hexOf("#12C78F")},
				LiteralNumber:   ansi.StylePrimitive{Color: hexOf("#00FFB2")},
				LiteralString:   ansi.StylePrimitive{Color: hexOf("#E8FE96")},
				Background:      ansi.StylePrimitive{BackgroundColor: hexOf("#262626")},
			},
		},
		Table: ansi.StyleTable{
			StyleBlock: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{}},
		},
		DefinitionDescription: ansi.StylePrimitive{BlockPrefix: "\n "},
	}
}
