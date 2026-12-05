package functionTools

import (
	"HyperBot/service/engine/tools/modeltext"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func WriteFile(ctx context.Context, req struct {
	Path    string `json:"Path" jsonschema:"description=Path of the file to write."`
	Content string `json:"Content" jsonschema:"description=Content to write into the file."`
	Append  bool   `json:"Append" jsonschema:"description=Enable append mode. Defaults to false which overwrites the whole file; true appends to the end of the file."`
}) (map[string]string, error) {

	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	var fd *os.File
	var err error
	if req.Append {
		fd, err = os.OpenFile(req.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, err
		}
		defer fd.Close()
	} else {
		fd, err = os.OpenFile(req.Path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			return nil, err
		}
		defer fd.Close()
	}

	length, err := fd.WriteString(req.Content)
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"BytesWritten": strconv.Itoa(length),
	}, nil
}

type readFileRequest struct {
	Path      string `json:"Path" jsonschema:"description=Path of the file to read."`
	StartLine int    `json:"StartLine" jsonschema:"description=Optional 1-based start line (inclusive) for line-range mode. Cannot be combined with Offset/Bytes."`
	EndLine   int    `json:"EndLine" jsonschema:"description=Optional 1-based end line (inclusive) for line-range mode. Defaults to reading until EOF (subject to the 64KB inline budget). Cannot be combined with Offset/Bytes."`
	Bytes     int    `json:"Bytes" jsonschema:"description=Byte-pagination mode: read window size in bytes. Used with Offset (e.g. reading large command output tails)."`
	Offset    int    `json:"Offset" jsonschema:"description=Byte-pagination mode: byte offset to start reading from."`
}

func ReadFile(ctx context.Context, req readFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.StartLine < 0 {
		return nil, errors.New("`StartLine` must >= 0")
	}
	if req.EndLine < 0 {
		return nil, errors.New("`EndLine` must >= 0")
	}
	if req.Bytes < 0 {
		return nil, errors.New("`Bytes` must >= 0")
	}
	if req.Offset < 0 {
		return nil, errors.New("`Offset` must >= 0")
	}
	lineModeRequested := req.StartLine > 0 || req.EndLine > 0
	byteModeRequested := req.Offset > 0 || req.Bytes > 0
	if lineModeRequested && byteModeRequested {
		return nil, errors.New("cannot combine StartLine/EndLine with Offset/Bytes")
	}
	if req.StartLine > 0 && req.EndLine > 0 && req.EndLine < req.StartLine {
		return nil, errors.New("`EndLine` must >= `StartLine`")
	}

	if byteModeRequested {
		return readFileBytes(req)
	}
	return readFileLines(req)
}

func readFileBytes(req readFileRequest) (map[string]string, error) {
	if req.Bytes == 0 {
		req.Bytes = 1024
	}
	fd, err := os.OpenFile(req.Path, os.O_RDONLY, 0644)
	if err != nil {
		return nil, err
	}
	defer fd.Close()
	fi, err := fd.Stat()
	if err != nil {
		return nil, err
	}
	total := fi.Size()
	// Bytes 来自模型，设上限防止超大请求直接分配超大缓冲区；之后还会按序列化大小收缩。
	window := req.Bytes
	if window > modeltext.MaxInlineBytes {
		window = modeltext.MaxInlineBytes
	}
	var content []byte
	for {
		// 错误必须检查：Offset 非法时指针会停在 0，静默读回文件开头；窗口收缩重读后也要重新 Seek。
		if _, err := fd.Seek(int64(req.Offset), io.SeekStart); err != nil {
			return nil, fmt.Errorf("failed to seek to offset %d: %w", req.Offset, err)
		}
		buf := make([]byte, window)
		// Read 不保证填满缓冲区（short read 合法），文件被后台写入时会误判成 EOF；ReadFull 保证读满。EOF/ErrUnexpectedEOF 属正常。
		n, err := io.ReadFull(fd, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, err
		}
		// 按实际读取长度截取并对齐 rune 边界，去掉被窗口劈开的半个多字节字符；
		// 被去掉的半个字符下次从 NextOffset 读取时会重新取回，不丢数据。
		content = modeltext.TrimPartialRune(buf[:n])
		// 整个窗口都是二进制时不能再 trim：trim 到空会卡在同一 Offset 无限重读，原样返回，进度优先。
		if len(content) == 0 && n > 0 {
			content = buf[:n]
		}
		// 一页的体量按 JSON 序列化后的大小设防（非法字符序列化后会成倍膨胀，见 modeltext）：
		// 超限就窗口减半重读，NextOffset 分页语义不变；减到 1 字节时必不超限，循环必终止。
		if window == 1 || modeltext.Size(string(content)) <= modeltext.MaxInlineBytes {
			break
		}
		window /= 2
	}
	next := req.Offset + len(content)
	return map[string]string{
		"ReadPath":   req.Path,
		"ReadLength": strconv.Itoa(len(content)),
		"NextOffset": strconv.Itoa(next), //分页续读时直接把这个值传给 Offset，无需自己计算
		"TotalSize":  strconv.Itoa(int(total)),
		"EOF":        strconv.FormatBool(int64(next) >= total),
		"Content":    string(content),
	}, nil
}

func readFileLines(req readFileRequest) (map[string]string, error) {
	fd, err := os.OpenFile(req.Path, os.O_RDONLY, 0644)
	if err != nil {
		return nil, err
	}
	defer fd.Close()

	startLine := req.StartLine
	if startLine == 0 {
		startLine = 1
	}

	reader := bufio.NewReader(fd)
	var collected []string
	totalLines := 0
	rawBudget := 0
	budgetTruncated := false

	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			totalLines++
			if totalLines >= startLine && (req.EndLine == 0 || totalLines <= req.EndLine) && !budgetTruncated {
				clean := strings.TrimRight(line, "\r\n")
				// 快速预估：行号前缀最多 ~10 字节，避免对超长大文件无谓收集过多行。
				if len(collected) > 0 && rawBudget+len(clean)+12 > modeltext.MaxInlineBytes {
					budgetTruncated = true
				} else {
					collected = append(collected, clean)
					rawBudget += len(clean) + 1
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, readErr
		}
	}

	if totalLines == 0 || startLine > totalLines {
		res := map[string]string{
			"ReadPath":   req.Path,
			"StartLine":  strconv.Itoa(startLine),
			"EndLine":    "0",
			"TotalLines": strconv.Itoa(totalLines),
			"EOF":        "true",
			"Content":    "",
		}
		if totalLines > 0 && startLine > totalLines {
			res["Note"] = fmt.Sprintf("StartLine %d is beyond EOF (total %d lines).", startLine, totalLines)
		}
		return res, nil
	}

	formatCollected := func(lines []string) string {
		if len(lines) == 0 {
			return ""
		}
		endNum := startLine + len(lines) - 1
		numW := len(strconv.Itoa(endNum))
		var sb strings.Builder
		for i, l := range lines {
			if i > 0 {
				sb.WriteByte('\n')
			}
			fmt.Fprintf(&sb, "%*d | %s", numW, startLine+i, l)
		}
		return sb.String()
	}

	// 留出外层 map 键名和元字段余量，确保整体序列化严格在 64KB 预算内。
	const overheadReserve = 512
	limit := modeltext.MaxInlineBytes - overheadReserve
	singleLineTruncated := false
	var formatted string
	for {
		formatted = formatCollected(collected)
		if modeltext.Size(formatted) <= limit {
			break
		}
		if len(collected) > 1 {
			collected = collected[:len(collected)-1]
			budgetTruncated = true
			continue
		}
		// 单行自身超预算：按 rune 边界收缩到预算内
		singleLineTruncated = true
		budgetTruncated = true
		prefix := fmt.Sprintf("%d | ", startLine)
		raw := []byte(collected[0])
		capBytes := len(raw)
		for capBytes > 0 {
			capBytes /= 2
			trimmed := modeltext.TrimPartialRune(raw[:capBytes])
			if len(trimmed) == 0 && capBytes > 0 {
				trimmed = raw[:capBytes]
			}
			candidate := prefix + string(trimmed)
			if modeltext.Size(candidate) <= limit || capBytes <= 1 {
				collected[0] = string(trimmed)
				formatted = candidate
				break
			}
		}
		break
	}

	actualEnd := startLine + len(collected) - 1
	eof := actualEnd >= totalLines && !singleLineTruncated
	res := map[string]string{
		"ReadPath":   req.Path,
		"StartLine":  strconv.Itoa(startLine),
		"EndLine":    strconv.Itoa(actualEnd),
		"TotalLines": strconv.Itoa(totalLines),
		"EOF":        strconv.FormatBool(eof),
		"Content":    formatted,
	}
	if !eof && !singleLineTruncated {
		res["NextLine"] = strconv.Itoa(actualEnd + 1)
	}
	if budgetTruncated {
		if singleLineTruncated {
			res["Note"] = fmt.Sprintf(
				"Line %d exceeded the %d-byte inline budget and was truncated; use Offset/Bytes byte-pagination mode to read the rest of this line.",
				startLine, modeltext.MaxInlineBytes)
		} else {
			res["Note"] = fmt.Sprintf(
				"Result capped at the %d-byte inline budget (lines %d-%d of %d); pass StartLine=%d to continue reading.",
				modeltext.MaxInlineBytes, startLine, actualEnd, totalLines, actualEnd+1)
		}
	}
	return res, nil
}

// EditFile：编辑指定文件中的内容，支持替换指定的旧内容为新内容。默认仅允许唯一匹配时替换（多处匹配会报错），设置replace_all为true则全量替换。
func EditFile(ctx context.Context, req struct {
	Path       string `json:"Path" jsonschema:"description=Path of the file to edit."`
	Old        string `json:"Old" jsonschema:"description=The old content to be replaced."`
	New        string `json:"New" jsonschema:"description=The new content to replace it with."`
	ReplaceAll bool   `json:"ReplaceAll" jsonschema:"description=Replace every match in the file. Defaults to false which only allows a unique match (multiple matches return an error); set true to replace all occurrences."`
}) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Old == "" {
		return nil, errors.New("`Old` cannot be empty")
	}
	oldBytes, err := os.ReadFile(req.Path)
	if err != nil {
		return nil, err
	}
	oldContent := string(oldBytes)

	Indexes := []int{}
	offset := 0
	for {
		idx := strings.Index(oldContent[offset:], req.Old)
		if idx == -1 {
			break
		}
		offset += idx
		Indexes = append(Indexes, offset)
		offset += len(req.Old)
	}
	if len(Indexes) == 0 {
		return nil, errors.New("oldContent not found in file")
	}
	if !req.ReplaceAll && len(Indexes) > 1 {
		return nil, errors.New("multiple matches found for oldContent, but replace_all is set to false")
	}

	newContent := strings.ReplaceAll(oldContent, req.Old, req.New)
	err = os.WriteFile(req.Path, []byte(newContent), 0644)
	if err != nil {
		return nil, err
	}

	// 生成 unified diff，方便 LLM 验证编辑结果
	diff := difflib.UnifiedDiff{
		A:        difflib.SplitLines(oldContent),
		B:        difflib.SplitLines(newContent),
		FromFile: req.Path,
		ToFile:   req.Path,
		Context:  3,
	}
	text, err := difflib.GetUnifiedDiffString(diff)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Diff": text,
	}, nil
}

const (
	binaryCheckBytes = 8192
	maxGrepLineBytes = 16384 // 防止压缩后的超长单行（如 minified JS）撑爆单条结果预算
)

type matchInfo struct {
	Path         string `json:"Path"`
	StartlineNum int    `json:"StartLineNum"`
	EndlineNum   int    `json:"EndLineNum"`
	MatchContent string `json:"MatchContent"`
}

// searchInFileRequest 是 Grep 工具的请求；正则约束（RE2 语法等）见工具的 WithDescription。
type searchInFileRequest struct {
	Path    string `json:"Path" jsonschema:"description=Path of the file or directory to search in."`
	Regex   string `json:"Regex" jsonschema:"description=The regular expression to search for."`
	Glob    string `json:"Glob" jsonschema:"description=Optional glob pattern to filter files when searching a directory (e.g. '*.go', 'src/**/*.ts')."`
	Context int    `json:"Context" jsonschema:"description=Optional number of context lines to include before and after each match. Defaults to 0."`
}

type lineWindow struct {
	start int // 1-based inclusive
	end   int // 1-based inclusive
}

func readTextFileForGrep(path string) ([]byte, bool, error) {
	fd, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer fd.Close()

	head := make([]byte, binaryCheckBytes)
	n, err := io.ReadFull(fd, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, false, err
	}
	head = head[:n]
	if bytes.IndexByte(head, 0) >= 0 {
		return nil, true, nil
	}
	if n < binaryCheckBytes || err == io.EOF || err == io.ErrUnexpectedEOF {
		return head, false, nil
	}
	rest, err := io.ReadAll(fd)
	if err != nil {
		return nil, false, err
	}
	buf := make([]byte, len(head)+len(rest))
	copy(buf, head)
	copy(buf[len(head):], rest)
	return buf, false, nil
}

func splitLinesWithOffsets(content []byte) ([]string, []int) {
	if len(content) == 0 {
		return nil, nil
	}
	var lines []string
	var starts []int
	start := 0
	for start < len(content) {
		starts = append(starts, start)
		idx := bytes.IndexByte(content[start:], '\n')
		if idx == -1 {
			lines = append(lines, strings.TrimSuffix(string(content[start:]), "\r"))
			break
		}
		lines = append(lines, strings.TrimSuffix(string(content[start:start+idx]), "\r"))
		start += idx + 1
	}
	return lines, starts
}

func lineOfOffset(starts []int, off int) int {
	if len(starts) == 0 {
		return 0
	}
	line := sort.Search(len(starts), func(i int) bool { return starts[i] > off })
	if line < 1 {
		return 1
	}
	if line > len(starts) {
		return len(starts)
	}
	return line
}

func matchLineRange(starts []int, startOff, endOff int) (int, int) {
	startLine := lineOfOffset(starts, startOff)
	endLine := startLine
	if endOff > startOff {
		endLine = lineOfOffset(starts, endOff-1)
	}
	return startLine, endLine
}

func formatWindowLines(lines []string, start, end int) string {
	var sb strings.Builder
	for i := start; i <= end; i++ {
		if i > start {
			sb.WriteByte('\n')
		}
		l := lines[i-1]
		if len(l) > maxGrepLineBytes {
			trimmed := modeltext.TrimPartialRune([]byte(l[:maxGrepLineBytes]))
			if len(trimmed) == 0 {
				trimmed = []byte(l[:maxGrepLineBytes])
			}
			l = string(trimmed) + "… [line truncated]"
		}
		sb.WriteString(l)
	}
	return sb.String()
}

func grepFileMatches(filePath string, re *regexp.Regexp, ctxLines int, isDir bool) ([]matchInfo, error) {
	contentBytes, isBin, err := readTextFileForGrep(filePath)
	if err != nil {
		// 目录递归时跳过不可读文件/悬空符号链接；单文件调用直接返回错误。
		if isDir {
			return nil, nil
		}
		return nil, err
	}
	if isBin || len(contentBytes) == 0 {
		return nil, nil
	}

	matches := re.FindAllIndex(contentBytes, -1)
	if len(matches) == 0 {
		return nil, nil
	}

	lines, starts := splitLinesWithOffsets(contentBytes)
	if len(lines) == 0 {
		return nil, nil
	}

	var windows []lineWindow
	for _, match := range matches {
		sLine, eLine := matchLineRange(starts, match[0], match[1])
		winStart := sLine - ctxLines
		if winStart < 1 {
			winStart = 1
		}
		winEnd := eLine + ctxLines
		if winEnd > len(lines) {
			winEnd = len(lines)
		}
		if len(windows) == 0 {
			windows = append(windows, lineWindow{start: winStart, end: winEnd})
			continue
		}
		last := &windows[len(windows)-1]
		// Context > 0 时合并重叠或首尾紧邻的上下文窗口；Context == 0 时只合并同行/跨行重叠命中，保留逐行计数。
		mergeLimit := last.end
		if ctxLines > 0 {
			mergeLimit = last.end + 1
		}
		if winStart <= mergeLimit {
			if winEnd > last.end {
				last.end = winEnd
			}
		} else {
			windows = append(windows, lineWindow{start: winStart, end: winEnd})
		}
	}

	res := make([]matchInfo, 0, len(windows))
	for _, w := range windows {
		res = append(res, matchInfo{
			Path:         filePath,
			StartlineNum: w.start,
			EndlineNum:   w.end,
			MatchContent: formatWindowLines(lines, w.start, w.end),
		})
	}
	return res, nil
}

func SearchInFile(ctx context.Context, req searchInFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Regex == "" {
		return nil, errors.New("`Regex` cannot be empty")
	}
	if req.Context < 0 {
		return nil, errors.New("`Context` must >= 0")
	}
	re_p, err := regexp.Compile(req.Regex) //不用MustCompile：失败时Panic，Compile返回error
	if err != nil {
		return nil, errors.New("invalid regex pattern")
	}
	fi, err := os.Stat(req.Path)
	if err != nil {
		return nil, err
	}
	isDir := fi.IsDir()

	// 匹配列表按 inline 预算设防：防止宽松正则把大量文件（序列化后放大数倍）塞进模型上下文，超限即截断并告知总数。
	m := map[string]string{}
	index := 0
	totalMatches := 0
	total := 0
	truncated := false
	const overheadReserve = 512

	err = walkFiles(req.Path, req.Glob, true, func(filePath string) error {
		fileMatches, err := grepFileMatches(filePath, re_p, req.Context, isDir)
		if err != nil {
			return err
		}
		for _, info := range fileMatches {
			totalMatches++
			if truncated {
				continue
			}
			infoBytes, err := json.Marshal(info)
			if err != nil {
				return err
			}
			// 条目开销按最终序列化形式度量（值 + `"N":` 键 + 逗号），预算按完整开销累计，保证结果不超限。
			cost := modeltext.Size(strconv.Itoa(index)) + 2 + modeltext.Size(string(infoBytes))
			if total+cost > modeltext.MaxInlineBytes-overheadReserve {
				truncated = true
				continue
			}
			m[strconv.Itoa(index)] = string(infoBytes)
			total += cost
			index++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if truncated {
		m["Truncated"] = "true"
		m["TotalMatches"] = strconv.Itoa(totalMatches)
		m["Note"] = fmt.Sprintf(
			"Result truncated at the %d-byte inline budget after %d matches; %d matches in total. "+
				"Narrow the regex/Glob or read specific files with ReadFile instead.",
			modeltext.MaxInlineBytes, index, totalMatches)
	}
	return m, nil
}

func DeleteFile(ctx context.Context, req struct {
	Path string `json:"Path" jsonschema:"description=Path of the file or directory to delete."`
}) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	err := os.RemoveAll(req.Path)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Deleted": req.Path,
	}, nil
}

func FileInfo(ctx context.Context, req struct {
	Path string `json:"Path" jsonschema:"description=Path of the file or directory to inspect."`
}) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	info, err := os.Stat(req.Path)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Name":     info.Name(),
		"Size":     strconv.FormatInt(info.Size(), 10),
		"IsDir":    strconv.FormatBool(info.IsDir()),
		"Mode":     info.Mode().String(),
		"ModeTime": info.ModTime().String(),
	}, nil
}

func Diff(ctx context.Context, req struct {
	PathA string `json:"PathA" jsonschema:"description=Path of the first file to compare."`
	PathB string `json:"PathB" jsonschema:"description=Path of the second file to compare."`
}) (map[string]string, error) {
	if req.PathA == "" || req.PathB == "" {
		return nil, errors.New("`PathA` and `PathB` cannot be empty")
	}
	if req.PathA == req.PathB {
		return map[string]string{
			"Message": "The two paths are the same, no differences.",
		}, nil
	}
	fileA_bytes, err := os.ReadFile(req.PathA)
	if err != nil {
		return nil, err
	}
	fileB_bytes, err := os.ReadFile(req.PathB)
	if err != nil {
		return nil, err
	}

	diff := difflib.UnifiedDiff{
		A:        difflib.SplitLines(string(fileA_bytes)),
		B:        difflib.SplitLines(string(fileB_bytes)),
		FromFile: filepath.Base(req.PathA),
		ToFile:   filepath.Base(req.PathB),
		Context:  3,
	}
	text, err := difflib.GetUnifiedDiffString(diff)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Diff": text,
	}, nil
}

// 获取文件操作工具集合（WriteFile/ReadFile/EditFile/Grep/DeleteFile/FileStat/Diff）。
const (
	writeFileToolName    string = "WriteFile"
	readFileToolName     string = "ReadFile"
	editFileToolName     string = "EditFile"
	grepToolName string = "Grep"
	deleteFileToolName   string = "DeleteFile"
	fileStatToolName     string = "FileStat"
	diffToolName         string = "Diff"
)

func GetFileOperationsTools() []tool.Tool {
	wftool := function.NewFunctionTool(
		WriteFile,
		function.WithName(writeFileToolName),
		function.WithDescription("Write content to the specified file. The file is created if it does not exist and overwritten if it does."),
	)
	rftool := function.NewFunctionTool(
		ReadFile,
		function.WithName(readFileToolName),
		function.WithDescription("Read content from the specified file. Supports two modes: (1) line-range mode (default, or with 1-based inclusive StartLine/EndLine), returning line-numbered Content and NextLine; (2) byte-pagination mode (with Offset/Bytes, e.g. for reading large command output tails), returning raw Content and NextOffset. Both modes enforce the 64KB inline JSON budget."),
	)
	eftool := function.NewFunctionTool(
		EditFile,
		function.WithName(editFileToolName),
		function.WithDescription("Edit the specified file by replacing old content with new content. By default only a unique match may be replaced (multiple matches return an error); set replace_all to true to replace every occurrence."),
	)
	sftool := function.NewFunctionTool(
		SearchInFile,
		function.WithName(grepToolName),
		function.WithDescription("Search a file or recursively search a directory (skipping .git, node_modules, and binary files) with a regular expression, returning full matching lines and optional Context lines (overlapping windows merged). Supports optional Glob filtering (e.g. '*.go', 'src/**/*.ts'). Uses Go RE2 syntax: lookahead, lookbehind and backreference are not supported. `.` does not match newlines by default; use `(?s)` to match across lines. `^` and `$` match the start and end of the whole text by default; use `(?m)` to match line starts and ends. The result is capped at the inline budget: when truncated, `Truncated` is true and `TotalMatches` reports the total count."),
	)
	dftool := function.NewFunctionTool(
		DeleteFile,
		function.WithName(deleteFileToolName),
		function.WithDescription("Delete the specified file or directory. Directories are removed recursively, so use this with caution."),
	)
	fitool := function.NewFunctionTool(
		FileInfo,
		function.WithName(fileStatToolName),
		function.WithDescription("Get information about the specified file or directory, including name, size, whether it is a directory, permission mode and modification time."),
	)
	difftool := function.NewFunctionTool(
		Diff,
		function.WithName(diffToolName),
		function.WithDescription("Compare two files and return the differences in unified diff format."),
	)
	return []tool.Tool{wftool, rftool, eftool, sftool, dftool, fitool, difftool}
}
