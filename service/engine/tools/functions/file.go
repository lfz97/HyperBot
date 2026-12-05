package functionTools

import (
	"HyperBot/service/engine/tools/modeltext"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/pmezard/go-difflib/difflib"
)

const (
	writeFileToolName = "WriteFile"
	readFileToolName  = "ReadFile"
	editFileToolName  = "EditFile"

	inlineReserveBytes = 1024 // headroom for JSON keys & metadata inside MaxInlineBytes
	inlineBudget       = modeltext.MaxInlineBytes - inlineReserveBytes
	maxReadLineBytes   = 8192 // worst-case 6x JSON escaping stays < inlineBudget for 1 line
	maxTailReadLines   = 2000
	binaryProbeBytes   = 8192
)

var fileLocks sync.Map // clean abs path -> *sync.Mutex

func lockFile(path string) func() {
	key := filepath.Clean(path)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	v, _ := fileLocks.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

type writeFileRequest struct {
	Path    string `json:"Path" jsonschema:"description=Path of the file to write."`
	Content string `json:"Content" jsonschema:"description=Content to write into the file."`
	Append  bool   `json:"Append,omitempty" jsonschema:"description=Append to the end of the file instead of overwriting. Defaults to false."`
}

func WriteFile(ctx context.Context, req writeFileRequest) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if strings.HasSuffix(req.Path, "/") || strings.HasSuffix(req.Path, "\\") || strings.HasSuffix(req.Path, string(filepath.Separator)) {
		return nil, errors.New("path is a directory")
	}

	defer lockFile(req.Path)()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if info, err := os.Stat(req.Path); err == nil && info.IsDir() {
		return nil, errors.New("path is a directory")
	}
	if err := os.MkdirAll(filepath.Dir(req.Path), 0o755); err != nil {
		return nil, err
	}

	flags := os.O_CREATE | os.O_WRONLY
	if req.Append {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	fd, err := os.OpenFile(req.Path, flags, 0o644)
	if err != nil {
		return nil, err
	}
	n, writeErr := fd.WriteString(req.Content)
	closeErr := fd.Close()
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}

	return map[string]string{
		"BytesWritten": strconv.Itoa(n),
	}, nil
}

type readFileRequest struct {
	Path      string `json:"Path" jsonschema:"description=Path to the file or directory to read."`
	StartLine int    `json:"StartLine,omitempty" jsonschema:"description=Optional 1-based start line (inclusive). Negative values (e.g. -100) read the last N lines from EOF."`
	EndLine   int    `json:"EndLine,omitempty" jsonschema:"description=Optional 1-based end line (inclusive). Defaults to reading until EOF or the inline budget."`
}

func ReadFile(ctx context.Context, req readFileRequest) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.EndLine < 0 {
		return nil, errors.New("`EndLine` must >= 0")
	}
	if req.StartLine < 0 && req.EndLine != 0 {
		return nil, errors.New("`EndLine` cannot be set when reading from the tail (negative `StartLine`)")
	}
	if req.StartLine > 0 && req.EndLine > 0 && req.EndLine < req.StartLine {
		return nil, errors.New("`EndLine` must be >= `StartLine`")
	}

	info, err := os.Stat(req.Path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return readDirectory(ctx, req.Path, req.StartLine, req.EndLine)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
	}

	fd, err := os.Open(req.Path)
	if err != nil {
		return nil, err
	}
	defer fd.Close()

	head := make([]byte, binaryProbeBytes)
	n, err := io.ReadFull(fd, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	head = head[:n]
	if n == 0 {
		return map[string]string{
			"Content":    "",
			"StartLine":  "0",
			"EndLine":    "0",
			"TotalLines": "0",
			"EOF":        "true",
			"Note":       "file is empty",
		}, nil
	}
	if bytes.IndexByte(head, 0) >= 0 {
		if isImageExt(req.Path) {
			return nil, errors.New("path is a binary image file; use `view` tool to inspect images")
		}
		return nil, errors.New("cannot read binary file")
	}

	br := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(head), fd), 32<<10)
	if req.StartLine < 0 {
		tailCount := maxTailReadLines
		if req.StartLine > -maxTailReadLines {
			tailCount = -req.StartLine
		}
		return readFileTail(ctx, br, tailCount)
	}
	start := req.StartLine
	if start == 0 {
		start = 1
	}
	return readFileForward(ctx, br, start, req.EndLine)
}

func isImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return true
	default:
		return false
	}
}

func readDirectory(ctx context.Context, dirPath string, startLine, endLine int) (map[string]string, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, err
	}
	total := len(entries)
	if total == 0 {
		return map[string]string{
			"Entries":      "",
			"TotalEntries": "0",
			"EOF":          "true",
			"Note":         "directory is empty",
		}, nil
	}

	names := make([]string, total)
	for i, e := range entries {
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		name := e.Name()
		isDir := e.IsDir()
		if !isDir && e.Type()&fs.ModeSymlink != 0 {
			if fi, statErr := os.Stat(filepath.Join(dirPath, name)); statErr == nil && fi.IsDir() {
				isDir = true
			}
		}
		if isDir {
			name += "/"
		}
		names[i] = name
	}

	startIdx := 0
	if startLine < 0 {
		startIdx = max(total+startLine, 0)
	} else if startLine > 1 {
		startIdx = startLine - 1
	}
	if startIdx >= total {
		return map[string]string{
			"Entries":      "",
			"TotalEntries": strconv.Itoa(total),
			"EOF":          "true",
			"Note":         fmt.Sprintf("StartLine %d is past end of directory (%d entries).", startLine, total),
		}, nil
	}
	endIdx := total
	if endLine > 0 && endLine < endIdx {
		endIdx = endLine
	}

	var out strings.Builder
	used := 0
	shown := 0
	truncated := false
	for i := startIdx; i < endIdx; i++ {
		sepCost := 0
		if shown > 0 {
			sepCost = 2 // `\n`
		}
		cost := sepCost + modeltext.EscapedLen(names[i])
		if shown > 0 && used+cost > inlineBudget {
			truncated = true
			endIdx = i
			break
		}
		if shown > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(names[i])
		used += cost
		shown++
	}

	eof := endIdx >= total && !truncated
	res := map[string]string{
		"Entries":      out.String(),
		"TotalEntries": strconv.Itoa(total),
		"EOF":          strconv.FormatBool(eof),
	}
	if !eof {
		next := endIdx + 1
		res["NextLine"] = strconv.Itoa(next)
		res["Note"] = fmt.Sprintf("Showing entries %d-%d of %d; pass StartLine=%d to continue.", startIdx+1, endIdx, total, next)
	}
	return res, nil
}

// readBoundedLine 从 br 读取一行（去掉行尾 \r/\n），保留至多 maxBytes 原始字节，
// 同时消耗完超长行剩余字节以保持后续行号准确。仅在读到干净 EOF 且无字节时返回 ok=false。
func readBoundedLine(br *bufio.Reader, maxBytes int) (raw []byte, clipped bool, ok bool, err error) {
	capBytes := maxBytes + 2 // 预留 \r\n，避免换行恰好落在边界被误判为截断
	for {
		frag, sliceErr := br.ReadSlice('\n')
		if len(frag) > 0 && len(raw) < capBytes {
			take := min(len(frag), capBytes-len(raw))
			raw = append(raw, frag[:take]...)
			if take < len(frag) {
				clipped = true
			}
		} else if len(frag) > 0 {
			clipped = true
		}

		if sliceErr == nil {
			break
		}
		if errors.Is(sliceErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(sliceErr, io.EOF) {
			if len(raw) == 0 && !clipped {
				return nil, false, false, nil
			}
			break
		}
		return nil, false, false, sliceErr
	}

	raw = bytes.TrimSuffix(raw, []byte{'\n'})
	raw = bytes.TrimSuffix(raw, []byte{'\r'})
	if len(raw) > maxBytes {
		raw = raw[:maxBytes]
		clipped = true
	}
	return raw, clipped, true, nil
}

func readTextLine(br *bufio.Reader) (line string, clipped bool, ok bool, err error) {
	raw, clipped, ok, err := readBoundedLine(br, maxReadLineBytes)
	if !ok || err != nil {
		return "", false, ok, err
	}
	if clipped {
		raw = modeltext.TrimPartialRune(raw)
		return string(raw) + "... [line truncated]", true, true, nil
	}
	return string(raw), false, true, nil
}

func readFileForward(ctx context.Context, br *bufio.Reader, startLine, endLimit int) (map[string]string, error) {
	var out strings.Builder
	used := 0
	lineNo := 0
	firstLine := 0
	lastLine := 0
	hasMore := false
	nextLine := 0
	anyClipped := false

	for {
		if lineNo&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		text, clipped, ok, err := readTextLine(br)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		lineNo++
		if lineNo < startLine {
			continue
		}
		if endLimit > 0 && lineNo > endLimit {
			hasMore = true
			nextLine = lineNo
			break
		}

		entry := fmt.Sprintf("%d | %s", lineNo, text)
		sepCost := 0
		if firstLine > 0 {
			sepCost = 2 // `\n`
		}
		cost := sepCost + modeltext.EscapedLen(entry)
		if firstLine > 0 && used+cost > inlineBudget {
			hasMore = true
			nextLine = lineNo
			break
		}

		if firstLine == 0 {
			firstLine = lineNo
		} else {
			out.WriteByte('\n')
		}
		out.WriteString(entry)
		used += cost
		lastLine = lineNo
		if clipped {
			anyClipped = true
		}
	}

	if firstLine == 0 {
		return map[string]string{
			"Content":    "",
			"StartLine":  strconv.Itoa(startLine),
			"EndLine":    "0",
			"TotalLines": strconv.Itoa(lineNo),
			"EOF":        "true",
			"Note":       fmt.Sprintf("StartLine %d is past EOF (file has %d lines).", startLine, lineNo),
		}, nil
	}

	res := map[string]string{
		"Content":   out.String(),
		"StartLine": strconv.Itoa(firstLine),
		"EndLine":   strconv.Itoa(lastLine),
		"EOF":       strconv.FormatBool(!hasMore),
	}
	if !hasMore {
		res["TotalLines"] = strconv.Itoa(lineNo)
		if anyClipped {
			res["Note"] = fmt.Sprintf("Lines exceeding %d bytes were truncated.", maxReadLineBytes)
		}
	} else {
		res["NextLine"] = strconv.Itoa(nextLine)
		note := fmt.Sprintf("Showing lines %d-%d (more lines remain); call ReadFile with StartLine=%d to continue.", firstLine, lastLine, nextLine)
		if anyClipped {
			note += fmt.Sprintf(" (Lines exceeding %d bytes were truncated.)", maxReadLineBytes)
		}
		res["Note"] = note
	}
	return res, nil
}

func readFileTail(ctx context.Context, br *bufio.Reader, tailCount int) (map[string]string, error) {
	type indexedLine struct {
		num     int
		text    string
		clipped bool
	}
	ring := make([]indexedLine, tailCount)
	lineNo := 0

	for {
		if lineNo&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		text, clipped, ok, err := readTextLine(br)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		ring[lineNo%tailCount] = indexedLine{num: lineNo + 1, text: text, clipped: clipped}
		lineNo++
	}

	kept := min(lineNo, tailCount)
	ordered := make([]string, kept)
	startIdx := 0
	if lineNo > tailCount {
		startIdx = lineNo % tailCount
	}

	// 从最后一行往前打包，保证最末尾行必定完整进入预算。
	used := 0
	firstOffset := kept
	anyClipped := false
	for off := kept - 1; off >= 0; off-- {
		item := ring[(startIdx+off)%tailCount]
		entry := fmt.Sprintf("%d | %s", item.num, item.text)
		sepCost := 0
		if off < kept-1 {
			sepCost = 2 // `\n`
		}
		cost := sepCost + modeltext.EscapedLen(entry)
		if off < kept-1 && used+cost > inlineBudget {
			break
		}
		ordered[off] = entry
		used += cost
		firstOffset = off
		if item.clipped {
			anyClipped = true
		}
	}

	firstLine := lineNo - (kept - firstOffset) + 1
	res := map[string]string{
		"Content":    strings.Join(ordered[firstOffset:], "\n"),
		"StartLine":  strconv.Itoa(firstLine),
		"EndLine":    strconv.Itoa(lineNo),
		"TotalLines": strconv.Itoa(lineNo),
		"EOF":        "true",
	}
	if firstOffset > 0 {
		note := fmt.Sprintf("Tail truncated to the %dKB inline budget (showing lines %d-%d of %d).", modeltext.MaxInlineBytes>>10, firstLine, lineNo, lineNo)
		if anyClipped {
			note += fmt.Sprintf(" (Lines exceeding %d bytes were truncated.)", maxReadLineBytes)
		}
		res["Note"] = note
	} else if anyClipped {
		res["Note"] = fmt.Sprintf("Lines exceeding %d bytes were truncated.", maxReadLineBytes)
	}
	return res, nil
}

type editFileRequest struct {
	Path       string `json:"Path" jsonschema:"description=Path of the file to edit."`
	Old        string `json:"Old" jsonschema:"description=The old text to replace. Must match uniquely unless ReplaceAll is true."`
	New        string `json:"New" jsonschema:"description=The new text to replace it with."`
	ReplaceAll bool   `json:"ReplaceAll,omitempty" jsonschema:"description=Replace every match in the file instead of requiring a unique match. Defaults to false."`
}

func EditFile(ctx context.Context, req editFileRequest) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Old == "" {
		return nil, errors.New("`Old` cannot be empty")
	}
	if req.Old == req.New {
		return nil, errors.New("`Old` and `New` must differ")
	}

	defer lockFile(req.Path)()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	info, err := os.Stat(req.Path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, errors.New("path is a directory")
	}
	raw, err := os.ReadFile(req.Path)
	if err != nil {
		return nil, err
	}

	hasCRLF := bytes.Contains(raw, []byte("\r\n"))
	content := strings.ReplaceAll(string(raw), "\r\n", "\n")
	oldStr := strings.ReplaceAll(req.Old, "\r\n", "\n")
	newStr := strings.ReplaceAll(req.New, "\r\n", "\n")

	updated, err := applyEdit(req.Path, content, oldStr, newStr, req.ReplaceAll)
	if err != nil {
		return nil, err
	}

	writeStr := updated
	if hasCRLF {
		writeStr = strings.ReplaceAll(updated, "\n", "\r\n")
	}
	if err := os.WriteFile(req.Path, []byte(writeStr), info.Mode().Perm()); err != nil {
		return nil, err
	}

	diffText, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(content),
		B:        difflib.SplitLines(updated),
		FromFile: req.Path,
		ToFile:   req.Path,
		Context:  3,
	})
	if err != nil {
		return nil, err
	}

	res := map[string]string{"Diff": diffText}
	if modeltext.EscapedLen(diffText) > inlineBudget {
		res["Diff"] = fmt.Sprintf("(edit applied; unified diff is %d bytes, exceeding inline budget)", len(diffText))
	}
	return res, nil
}

func applyEdit(path, content, oldStr, newStr string, replaceAll bool) (string, error) {
	matchLines := findExactMatchLines(content, oldStr)
	if len(matchLines) > 1 && !replaceAll {
		return "", fmt.Errorf("Old matched %d occurrences in %s (at lines %s); include more surrounding context or set ReplaceAll=true", len(matchLines), path, formatIntList(matchLines))
	}
	if len(matchLines) >= 1 {
		return strings.ReplaceAll(content, oldStr, newStr), nil
	}

	// 行尾空白容错：模型经常漏掉或多出某行末尾的空格/tab
	updated, fuzzyLines := replaceTrimmedLines(content, oldStr, newStr, replaceAll)
	if len(fuzzyLines) > 1 && !replaceAll {
		return "", fmt.Errorf("Old matched %d occurrences (ignoring trailing whitespace) in %s (at lines %s); include more context or set ReplaceAll=true", len(fuzzyLines), path, formatIntList(fuzzyLines))
	}
	if len(fuzzyLines) >= 1 {
		return updated, nil
	}

	return "", editMissError(path, content, oldStr)
}

func findExactMatchLines(content, oldStr string) []int {
	var lines []int
	offset := 0
	for {
		idx := strings.Index(content[offset:], oldStr)
		if idx < 0 {
			return lines
		}
		pos := offset + idx
		lines = append(lines, 1+strings.Count(content[:pos], "\n"))
		offset = pos + len(oldStr)
	}
}

func replaceTrimmedLines(content, oldStr, newStr string, replaceAll bool) (string, []int) {
	hasTrailNL := strings.HasSuffix(oldStr, "\n") && (newStr == "" || strings.HasSuffix(newStr, "\n"))
	oldTrim := oldStr
	newTrim := newStr
	if hasTrailNL {
		oldTrim = strings.TrimSuffix(oldStr, "\n")
		newTrim = strings.TrimSuffix(newStr, "\n")
	}

	cLines := strings.Split(content, "\n")
	searchLines := cLines
	if strings.HasSuffix(content, "\n") {
		searchLines = cLines[:len(cLines)-1]
	}
	oLines := strings.Split(oldTrim, "\n")
	if len(oLines) == 0 || len(oLines) > len(searchLines) {
		return "", nil
	}

	var matchedStarts []int
	for i := 0; i <= len(searchLines)-len(oLines); i++ {
		ok := true
		for j := range oLines {
			if strings.TrimRight(searchLines[i+j], " \t") != strings.TrimRight(oLines[j], " \t") {
				ok = false
				break
			}
		}
		if ok {
			matchedStarts = append(matchedStarts, i)
			if !replaceAll && len(matchedStarts) > 1 {
				break
			}
			i += len(oLines) - 1
		}
	}
	if len(matchedStarts) == 0 || (!replaceAll && len(matchedStarts) > 1) {
		lineNums := make([]int, len(matchedStarts))
		for k, s := range matchedStarts {
			lineNums[k] = s + 1
		}
		return "", lineNums
	}

	nLines := strings.Split(newTrim, "\n")
	var out []string
	cursor := 0
	lineNums := make([]int, len(matchedStarts))
	for k, start := range matchedStarts {
		lineNums[k] = start + 1
		out = append(out, cLines[cursor:start]...)
		if newStr != "" || !hasTrailNL {
			out = append(out, nLines...)
		}
		cursor = start + len(oLines)
	}
	out = append(out, cLines[cursor:]...)
	return strings.Join(out, "\n"), lineNums
}

func editMissError(path, content, oldStr string) error {
	fileLines := strings.Split(content, "\n")
	bestIdx := -1
	bestLen := 0
	for _, ln := range strings.Split(oldStr, "\n") {
		needle := strings.TrimSpace(ln)
		if len(needle) <= bestLen {
			continue
		}
		for i, fl := range fileLines {
			if strings.TrimSpace(fl) == needle || (len(needle) >= 12 && strings.Contains(fl, needle)) {
				bestIdx = i
				bestLen = len(needle)
				break
			}
		}
	}
	if bestIdx >= 0 {
		return fmt.Errorf("Old not found in %s (%d lines); closest line near line %d: %q (re-read with ReadFile before retrying)", path, len(fileLines), bestIdx+1, strings.TrimSpace(fileLines[bestIdx]))
	}
	return fmt.Errorf("Old not found in %s (%d lines); verify exact text and indentation with ReadFile", path, len(fileLines))
}

func formatIntList(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}
