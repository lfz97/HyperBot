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

type writeFileRequest struct {
	Path    string `json:"Path" jsonschema:"description=Path of the file to write."`
	Content string `json:"Content" jsonschema:"description=Content to write into the file."`
	Append  bool   `json:"Append" jsonschema:"description=Enable append mode. Defaults to false which overwrites the whole file; true appends to the end of the file."`
}

func WriteFile(ctx context.Context, req writeFileRequest) (map[string]string, error) {
	return writeFileInDir(ctx, "", req)
}

func writeFileInDir(_ context.Context, workDir string, req writeFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	target := resolvePath(workDir, req.Path)
	var fd *os.File
	var err error
	if req.Append {
		fd, err = os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	} else {
		fd, err = os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	}
	if err != nil {
		return nil, err
	}
	defer fd.Close()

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
	return readFileInDir(ctx, "", req)
}

func readFileInDir(_ context.Context, workDir string, req readFileRequest) (map[string]string, error) {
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
		return readFileBytes(workDir, req)
	}
	return readFileLines(workDir, req)
}

func readFileBytes(workDir string, req readFileRequest) (map[string]string, error) {
	if req.Bytes == 0 {
		req.Bytes = 1024
	}
	fd, err := os.OpenFile(resolvePath(workDir, req.Path), os.O_RDONLY, 0644)
	if err != nil {
		return nil, err
	}
	defer fd.Close()
	fi, err := fd.Stat()
	if err != nil {
		return nil, err
	}
	total := fi.Size()
	// 限制单次缓冲上限防止模型传入过大 Bytes 导致 OOM，后续再按序列化预算收缩
	window := req.Bytes
	if window > modeltext.MaxInlineBytes {
		window = modeltext.MaxInlineBytes
	}
	var content []byte
	for {
		// 每次重读前重设偏移并检查 Seek 错误，避免 Offset 越界时静默从 0 读起
		if _, err := fd.Seek(int64(req.Offset), io.SeekStart); err != nil {
			return nil, fmt.Errorf("failed to seek to offset %d: %w", req.Offset, err)
		}
		buf := make([]byte, window)
		// 用 ReadFull 避免 short read 提前终止；EOF/ErrUnexpectedEOF 属正常读完
		n, err := io.ReadFull(fd, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, err
		}
		// 对齐 UTF-8 边界，截掉的半个字符留待下次从 NextOffset 重读
		content = modeltext.TrimPartialRune(buf[:n])
		// 纯二进制导致 trim 为空时原样保留，防止卡在同一 Offset 死循环
		if len(content) == 0 && n > 0 {
			content = buf[:n]
		}
		// 按 JSON 序列化后大小限流，超预算则窗口折半重读（降至 1 字节必终止）
		if window == 1 || modeltext.Size(string(content)) <= modeltext.MaxInlineBytes {
			break
		}
		window /= 2
	}
	next := req.Offset + len(content)
	return map[string]string{
		"ReadPath":   req.Path,
		"ReadLength": strconv.Itoa(len(content)),
		"NextOffset": strconv.Itoa(next),
		"TotalSize":  strconv.Itoa(int(total)),
		"EOF":        strconv.FormatBool(int64(next) >= total),
		"Content":    string(content),
	}, nil
}

func readFileLines(workDir string, req readFileRequest) (map[string]string, error) {
	fd, err := os.OpenFile(resolvePath(workDir, req.Path), os.O_RDONLY, 0644)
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
				// 预估行号前缀（~12B）提前止损，避免大文件收集过多行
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

	// 预留外层 JSON 键名与元字段开销，保证整体响应不超 64KB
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

type editFileRequest struct {
	Path       string `json:"Path" jsonschema:"description=Path of the file to edit."`
	Old        string `json:"Old" jsonschema:"description=The old content to be replaced."`
	New        string `json:"New" jsonschema:"description=The new content to replace it with."`
	ReplaceAll bool   `json:"ReplaceAll" jsonschema:"description=Replace every match in the file. Defaults to false which only allows a unique match (multiple matches return an error); set true to replace all occurrences."`
}

// EditFile 替换文件中的指定内容，默认仅允许唯一匹配，ReplaceAll 为 true 时全量替换。
func EditFile(ctx context.Context, req editFileRequest) (map[string]string, error) {
	return editFileInDir(ctx, "", req)
}

func editFileInDir(_ context.Context, workDir string, req editFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Old == "" {
		return nil, errors.New("`Old` cannot be empty")
	}
	target := resolvePath(workDir, req.Path)
	oldBytes, err := os.ReadFile(target)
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
	err = os.WriteFile(target, []byte(newContent), 0644)
	if err != nil {
		return nil, err
	}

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

// expandMatchWindow 将匹配区间向前后扩展至完整行边界，超限则在 UTF-8 边界截断。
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
	return grepInDir(ctx, "", req)
}

func grepInDir(_ context.Context, workDir string, req grepRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Regex == "" {
		return nil, errors.New("`Regex` cannot be empty")
	}
	re_p, err := regexp.Compile(req.Regex)
	if err != nil {
		return nil, errors.New("invalid regex pattern")
	}
	contentBytes, err := os.ReadFile(resolvePath(workDir, req.Path))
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

	// 按 JSON 序列化后开销累计预算，防止宽松正则把整文件塞进上下文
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
		// 按序列化条目完整开销（键 + 冒号引号 + 值）计入预算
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

type deleteFileRequest struct {
	Path string `json:"Path" jsonschema:"description=Path of the file or directory to delete."`
}

func DeleteFile(ctx context.Context, req deleteFileRequest) (map[string]string, error) {
	return deleteFileInDir(ctx, "", req)
}

func deleteFileInDir(_ context.Context, workDir string, req deleteFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	err := os.RemoveAll(resolvePath(workDir, req.Path))
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Deleted": req.Path,
	}, nil
}

type fileStatRequest struct {
	Path string `json:"Path" jsonschema:"description=Path of the file or directory to inspect."`
}

func FileStat(ctx context.Context, req fileStatRequest) (map[string]string, error) {
	return fileStatInDir(ctx, "", req)
}

func fileStatInDir(_ context.Context, workDir string, req fileStatRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	info, err := os.Stat(resolvePath(workDir, req.Path))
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

type diffFilesRequest struct {
	PathA string `json:"PathA" jsonschema:"description=Path of the first file to compare."`
	PathB string `json:"PathB" jsonschema:"description=Path of the second file to compare."`
}

func DiffFiles(ctx context.Context, req diffFilesRequest) (map[string]string, error) {
	return diffFilesInDir(ctx, "", req)
}

func diffFilesInDir(_ context.Context, workDir string, req diffFilesRequest) (map[string]string, error) {
	if req.PathA == "" || req.PathB == "" {
		return nil, errors.New("`PathA` and `PathB` cannot be empty")
	}
	pathA := resolvePath(workDir, req.PathA)
	pathB := resolvePath(workDir, req.PathB)
	if pathA == pathB {
		return map[string]string{
			"Message": "The two paths are the same, no differences.",
		}, nil
	}
	fileA_bytes, err := os.ReadFile(pathA)
	if err != nil {
		return nil, err
	}
	fileB_bytes, err := os.ReadFile(pathB)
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

const (
	writeFileToolName  string = "write_file"
	readFileToolName   string = "read_file"
	editFileToolName   string = "edit_file"
	grepToolName       string = "grep"
	deleteFileToolName string = "delete_file"
	fileStatToolName   string = "file_stat"
	diffFilesToolName  string = "diff_files"
)

// GetFileOperationsTools 返回默认工作目录下的文件操作工具列表。
func GetFileOperationsTools() []tool.Tool {
	return GetFileOperationsToolsInDir("")
}

// GetFileOperationsToolsInDir 返回绑定了相对路径工作目录 workDir 的文件操作工具列表。
func GetFileOperationsToolsInDir(workDir string) []tool.Tool {
	writeFileTool := function.NewFunctionTool(
		func(ctx context.Context, req writeFileRequest) (map[string]string, error) {
			return writeFileInDir(ctx, workDir, req)
		},
		function.WithName(writeFileToolName),
		function.WithDescription("Write content to the specified file. The file is created if it does not exist and overwritten if it does."),
	)
	readFileTool := function.NewFunctionTool(
		func(ctx context.Context, req readFileRequest) (map[string]string, error) {
			return readFileInDir(ctx, workDir, req)
		},
		function.WithName(readFileToolName),
		function.WithDescription("Read content from the specified file. Supports two modes: (1) line-range mode (default, or with 1-based StartLine and optional Limit), returning line-numbered Content and NextLine; (2) byte-pagination mode (with Offset/Bytes, e.g. for reading large command output tails), returning raw Content and NextOffset. Both modes enforce the 64KB inline JSON budget."),
	)
	editFileTool := function.NewFunctionTool(
		func(ctx context.Context, req editFileRequest) (map[string]string, error) {
			return editFileInDir(ctx, workDir, req)
		},
		function.WithName(editFileToolName),
		function.WithDescription("Edit the specified file by replacing old content with new content. By default only a unique match may be replaced (multiple matches return an error); set `ReplaceAll` to true to replace every occurrence."),
	)
	grepTool := function.NewFunctionTool(
		func(ctx context.Context, req grepRequest) (map[string]string, error) {
			return grepInDir(ctx, workDir, req)
		},
		function.WithName(grepToolName),
		function.WithDescription("Search the specified file with a regular expression and return the line numbers and full matching lines (overly long lines are truncated around the match with '…'). Uses Go RE2 syntax: lookahead, lookbehind and backreference are not supported. `.` does not match newlines by default; use `(?s)` to match across lines. `^` and `$` match the start and end of the whole text by default; use `(?m)` to match line starts and ends. The result is capped at the inline budget: when truncated, `Truncated` is true and `TotalMatches` reports the total count."),
	)
	deleteFileTool := function.NewFunctionTool(
		func(ctx context.Context, req deleteFileRequest) (map[string]string, error) {
			return deleteFileInDir(ctx, workDir, req)
		},
		function.WithName(deleteFileToolName),
		function.WithDescription("Delete the specified file or directory. Directories are removed recursively, so use this with caution."),
	)
	fileStatTool := function.NewFunctionTool(
		func(ctx context.Context, req fileStatRequest) (map[string]string, error) {
			return fileStatInDir(ctx, workDir, req)
		},
		function.WithName(fileStatToolName),
		function.WithDescription("Get information about the specified file or directory, including name, size, whether it is a directory, permission mode and modification time."),
	)
	diffFilesTool := function.NewFunctionTool(
		func(ctx context.Context, req diffFilesRequest) (map[string]string, error) {
			return diffFilesInDir(ctx, workDir, req)
		},
		function.WithName(diffFilesToolName),
		function.WithDescription("Compare two files and return the differences in unified diff format."),
	)
	return []tool.Tool{writeFileTool, readFileTool, editFileTool, grepTool, deleteFileTool, fileStatTool, diffFilesTool}
}
