package tui

import (
	"fmt"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

const tailThinkID = "tail:think"

const argSummaryMaxRunes = 60 // 折叠工具行参数摘要的最大显示宽度上限

// viewBlock 表示视图重组产出的单个渲染块。
type viewBlock struct {
	id   string // 空串表示不可折叠
	text string
}

// blockSpan 记录可折叠块在当前视图中的起始行号（仅当帧有效）。
type blockSpan struct {
	start int
	id    string
}

// scrollAnchor 记录点击折叠后用于钉住块头屏幕行的滚动锚点。
type scrollAnchor struct {
	id  string
	row int
	ver uint64 // 点击后的展开状态版本，防止旧帧误消费
}

// expandState 维护思考与工具块的并发安全展开状态及单调版本号。
type expandState struct {
	mu  sync.Mutex
	m   map[string]bool
	ver uint64
}

func newExpandState() *expandState { return &expandState{m: map[string]bool{}} }

func (e *expandState) expanded(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.m[id]
}

func (e *expandState) toggle(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := !e.m[id]
	e.m[id] = v
	e.ver++
	return v
}

func (e *expandState) version() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ver
}

// clearTail 清除流式尾段思考块的展开态；仅可在 applyFrame 状态迁移处调用，绝不可放入 composeView 重放路径。
func (e *expandState) clearTail() {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.m, tailThinkID)
	e.ver++
}

func (e *expandState) reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.m = map[string]bool{}
	e.ver++
}

// resetExpand 清空展开状态与锚点并强制下一轮立即重组。
func (t *TUI) resetExpand() {
	t.expand.reset()
	t.anchor = nil
	t.forceCompose.Store(true)
}

// thinkingBlock 根据展开态渲染思考块摘要行或完整引用块。
func (t *TUI) thinkingBlock(r string, id string, w int) string {
	if !t.expand.expanded(id) {
		return msgIndent.Render(thinkingCollapsedView(r))
	}
	return msgIndent.Render(thinkingExpandedHeader()) + "\n" + renderThinking(r, w) // renderThinking 已含 msgIndent，勿重复缩进
}

func thinkingCollapsedView(r string) string {
	return colorText(cFgMostSubtle, "▸ ") + colorText(cFgMuted,
		fmt.Sprintf("Thinking · %d chars", len([]rune(strings.TrimSpace(r)))))
}

func thinkingExpandedHeader() string {
	return colorText(cFgMostSubtle, "▾ ") + colorText(cFgMuted, "Thinking")
}

// toolBlock 根据展开态渲染工具块摘要行或完整详情。
func (t *TUI) toolBlock(entry *wireToolCall, result string, id string, w int) string {
	if !t.expand.expanded(id) {
		return msgIndent.Render(t.toolRender.toolCollapsedView(entry.name, []byte(entry.args), w))
	}
	return msgIndent.Render(t.toolRender.toolView(entry.name, []byte(entry.args), result, w))
}

// toolCollapsedView 渲染包含工具名与首个参数摘要的折叠单行。
func (r *toolRenderer) toolCollapsedView(name string, args []byte, w int) string {
	head := toolHeader(name, false, w-msgIndentW)
	budget := min(argSummaryMaxRunes, w-msgIndentW-2-ansi.StringWidth(head))
	if s := r.toolArgSummary(name, args, budget); s != "" {
		head += "  " + colorText(cFgMostSubtle, s)
	}
	return head
}

// toolArgSummary 提取并按显示宽度截断折叠工具行的参数摘要（路径优先，禁折行以防行号错位）。
func (r *toolRenderer) toolArgSummary(name string, args []byte, budget int) string {
	if budget <= 0 {
		return ""
	}
	obj, ok := decodeJSONObject(args)
	if !ok {
		return ""
	}
	if p := argPath(obj); p != "" {
		return ansi.Truncate(compactLine(p), budget, "…")
	}
	skip := codeArgFields[name]
	for _, row := range r.argRows(name, args) {
		if row.key != skip {
			return ansi.Truncate(compactLine(row.val), budget, "…")
		}
	}
	return ""
}

// flushTailBlocks 将流式累积的思考与正文作为独立块冲刷进视图并重置缓冲。
func (t *TUI) flushTailBlocks(blocks []viewBlock, tailReasoning, tailContent *strings.Builder, w int, id string) []viewBlock {
	if tailReasoning.Len() > 0 {
		blocks = append(blocks, viewBlock{id: id, text: t.thinkingBlock(tailReasoning.String(), id, w)})
		tailReasoning.Reset()
	}
	if tailContent.Len() > 0 {
		blocks = append(blocks, viewBlock{text: renderBody(tailContent.String(), w)})
		tailContent.Reset()
	}
	return blocks
}

// composeBlocks 用空行拼接渲染块并记录可折叠块的起始行号。
func composeBlocks(blocks []viewBlock) (string, []blockSpan) {
	var sb strings.Builder
	var spans []blockSpan
	cur := 0
	for i, b := range blocks {
		if i > 0 {
			sb.WriteString("\n\n")
			cur++
		}
		if b.id != "" {
			spans = append(spans, blockSpan{start: cur, id: b.id})
		}
		sb.WriteString(b.text)
		cur += strings.Count(b.text, "\n") + 1
	}
	return sb.String(), spans
}

// headerIDAt 根据视口内容行号匹配可折叠块首行 ID。
func headerIDAt(spans []blockSpan, line int) (string, bool) {
	for _, s := range spans {
		if s.id != "" && s.start == line {
			return s.id, true
		}
	}
	return "", false
}

func spanByID(spans []blockSpan, id string) (blockSpan, bool) {
	for _, s := range spans {
		if s.id == id {
			return s, true
		}
	}
	return blockSpan{}, false
}

func (t *TUI) hasVisibleModal() bool {
	return t.cfgPage.isVisible() ||
		(t.agentCreate != nil && t.agentCreate.isVisible()) ||
		(t.modelList != nil && t.modelList.isVisible()) ||
		(t.agentList != nil && t.agentList.isVisible()) ||
		(t.slashPopup != nil && t.slashPopup.isVisible()) ||
		(t.resume != nil && t.resume.isVisible())
}

// mouseClickHandler 处理消息区左键点击，切换块折叠态并设置滚动锚点。
func (t *TUI) mouseClickHandler(m tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	if m.Button != tea.MouseLeft || t.hasVisibleModal() {
		return t, nil
	}
	if m.Y >= t.vp.Height() { // 忽略视口下方点击，防止上滚回看时误命中屏幕外块头
		return t, nil
	}
	line := m.Y + t.vp.YOffset()
	id, ok := headerIDAt(t.spans, line)
	if !ok {
		return t, nil
	}
	t.expand.toggle(id)
	t.anchor = &scrollAnchor{id: id, row: m.Y, ver: t.expand.version()}
	t.forceCompose.Store(true) // 绕过 compose 节流以即时反馈
	return t, nil
}
