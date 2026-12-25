package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/color"
	"sort"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

const (
	argValueMaxRunes = 120
	blockMaxLines    = 40
)

// codeArgFields 指定从参数行摘除并按代码块高亮的参数字段。
var codeArgFields = map[string]string{
	"write_file": "Content",
}

// codeResultFields 指定需要渲染为高亮代码块的结果字段。
var codeResultFields = map[string]string{
	"read_file": "Content",
}

// argPath 从工具参数中提取目标文件路径以选择语法高亮 lexer。
func argPath(obj map[string]any) string {
	for _, k := range []string{"Path", "PathA", "Src", "OldPath"} {
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// ToolMapper 描述单个工具在展示层中的入参与结果字段顺序。
type ToolMapper struct {
	Name string   `json:"name"`
	In   []string `json:"in"`
	Out  []string `json:"out"`
}

// toolRenderer 按注入的字段映射表渲染工具块参数与结果，避免与引擎 tools 包直接耦合。
type toolRenderer struct {
	mappers map[string]*ToolMapper
}

func newToolRenderer(mappers []ToolMapper) *toolRenderer {
	if len(mappers) == 0 {
		return &toolRenderer{}
	}
	idx := make(map[string]*ToolMapper, len(mappers))
	for i := range mappers {
		m := mappers[i]
		idx[m.Name] = &m
	}
	return &toolRenderer{mappers: idx}
}

func (r *toolRenderer) mapper(name string) *ToolMapper {
	return r.mappers[name]
}

type kvRow struct{ key, val string }

type textBlock struct {
	text   string
	isDiff bool
}

// argRows 按参数映射顺序提取工具入参键值对，无映射时回落键排序或原文兜底。
func (r *toolRenderer) argRows(name string, args []byte) []kvRow {
	obj, _ := decodeJSONObject(args)
	return r.argRowsWithObject(name, args, obj)
}

func (r *toolRenderer) argRowsFromObject(name string, obj map[string]any) []kvRow {
	return rowsFromKeys(obj, r.orderedKeys(name, obj, true))
}

func (r *toolRenderer) argRowsWithObject(name string, args []byte, obj map[string]any) []kvRow {
	if len(args) == 0 {
		return nil
	}
	if obj != nil {
		return r.argRowsFromObject(name, obj)
	}
	if n, isArray := decodeJSONArray(args); isArray {
		return []kvRow{{key: "args", val: fmt.Sprintf("%d items", n)}}
	}
	s := truncateRunes(compactLine(string(args)), argValueMaxRunes)
	if s == "" || s == "{}" || s == "()" {
		return nil
	}
	return []kvRow{{key: "args", val: s}}
}

// rowsFromKeys 按给定键序提取非空参数键值对并单行截断。
func rowsFromKeys(obj map[string]any, keys []string) []kvRow {
	var rows []kvRow
	for _, k := range keys {
		v, ok := obj[k]
		if !ok || v == nil {
			continue
		}
		s := truncateRunes(compactLine(stringValue(v)), argValueMaxRunes)
		if s == "" {
			continue
		}
		rows = append(rows, kvRow{key: k, val: s})
	}
	return rows
}

func filterRowsExcluding(rows []kvRow, key string) []kvRow {
	out := rows[:0]
	for _, r := range rows {
		if r.key != key {
			out = append(out, r)
		}
	}
	return out
}

func truncationNote(total int) string {
	return fmt.Sprintf("… %d lines total, showing first %d", total, blockMaxLines)
}

// orderedKeys 按映射定义、数字键序或字典序返回字段提取顺序。
func (r *toolRenderer) orderedKeys(name string, obj map[string]any, in bool) []string {
	var registered []string
	if m := r.mapper(name); m != nil {
		if in {
			registered = m.In
		} else {
			registered = m.Out
		}
	}
	if registered != nil { // 空切片表示有意不展示任何字段，仅 nil 走兜底排序
		return registered
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	// 数字键（如 grep 命中项）按数值升序排在前，非数字键按字典序排在后，
	// 避免出现 Note/Truncated 等附加字段时整体退回字典序（"0", "1", "10", "2"）。
	sort.Slice(keys, func(i, j int) bool {
		a, aErr := strconv.Atoi(keys[i])
		b, bErr := strconv.Atoi(keys[j])
		switch {
		case aErr == nil && bErr == nil:
			return a < b
		case aErr == nil:
			return true
		case bErr == nil:
			return false
		default:
			return keys[i] < keys[j]
		}
	})
	return keys
}

// marshalCompact 序列化紧凑单行 JSON，禁用 HTML 转义以防截断切碎转义序列。
func marshalCompact(v any) (string, bool) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // 防止把 &/< /> 转为 \u00xx 后在截断处产生乱码
	if err := enc.Encode(v); err != nil {
		return "", false
	}
	return strings.TrimRight(buf.String(), "\n"), true
}

// stringValue 将标量或复杂值转为紧凑显示文本。
func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if s, ok := marshalCompact(v); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func decodeJSONObject(data []byte) (map[string]any, bool) {
	if len(data) == 0 {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func decodeJSONArray(data []byte) (int, bool) {
	var arr []any
	if err := json.Unmarshal(data, &arr); err != nil {
		return 0, false
	}
	return len(arr), true
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// resultParts 将工具结果拆分为标量键值行与多行内容块，并回传已解码 JSON 对象以供复用。
func (r *toolRenderer) resultParts(name string, result string) ([]kvRow, []textBlock, map[string]any) {
	s := strings.TrimSpace(result)
	if s == "" || s == "{}" || s == "()" {
		return nil, nil, nil
	}
	if obj, ok := decodeJSONObject([]byte(s)); ok {
		skip := codeResultFields[name] // 代码字段由代码块单独渲染，不重复出行
		var rows []kvRow
		var blocks []textBlock
		appendField := func(k string) {
			if skip != "" && k == skip {
				return
			}
			v, exists := obj[k]
			if !exists || v == nil {
				return
			}
			str := stringValue(v)
			if expanded, ok := expandJSONList(str); ok {
				blocks = append(blocks, textBlock{text: expanded})
				return
			}
			if isMultiline(str) {
				blocks = append(blocks, textBlock{text: str, isDiff: isDiff(str)})
			} else {
				s := truncateRunes(compactLine(str), argValueMaxRunes)
				if s != "" {
					rows = append(rows, kvRow{key: k, val: s})
				}
			}
		}
		for _, k := range r.orderedKeys(name, obj, false) {
			appendField(k)
		}
		// 固定非空 Out 白名单未命中任何字段时（如 BeforeTool 拒绝返回 status/reason），兜底展示错误/拒绝信息；
		// 显式空切片 Out: []string{} 仍保持隐藏语义。
		if len(rows) == 0 && len(blocks) == 0 {
			if m := r.mapper(name); m != nil && len(m.Out) > 0 {
				for _, k := range []string{"status", "reason", "error", "Error"} {
					appendField(k)
				}
			}
		}
		return rows, blocks, obj
	}
	var str string
	if err := json.Unmarshal([]byte(s), &str); err != nil {
		str = s
	}
	if isMultiline(str) {
		return nil, []textBlock{{text: str, isDiff: isDiff(str)}}, nil
	}
	return []kvRow{{key: "result", val: truncateRunes(compactLine(str), argValueMaxRunes)}}, nil, nil
}

func isMultiline(s string) bool {
	return strings.Contains(strings.TrimSpace(s), "\n")
}

func isDiff(s string) bool {
	t := strings.TrimSpace(s)
	return strings.HasPrefix(t, "--- ") ||
		strings.HasPrefix(t, "diff --git") ||
		strings.HasPrefix(t, "@@ ")
}

// expandJSONList 将序列化在字符串中的非空 JSON 数组展开为逐行文本。
func expandJSONList(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if len(t) < 2 || t[0] != '[' {
		return "", false
	}
	var arr []any
	if err := json.Unmarshal([]byte(t), &arr); err != nil || len(arr) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(arr))
	for _, e := range arr {
		if str, ok := e.(string); ok {
			parts = append(parts, str)
		} else if b, ok := marshalCompact(e); ok {
			parts = append(parts, b)
		} else {
			return "", false
		}
	}
	return strings.Join(parts, "\n"), true
}

// cleanBlock 剥除 ANSI、统一换行并展开 tab，保留多行结构。
func cleanBlock(s string) string {
	return strings.TrimSpace(normalizePlainText(s))
}

func lineWrap(line string, c color.Color) string {
	return colorText(c, "│ ") + line
}

// diffHeaderVerbs 定义带 diff 输出工具的块头动作词。
var diffHeaderVerbs = map[string]string{
	"edit_file":  "Edit",
	"diff_files": "Diff",
}

// toolView 组装展开态工具块的头部、参数区与结果区。
func (r *toolRenderer) toolView(name string, args []byte, result string, w int) string {
	avail := w - msgIndentW - 4
	if avail < 10 {
		avail = 10
	}
	header := toolHeader(name, true, w-msgIndentW)

	argsObj, _ := decodeJSONObject(args)
	path := argPath(argsObj)

	argRowList := r.argRowsWithObject(name, args, argsObj)
	resRows, blocks, resObj := r.resultParts(name, result)

	// 响应侧代码块（read_file）与参数侧代码块（write_file）分属不同工具，互不影响。
	var resCodeLines, argCodeLines []string
	if resCode := codeResultFields[name]; resCode != "" && resObj != nil {
		if s, ok := resObj[resCode].(string); ok && strings.TrimSpace(s) != "" {
			startLine := 1
			if sl, hasSL := intField(resObj, "StartLine"); hasSL && sl > 0 {
				startLine = sl
				s = stripLineNumberPrefix(s, startLine)
			}
			resCodeLines = codeBlockLines(path, s, startLine, avail)
		}
	}
	if codeArg := codeArgFields[name]; codeArg != "" {
		argRowList = filterRowsExcluding(argRowList, codeArg)
		if argsObj != nil {
			if s, ok := argsObj[codeArg].(string); ok && strings.TrimSpace(s) != "" {
				argCodeLines = codeBlockLines(path, s, 1, avail)
			}
		}
	}

	all := make([]kvRow, 0, len(argRowList)+len(resRows))
	all = append(all, argRowList...)
	all = append(all, resRows...)
	if len(all) == 0 && len(blocks) == 0 && len(argCodeLines) == 0 && len(resCodeLines) == 0 {
		return header
	}

	kw := 0
	for _, r := range all {
		if n := ansi.StringWidth(r.key); n > kw {
			kw = n
		}
	}

	// diff 块头已含路径，摘除重复的 Path 参数行。
	diffHeader := ""
	if verb := diffHeaderVerbs[name]; verb != "" && path != "" {
		for _, b := range blocks {
			if b.isDiff {
				diffHeader = colorText(cInfo, "← "+verb) + " " + colorText(cFgSubtle, path)
				argRowList = filterRowsExcluding(argRowList, "Path")
				break
			}
		}
	}

	var inLines, outLines []string
	for _, r := range argRowList {
		inLines = append(inLines, kvRowLines(r, kw, avail, cFgMostSubtle)...)
	}
	inLines = append(inLines, argCodeLines...)
	for _, r := range resRows {
		outLines = append(outLines, kvRowLines(r, kw, avail, cFgMuted)...)
	}
	if diffHeader != "" {
		outLines = append(outLines, diffHeader, "")
	}
	for _, b := range blocks {
		outLines = append(outLines, renderBlock(b, avail, path)...)
	}
	outLines = append(outLines, resCodeLines...)

	lines := make([]string, 0, len(inLines)+len(outLines)+2)
	lines = append(lines, header)
	for _, l := range inLines {
		lines = append(lines, lineWrap(l, cToolLineIn))
	}
	// 段间空行不带竖线，使参数区与结果区竖线断开。
	if len(inLines) > 0 && len(outLines) > 0 {
		lines = append(lines, "")
	}
	for _, l := range outLines {
		lines = append(lines, lineWrap(l, cToolLineOut))
	}
	return strings.Join(lines, "\n")
}

// intField 从 JSON 对象提取兼容数字或字符串格式的整数值。
func intField(obj map[string]any, key string) (int, bool) {
	v, ok := obj[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

// stripLineNumberPrefix 剥除 read_file 自带的行号前缀，避免高亮与双列行号重复。
func stripLineNumberPrefix(content string, startLine int) string {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "")
	norm = strings.TrimSuffix(norm, "\n")
	lines := strings.Split(norm, "\n")
	stripped := make([]string, len(lines))
	for i, ln := range lines {
		expected := strconv.Itoa(startLine + i)
		trimmed := strings.TrimLeft(ln, " ")
		if strings.HasPrefix(trimmed, expected+" | ") {
			stripped[i] = trimmed[len(expected)+3:]
		} else if trimmed == expected+" |" {
			stripped[i] = ""
		} else {
			return content
		}
	}
	return strings.Join(stripped, "\n")
}

// kvRowLines 按可用显示宽度折行并着色对齐单条键值对。
func kvRowLines(r kvRow, kw, avail int, c color.Color) []string {
	prefix := "  " + padRightW(r.key, kw) + "  "
	prefixW := ansi.StringWidth(prefix)
	limit := avail - prefixW
	if limit < 4 {
		limit = 4
	}
	chunks := hardWrapIf(r.val, limit)
	lines := make([]string, len(chunks))
	for i, chunk := range chunks {
		p := prefix
		if i > 0 {
			p = strings.Repeat(" ", prefixW)
		}
		lines[i] = colorText(c, p+chunk)
	}
	return lines
}

// renderBlock 渲染普通多行文本或分流渲染 diff 内容块。
func renderBlock(b textBlock, avail int, path string) []string {
	if b.isDiff {
		return renderDiffBlock(b, path, avail)
	}
	all := strings.Split(cleanBlock(b.text), "\n")
	total := len(all)
	if total > blockMaxLines {
		all = all[:blockMaxLines]
	}
	out := make([]string, 0, len(all)+1)
	for _, l := range all {
		for _, chunk := range hardWrapIf(l, avail) {
			out = append(out, "  "+colorText(cFgMuted, chunk))
		}
	}
	if total > blockMaxLines {
		note := truncationNote(total)
		for _, chunk := range hardWrapIf(note, avail) {
			out = append(out, colorText(cFgMostSubtle, "  "+chunk))
		}
	}
	return out
}

// hardWrapIf 仅在显示宽度超限时按列硬折行。
func hardWrapIf(s string, limit int) []string {
	if limit < 1 || ansi.StringWidth(s) <= limit {
		return []string{s}
	}
	return strings.Split(ansi.Hardwrap(s, limit, false), "\n")
}
