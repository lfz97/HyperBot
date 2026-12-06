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
	"strconv"
	"strings"
	"unicode/utf8"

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
	StartLine int    `json:"StartLine" jsonschema:"description=Optional 1-based start line for line-range mode. Defaults to 1. Cannot be combined with Offset/Bytes."`
	Limit     int    `json:"Limit" jsonschema:"description=Optional max number of lines to read in line-range mode. Defaults to reading until EOF (subject to the 64KB inline budget). Cannot be combined with Offset/Bytes."`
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
	if req.Limit < 0 {
		return nil, errors.New("`Limit` must >= 0")
	}
	if req.Bytes < 0 {
		return nil, errors.New("`Bytes` must >= 0")
	}
	if req.Offset < 0 {
		return nil, errors.New("`Offset` must >= 0")
	}
	lineMode := req.StartLine > 0 || req.Limit > 0
	byteMode := req.Offset > 0 || req.Bytes > 0
	if lineMode && byteMode {
		return nil, errors.New("cannot combine StartLine/Limit with Offset/Bytes")
	}
	if byteMode {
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
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			totalLines++
			withinLimit := req.Limit == 0 || len(collected) < req.Limit
			if totalLines >= startLine && withinLimit && !budgetTruncated {
				clean := strings.TrimRight(string(line), "\r\n")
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
	limitBudget := modeltext.MaxInlineBytes - overheadReserve
	singleLineTruncated := false
	var formatted string
	for {
		formatted = formatCollected(collected)
		if modeltext.Size(formatted) <= limitBudget {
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
			if modeltext.Size(candidate) <= limitBudget || capBytes <= 1 {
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

// EditFile：编辑指定文件中的内容，支持替换指定的旧内容为新内容。默认仅允许唯一匹配时替换（多处匹配会报错），设置 ReplaceAll 为 true 则全量替换。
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
		return nil, errors.New("`Old` content not found in file")
	}
	if !req.ReplaceAll && len(Indexes) > 1 {
		return nil, errors.New("multiple matches found for `Old`, but `ReplaceAll` is false")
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
	maxGrepSideRunes   = 500  // 匹配锚点前后各自最多向前/后寻找 \n 的 rune 数
	maxGrepSideBytes   = 2048 // 防止非法单字节序列绕过 rune 计数
	maxGrepMatchBytes  = 4096 // 跨行或贪婪正则单次匹配本身的最大保留字节
	maxGrepWindowBytes = 4096 // 同一长行内相邻命中窗口合并上限
)

type matchInfo struct {
	StartlineNum int    `json:"StartLineNum"`
	EndlineNum   int    `json:"EndLineNum"`
	MatchContent string `json:"MatchContent"`
}

// grepRequest 是 grep 工具的请求；正则约束（RE2 语法等）见工具的 WithDescription。
type grepRequest struct {
	Path  string `json:"Path" jsonschema:"description=Path of the file to search in."`
	Regex string `json:"Regex" jsonschema:"description=The regular expression to search for."`
}

type grepWindow struct {
	startLine  int
	endLine    int
	winStart   int
	winEnd     int
	truncLeft  bool
	truncRight bool
}

// expandMatchWindow 从匹配区间 [startOff, endOff) 向前后有界寻找 '\n' 扩展为完整行；
// 若 '\n' 超出 maxGrepSideRunes/maxGrepSideBytes 则在 rune 边界截断并标记。
func expandMatchWindow(content []byte, startOff, endOff int) grepWindow {
	endAnchor := endOff
	if endOff > startOff && content[endOff-1] == '\n' {
		endAnchor = endOff - 1
	}
	if endAnchor < startOff {
		endAnchor = startOff
	}

	startLine := bytes.Count(content[:startOff], []byte{'\n'}) + 1
	endLine := bytes.Count(content[:endAnchor], []byte{'\n'}) + 1

	winStart := startOff
	truncLeft := false
	runesLeft := 0
	bytesLeft := 0
	for winStart > 0 {
		if content[winStart-1] == '\n' {
			break
		}
		if runesLeft >= maxGrepSideRunes || bytesLeft >= maxGrepSideBytes {
			truncLeft = true
			break
		}
		_, size := utf8.DecodeLastRune(content[:winStart])
		if size == 0 {
			break
		}
		winStart -= size
		runesLeft++
		bytesLeft += size
	}

	winEnd := endAnchor
	truncRight := false
	if winEnd-startOff > maxGrepMatchBytes {
		trimmed := modeltext.TrimPartialRune(content[startOff : startOff+maxGrepMatchBytes])
		if len(trimmed) == 0 {
			trimmed = content[startOff : startOff+maxGrepMatchBytes]
		}
		winEnd = startOff + len(trimmed)
		truncRight = true
	} else {
		runesRight := 0
		bytesRight := 0
		for winEnd < len(content) {
			if content[winEnd] == '\n' {
				break
			}
			if runesRight >= maxGrepSideRunes || bytesRight >= maxGrepSideBytes {
				truncRight = true
				break
			}
			_, size := utf8.DecodeRune(content[winEnd:])
			if size == 0 {
				break
			}
			winEnd += size
			runesRight++
			bytesRight += size
		}
	}
	if !truncRight && winEnd > winStart && content[winEnd-1] == '\r' {
		winEnd--
	}
	return grepWindow{
		startLine:  startLine,
		endLine:    endLine,
		winStart:   winStart,
		winEnd:     winEnd,
		truncLeft:  truncLeft,
		truncRight: truncRight,
	}
}

func Grep(ctx context.Context, req grepRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Regex == "" {
		return nil, errors.New("`Regex` cannot be empty")
	}
	re_p, err := regexp.Compile(req.Regex) //不用MustCompile：失败时Panic，Compile返回error
	if err != nil {
		return nil, errors.New("invalid regex pattern")
	}
	contentBytes, err := os.ReadFile(req.Path)
	if err != nil {
		return nil, err
	}

	matches := re_p.FindAllIndex(contentBytes, -1)
	windows := make([]grepWindow, 0, len(matches))
	for _, match := range matches {
		w := expandMatchWindow(contentBytes, match[0], match[1])
		if len(windows) > 0 {
			last := &windows[len(windows)-1]
			if w.winStart <= last.winEnd && w.winEnd-last.winStart <= maxGrepWindowBytes {
				if w.winStart < last.winStart {
					last.winStart = w.winStart
					last.truncLeft = w.truncLeft
				}
				if w.winEnd > last.winEnd {
					last.winEnd = w.winEnd
					last.truncRight = w.truncRight
				} else if w.winEnd == last.winEnd {
					last.truncRight = last.truncRight && w.truncRight
				}
				if w.endLine > last.endLine {
					last.endLine = w.endLine
				}
				continue
			}
		}
		windows = append(windows, w)
	}

	// 匹配列表按 inline 预算设防：防止宽松正则把整个文件（序列化后放大数倍）塞进模型上下文，超限即截断并告知总数。
	const overheadReserve = 512
	m := map[string]string{}
	index := 0
	total := 0
	truncated := false
	for _, w := range windows {
		var sb strings.Builder
		if w.truncLeft {
			sb.WriteString("…")
		}
		sb.Write(contentBytes[w.winStart:w.winEnd])
		if w.truncRight {
			sb.WriteString("…")
		}
		info := matchInfo{
			StartlineNum: w.startLine,
			EndlineNum:   w.endLine,
			MatchContent: sb.String(),
		}
		infoBytes, err := json.Marshal(info)
		if err != nil {
			return nil, err
		}
		// 条目开销按最终序列化形式度量（值 + `"N":` 键 + 逗号），预算按完整开销累计，保证结果不超限。
		cost := modeltext.Size(strconv.Itoa(index)) + 2 + modeltext.Size(string(infoBytes))
		if total+cost > modeltext.MaxInlineBytes-overheadReserve {
			truncated = true
			break
		}
		m[strconv.Itoa(index)] = string(infoBytes)
		total += cost
		index++
	}
	if truncated {
		m["Truncated"] = "true"
		m["TotalMatches"] = strconv.Itoa(len(windows))
		m["Note"] = fmt.Sprintf(
			"Result truncated at the %d-byte inline budget after %d matches; %d matches in total. "+
				"Narrow the regex or read the file with read_file instead.",
			modeltext.MaxInlineBytes, index, len(windows))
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

func FileStat(ctx context.Context, req struct {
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

func DiffFiles(ctx context.Context, req struct {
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

// 获取文件操作工具集合（write_file/read_file/edit_file/grep/delete_file/file_stat/diff_files）。
const (
	writeFileToolName  string = "write_file"
	readFileToolName   string = "read_file"
	editFileToolName   string = "edit_file"
	grepToolName       string = "grep"
	deleteFileToolName string = "delete_file"
	fileStatToolName   string = "file_stat"
	diffFilesToolName  string = "diff_files"
)

func GetFileOperationsTools() []tool.Tool {
	writeFileTool := function.NewFunctionTool(
		WriteFile,
		function.WithName(writeFileToolName),
		function.WithDescription("Write content to the specified file. The file is created if it does not exist and overwritten if it does."),
	)
	readFileTool := function.NewFunctionTool(
		ReadFile,
		function.WithName(readFileToolName),
		function.WithDescription("Read content from the specified file. Supports two modes: (1) line-range mode (default, or with 1-based StartLine and optional Limit), returning line-numbered Content and NextLine; (2) byte-pagination mode (with Offset/Bytes, e.g. for reading large command output tails), returning raw Content and NextOffset. Both modes enforce the 64KB inline JSON budget."),
	)
	editFileTool := function.NewFunctionTool(
		EditFile,
		function.WithName(editFileToolName),
		function.WithDescription("Edit the specified file by replacing old content with new content. By default only a unique match may be replaced (multiple matches return an error); set `ReplaceAll` to true to replace every occurrence."),
	)
	grepTool := function.NewFunctionTool(
		Grep,
		function.WithName(grepToolName),
		function.WithDescription("Search the specified file with a regular expression and return the line numbers and full matching lines (overly long lines are truncated around the match with '…'). Uses Go RE2 syntax: lookahead, lookbehind and backreference are not supported. `.` does not match newlines by default; use `(?s)` to match across lines. `^` and `$` match the start and end of the whole text by default; use `(?m)` to match line starts and ends. The result is capped at the inline budget: when truncated, `Truncated` is true and `TotalMatches` reports the total count."),
	)
	deleteFileTool := function.NewFunctionTool(
		DeleteFile,
		function.WithName(deleteFileToolName),
		function.WithDescription("Delete the specified file or directory. Directories are removed recursively, so use this with caution."),
	)
	fileStatTool := function.NewFunctionTool(
		FileStat,
		function.WithName(fileStatToolName),
		function.WithDescription("Get information about the specified file or directory, including name, size, whether it is a directory, permission mode and modification time."),
	)
	diffFilesTool := function.NewFunctionTool(
		DiffFiles,
		function.WithName(diffFilesToolName),
		function.WithDescription("Compare two files and return the differences in unified diff format."),
	)
	return []tool.Tool{writeFileTool, readFileTool, editFileTool, grepTool, deleteFileTool, fileStatTool, diffFilesTool}
}
