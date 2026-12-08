package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/color"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	tools "HyperBot/service/engine/tools"
)

const (
	argValueMaxRunes = 120
	blockMaxLines    = 40

	// 展开 tab 为 4 空格，避免宽度测量计为 0 列而终端按制表位展开导致超宽。
	tabSpaces = "    "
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
	for _, k := range []string{"Path", "PathA", "File", "FilePath"} {
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func resultObjectOf(result string) map[string]any {
	obj, _ := decodeJSONObject([]byte(strings.TrimSpace(result)))
	return obj
}

// paramMappers 缓存按工具名索引的参数映射表（测试可临时替换）。
var paramMappers = indexMappers(tools.GetParamMapper())

func indexMappers(ms *tools.Mappers) map[string]*tools.ParamMapper {
	idx := make(map[string]*tools.ParamMapper, len(*ms))
	for _, m := range *ms {
		idx[m.Name] = m
	}
	return idx
}

type kvRow struct{ key, val string }

type textBlock struct {
	text   string
	isDiff bool
}

// argRows 按参数映射顺序提取工具入参键值对，无映射时回落键排序或原文兜底。
func argRows(name string, args []byte) []kvRow {
	if len(args) == 0 {
		return nil
	}
	if obj, ok := decodeJSONObject(args); ok {
		return rowsFromKeys(obj, orderedKeys(name, obj, true))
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

// orderedKeys 按映射定义、数字键序或字典序返回字段提取顺序。
func orderedKeys(name string, obj map[string]any, in bool) []string {
	var registered []string
	if m := paramMappers[name]; m != nil {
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
	sort.Strings(keys)
	if allDigits(keys) { // 纯数字键（如 grep）按数值而非字典序排列
		sort.Slice(keys, func(i, j int) bool {
			a, _ := strconv.Atoi(keys[i])
			b, _ := strconv.Atoi(keys[j])
			return a < b
		})
	}
	return keys
}

func allDigits(keys []string) bool {
	if len(keys) == 0 {
		return false
	}
	for _, k := range keys {
		if _, err := strconv.Atoi(k); err != nil {
			return false
		}
	}
	return true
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

func padRight(s string, w int) string {
	if gap := w - len([]rune(s)); gap > 0 {
		return s + strings.Repeat(" ", gap)
	}
	return s
}

// resultParts 将工具结果拆分为标量键值行与多行内容块。
func resultParts(name string, result string) ([]kvRow, []textBlock) {
	s := strings.TrimSpace(result)
	if s == "" || s == "{}" || s == "()" {
		return nil, nil
	}
	if obj, ok := decodeJSONObject([]byte(s)); ok {
		skip := codeResultFields[name] // 代码字段由代码块单独渲染，不重复出行
		var rows []kvRow
		var blocks []textBlock
		for _, k := range orderedKeys(name, obj, false) {
			if skip != "" && k == skip {
				continue
			}
			v, exists := obj[k]
			if !exists || v == nil {
				continue
			}
			str := stringValue(v)
			if expanded, ok := expandJSONList(str); ok {
				blocks = append(blocks, textBlock{text: expanded})
				continue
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
		return rows, blocks
	}
	var str string
	if err := json.Unmarshal([]byte(s), &str); err != nil {
		str = s
	}
	if isMultiline(str) {
		return nil, []textBlock{{text: str, isDiff: isDiff(str)}}
	}
	return []kvRow{{key: "result", val: truncateRunes(compactLine(str), argValueMaxRunes)}}, nil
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

// diffLineKind 将 diff 单行归类为 add、del 或 ctx。
func diffLineKind(l string) string {
	switch {
	case strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++"):
		return "add"
	case strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---"):
		return "del"
	default:
		return "ctx"
	}
}

// cleanBlock 剥除 ANSI、统一换行并展开 tab，保留多行结构。
func cleanBlock(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\t", tabSpaces) // 展开 tab 以防终端制表位导致实宽越界
	return strings.TrimSpace(s)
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
func toolView(name string, args []byte, result string, w int) string {
	avail := w - msgIndentW - 4
	if avail < 10 {
		avail = 10
	}
	header := toolHeader(name, true, w-msgIndentW)

	argsObj, _ := decodeJSONObject(args)
	path := argPath(argsObj)

	argRowList := argRows(name, args)
	resRows, blocks := resultParts(name, result)

	// 优先渲染响应侧代码，无回显时（如 write_file）回退到参数侧代码。
	var resCodeLines, argCodeLines []string
	if resCode := codeResultFields[name]; resCode != "" {
		if obj := resultObjectOf(result); obj != nil {
			if s, ok := obj[resCode].(string); ok && strings.TrimSpace(s) != "" {
				startLine := 1
				if sl, hasSL := intField(obj, "StartLine"); hasSL && sl > 0 {
					startLine = sl
					s = stripLineNumberPrefix(s, startLine)
				}
				resCodeLines = codeBlockLines(path, s, startLine, avail)
			}
		}
	}
	if codeArg := codeArgFields[name]; codeArg != "" {
		rows := argRowList[:0]
		for _, r := range argRowList {
			if r.key != codeArg {
				rows = append(rows, r)
			}
		}
		argRowList = rows
		if len(resCodeLines) == 0 && argsObj != nil {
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
		if n := len([]rune(r.key)); n > kw {
			kw = n
		}
	}

	// diff 块头已含路径，摘除重复的 Path 参数行。
	diffHeader := ""
	if verb := diffHeaderVerbs[name]; verb != "" && path != "" {
		for _, b := range blocks {
			if b.isDiff {
				diffHeader = colorText(cInfo, "← "+verb) + " " + colorText(cFgSubtle, path)
				rows := argRowList[:0]
				for _, r := range argRowList {
					if r.key != "Path" {
						rows = append(rows, r)
					}
				}
				argRowList = rows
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

// kvRowLines 按可用宽度折行并着色对齐单条键值对。
func kvRowLines(r kvRow, kw, avail int, c color.Color) []string {
	prefix := "  " + padRight(r.key, kw) + "  "
	limit := avail - len(prefix)
	if limit < 4 {
		limit = 4
	}
	chunks := hardWrapIf(r.val, limit)
	lines := make([]string, len(chunks))
	for i, chunk := range chunks {
		p := prefix
		if i > 0 {
			p = strings.Repeat(" ", len(prefix))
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
	if avail < 10 {
		avail = 10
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
		note := fmt.Sprintf("… %d lines total, showing first %d", total, blockMaxLines)
		for _, chunk := range hardWrapIf(note, avail) {
			out = append(out, colorText(cFgMostSubtle, "  "+chunk))
		}
	}
	return out
}

var diffHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// renderDiffBlock 渲染带单列行号、语法高亮与条纹底色的 unified diff 块。
func renderDiffBlock(b textBlock, path string, avail int) []string {
	if avail < 10 {
		avail = 10
	}
	all := strings.Split(cleanBlock(b.text), "\n")

	type diffEntry struct {
		num     int // ctx/add 取新文件行号，del 取旧文件行号
		kind    string
		content string
	}
	var entries []diffEntry
	oldLine, newLine := 0, 0
	for _, l := range all {
		if m := diffHunkHeader.FindStringSubmatch(l); m != nil {
			oldLine, _ = strconv.Atoi(m[1])
			newLine, _ = strconv.Atoi(m[2])
			if len(entries) > 0 {
				entries = append(entries, diffEntry{kind: "gap"})
			}
			continue
		}
		if strings.HasPrefix(l, "---") || strings.HasPrefix(l, "+++") ||
			strings.HasPrefix(l, "diff --git") {
			continue
		}
		switch {
		case strings.HasPrefix(l, "-"):
			entries = append(entries, diffEntry{num: oldLine, kind: "del", content: l[1:]})
			oldLine++
		case strings.HasPrefix(l, "+"):
			entries = append(entries, diffEntry{num: newLine, kind: "add", content: l[1:]})
			newLine++
		case strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\\"):
			entries = append(entries, diffEntry{num: newLine, kind: "ctx", content: strings.TrimPrefix(l, " ")})
			oldLine++
			newLine++
		}
	}

	// 截断只计内容行，保留随附 hunk 间隔行。
	contentTotal := 0
	for _, e := range entries {
		if e.kind != "gap" {
			contentTotal++
		}
	}
	shown := entries
	if contentTotal > blockMaxLines {
		kept, n := make([]diffEntry, 0, len(entries)), 0
		for _, e := range entries {
			if e.kind != "gap" {
				if n == blockMaxLines {
					break
				}
				n++
			}
			kept = append(kept, e)
		}
		shown = kept
	}

	maxNum := 1
	for _, e := range shown {
		if e.num > maxNum {
			maxNum = e.num
		}
	}
	numW := len(fmt.Sprintf("%d", maxNum))
	numCol := numW + 3

	renderNum := func(n int) string {
		if n == 0 {
			return colorText(cFgMostSubtle, strings.Repeat(" ", numW))
		}
		return colorText(cFgMostSubtle, fmt.Sprintf("%*d", numW, n))
	}
	numText := func(n int) string {
		if n == 0 {
			return strings.Repeat(" ", numW)
		}
		return fmt.Sprintf("%*d", numW, n)
	}
	markerChar := func(kind string) string {
		switch kind {
		case "add":
			return "+"
		case "del":
			return "-"
		default:
			return " "
		}
	}
	diffMarker := func(kind string) string {
		switch kind {
		case "add":
			return colorText(cSuccessSubtle, "+")
		case "del":
			return colorText(cError, "-")
		default:
			return " "
		}
	}
	blankCol := colorText(cFgMostSubtle, strings.Repeat(" ", numCol))

	limit := avail - numCol
	if limit < 4 {
		limit = 4
	}
	out := make([]string, 0, len(shown)+1)
	for _, e := range shown {
		if e.kind == "gap" {
			out = append(out, blankCol+colorText(cFgMostSubtle, "…"))
			continue
		}
		gutBg, conBg := diffKindBg(e.kind)
		kindColor := diffKindColor(e.kind)
		bgSeq := ""
		if conBg != nil {
			bgSeq = bgSGRSeq(conBg)
		}

		var chunks []string
		if path == "" {
			chunks = hardWrapIf(e.content, limit)
		} else {
			chunks = hardWrapIf(highlightCode(e.content, path, conBg), limit)
		}
		for i, chunk := range chunks {
			var line string
			switch {
			case conBg != nil && i == 0:
				line = diffCell(kindColor, gutBg, numText(e.num)) +
					diffCell(kindColor, conBg, " "+markerChar(e.kind)+" ")
			case conBg != nil:
				line = bgCell(gutBg, strings.Repeat(" ", numW)) + bgCell(conBg, "   ")
			case i == 0:
				line = renderNum(e.num) + " " + diffMarker(e.kind) + " "
			default:
				line = blankCol
			}
			switch {
			case path == "":
				line += diffCell(kindColor, conBg, chunk)
			case i > 0:
				// ansi.Hardwrap 不跨行重发活跃 SGR，续行须手动前置底色序列。
				line += bgSeq + chunk
			default:
				line += chunk
			}
			if conBg != nil {
				if pad := limit - ansi.StringWidth(chunk); pad > 0 {
					line += bgCell(conBg, strings.Repeat(" ", pad))
				}
			}
			out = append(out, line)
		}
	}
	if contentTotal > blockMaxLines {
		note := fmt.Sprintf("… %d lines total, showing first %d", contentTotal, blockMaxLines)
		for _, chunk := range hardWrapIf(note, limit) {
			out = append(out, blankCol+colorText(cFgMostSubtle, chunk))
		}
	}
	return out
}

func diffKindColor(kind string) color.Color {
	switch kind {
	case "add":
		return cSuccessSubtle
	case "del":
		return cError
	default:
		return cFgMuted
	}
}

// hardWrapIf 仅在显示宽度超限时按列硬折行。
func hardWrapIf(s string, limit int) []string {
	if limit < 1 || ansi.StringWidth(s) <= limit {
		return []string{s}
	}
	return strings.Split(ansi.Hardwrap(s, limit, false), "\n")
}
