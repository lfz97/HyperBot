package functions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"HyperBot/service/engine/tools/modeltext"
)

const (
	maxGrepSideRunes   = 500  // 匹配锚点前后各自最多向前/后寻找 \n 的 rune 数
	maxGrepSideBytes   = 2048 // 防止非法单字节序列绕过 rune 计数
	maxGrepMatchBytes  = 4096 // 跨行或贪婪正则单次匹配本身的最大保留字节
	maxGrepWindowBytes = 4096 // 同一长行内相邻命中窗口合并上限
)

type matchInfo struct {
	StartLineNum int    `json:"StartLineNum"`
	EndLineNum   int    `json:"EndLineNum"`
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
func expandMatchWindow(content []byte, startOff, endOff, startLine, endLine int) grepWindow {
	endAnchor := endOff
	if endOff > startOff && content[endOff-1] == '\n' {
		endAnchor = endOff - 1
	}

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
		winStart -= size
		runesLeft++
		bytesLeft += size
	}

	winEnd := endAnchor
	truncRight := false
	if winEnd-startOff > maxGrepMatchBytes {
		trimmed := modeltext.TrimPartialRune(content[startOff : startOff+maxGrepMatchBytes])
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
	lastOff := 0
	lastLine := 1
	for _, match := range matches {
		lastLine += bytes.Count(contentBytes[lastOff:match[0]], []byte{'\n'})
		lastOff = match[0]
		startLine := lastLine
		endAnchor := match[1]
		if match[1] > match[0] && contentBytes[match[1]-1] == '\n' {
			endAnchor = match[1] - 1
		}
		endLine := startLine + bytes.Count(contentBytes[match[0]:endAnchor], []byte{'\n'})
		w := expandMatchWindow(contentBytes, match[0], match[1], startLine, endLine)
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
			StartLineNum: w.startLine,
			EndLineNum:   w.endLine,
			MatchContent: sb.String(),
		}
		infoBytes, err := json.Marshal(info)
		if err != nil {
			return nil, err
		}
		// 按序列化条目完整开销（键 + 冒号引号 + 值）计入预算
		cost := modeltext.Size(strconv.Itoa(index)) + 2 + modeltext.Size(string(infoBytes))
		if total+cost > modeltext.MaxInlineBytes-modeltext.OverheadReserve {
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
