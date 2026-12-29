package tui

import (
	"fmt"
	"strings"

	"HyperBot/service/api"
)

// composeView 全量重放消息日志，生成整屏视图文本与可折叠块行号索引。
func (t *TUI) composeView(st *pullState) (string, []blockSpan) {
	recs := t.client.Records(st.target)
	var blocks []viewBlock
	if st.bannerDone {
		blocks = append(blocks, viewBlock{text: strings.Trim(st.banner, "\n")})
	}
	w := st.width

	tailReasoning := &strings.Builder{}
	tailContent := &strings.Builder{}
	toolBuf := map[string]*wireToolCall{}
	for i, rec := range recs {
		switch rec.Type {
		case api.RecDelta, api.RecMessage:
			m := rec.Msg
			if m == nil {
				continue
			}
			if m.Role == "tool" {
				// delta 先到结果时立即消费缓冲，后续定稿不再命中。
				if entry, result := takeToolResult(m, toolBuf); entry != nil {
					id := fmt.Sprintf("tool:%d", i)
					blocks = append(blocks, viewBlock{id: id, text: t.toolBlock(entry, result, id, w)})
				}
				continue
			}
			if rec.Type == api.RecDelta {
				tailReasoning.WriteString(m.ReasoningContent)
				tailContent.WriteString(m.Content)
				bufferToolCalls(m, toolBuf, false)
				continue
			}
			bufferToolCalls(m, toolBuf, true)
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

		case api.RecSlash:
			// slash 记录只携带命令名，"/" 前缀由 TUI 补。
			blocks = t.flushTailBlocks(blocks, tailReasoning, tailContent, w, fmt.Sprintf("think:%d", i))
			blocks = append(blocks, viewBlock{text: slashView(rec.Cmd, w)})

		default:
			if view := boundaryViews[rec.Type]; view != nil {
				// 边界记录前先冲刷流式尾段，并以当前记录序号固定其块 ID。
				blocks = t.flushTailBlocks(blocks, tailReasoning, tailContent, w, fmt.Sprintf("think:%d", i))
				blocks = append(blocks, viewBlock{text: view(rec.Text, w)})
			}
		}
	}
	// 末尾活跃流式尾段暂用伪 ID，待定稿或边界记录冲刷。
	blocks = t.flushTailBlocks(blocks, tailReasoning, tailContent, w, tailThinkID)
	st.todo = renderTodoBar(t.client.Todo(st.target), w)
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

func systemView(text string, w int) string {
	gw := w - userBarFrameW
	if gw < 10 {
		gw = 10
	}
	return systemBar.Render(colorLines(cFgSubtle, wrapStatusText(text, gw)))
}

// boundaryViews 映射边界记录类型到对应的单块渲染函数。
var boundaryViews = map[string]func(text string, w int) string{
	api.RecUser:    userBlock,
	api.RecSystem:  systemView,
	api.RecWarn:    warnView,
	api.RecError:   errView,
	api.RecSummary: summaryView,
}

// bufferToolCalls 合并增量或定稿工具调用参数至 toolBuf；定稿消息会覆盖流式片段，避免参数重复拼接。
func bufferToolCalls(m *api.Message, toolBuf map[string]*wireToolCall, overwrite bool) {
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
func takeToolResult(m *api.Message, toolBuf map[string]*wireToolCall) (*wireToolCall, string) {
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
	out, err := renderMarkdownMain(content, w-msgIndentW)
	if err != nil {
		out = content
	}
	return msgIndent.Render(stripGlamourPad(out))
}

// stripGlamourPad 仅去除 glamour 首尾空行；不可用正则剥行尾填充，以免误删闭合 SGR 导致表格错位。
func stripGlamourPad(out string) string {
	return strings.Trim(out, "\n\r")
}
