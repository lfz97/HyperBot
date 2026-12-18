package functions

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"HyperBot/service/engine/tools/modeltext"
)

type readFileRequest struct {
	Path      string `json:"Path" jsonschema:"description=Path of the file to read."`
	StartLine int    `json:"StartLine" jsonschema:"description=Optional 1-based start line for line-range mode. Defaults to 1. Cannot be combined with Offset/Bytes."`
	Limit     int    `json:"Limit" jsonschema:"description=Optional max number of lines to read in line-range mode. Defaults to reading until EOF (subject to the 64KB inline budget). Cannot be combined with Offset/Bytes."`
	Bytes     int    `json:"Bytes" jsonschema:"description=Byte-pagination mode: read window size in bytes. Used with Offset (e.g. reading large command output tails)."`
	Offset    int    `json:"Offset" jsonschema:"description=Byte-pagination mode: byte offset to start reading from."`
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
		// 对齐 UTF-8 边界；纯二进制导致 trim 为空时原样保留，防止卡在同一 Offset 死循环
		content = modeltext.TrimPartialRuneNonEmpty(buf[:n])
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
	limitBudget := modeltext.MaxInlineBytes - modeltext.OverheadReserve
	singleLineTruncated := false
	formatted := formatCollected(collected)
	if modeltext.Size(formatted) > limitBudget {
		budgetTruncated = true
		if len(collected) > 1 {
			firstExceed := sort.Search(len(collected), func(k int) bool {
				return k > 0 && modeltext.Size(formatCollected(collected[:k])) > limitBudget
			})
			if firstExceed > 1 {
				collected = collected[:firstExceed-1]
				formatted = formatCollected(collected)
			} else {
				collected = collected[:1]
			}
		}
		if len(collected) == 1 && modeltext.Size(formatCollected(collected)) > limitBudget {
			singleLineTruncated = true
			prefix := fmt.Sprintf("%d | ", startLine)
			formatted = modeltext.ShrinkToBudget(prefix, []byte(collected[0]), limitBudget)
			collected[0] = strings.TrimPrefix(formatted, prefix)
		}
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
