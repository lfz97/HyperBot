package tui

// ask_user 工具块的渲染：把 external tool 的 questions/answers JSON 渲染成
// 可读的问答块。同一个函数同时服务两种状态：
//   - result 为空：调用还在等用户回答（历史里的悬空调用）；
//   - result 非空：已回答或已取消（tool result 到达后由 toolBuf 配对）。
//
// 走工具块通道而不是新造 record 类型：assistant 消息本来就带着 tool_calls，
// /resume 重放也是同一条 message 记录，两边的渲染因此天然一致。

import (
	"encoding/json"
	"strings"
)

const askUserToolName = "ask_user"

type askViewOption struct {
	Label string `json:"label"`
}

type askViewQuestion struct {
	Question string          `json:"question"`
	Options  []askViewOption `json:"options"`
}

type askViewArgs struct {
	Questions []askViewQuestion `json:"questions"`
}

type askViewAnswer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Answered bool   `json:"answered"`
}

type askViewResult struct {
	Cancelled bool            `json:"cancelled"`
	Answers   []askViewAnswer `json:"answers"`
}

// askUserView 渲染 ask_user 卡片（不含外层 msgIndent）。
func askUserView(args, result string, w int) string {
	textW := max(10, w-msgIndentW-2)

	var in askViewArgs
	_ = json.Unmarshal([]byte(args), &in)
	var res askViewResult
	hasResult := strings.TrimSpace(result) != ""
	if hasResult {
		_ = json.Unmarshal([]byte(result), &res)
	}

	lines := make([]string, 0, 8)
	head := colorText(cInfo, "? ask_user")
	if hasResult {
		if res.Cancelled {
			head += "  " + colorText(cWarning, "cancelled")
		} else {
			head += "  " + colorText(cSuccessSubtle, "answered")
		}
	} else {
		head += "  " + colorText(cFgMuted, "waiting for you")
	}
	lines = append(lines, head)

	type pair struct {
		question string
		answer   string
		answered bool
	}
	pairs := make([]pair, 0, len(in.Questions))
	for _, q := range in.Questions {
		pairs = append(pairs, pair{question: strings.TrimSpace(q.Question)})
	}
	for i := range pairs {
		if i < len(res.Answers) {
			pairs[i].answer = strings.TrimSpace(res.Answers[i].Answer)
			pairs[i].answered = res.Answers[i].Answered
			if pairs[i].question == "" {
				pairs[i].question = strings.TrimSpace(res.Answers[i].Question)
			}
		}
	}
	// 参数不可解析时退回 result 里的问题列表（至少历史可读）。
	if len(pairs) == 0 && hasResult {
		for _, a := range res.Answers {
			pairs = append(pairs, pair{
				question: strings.TrimSpace(a.Question),
				answer:   strings.TrimSpace(a.Answer),
				answered: a.Answered,
			})
		}
	}

	for i, p := range pairs {
		label := "  " + colorText(cFgMuted, "Q") + colorText(cFgBase, itoa(i+1)+".")
		if p.question != "" {
			// 问题按卡片可用宽折行：长问题不能撑破工具块（viewport 不做软换行）。
			qLines := askWrapLines(firstLine(p.question), max(10, textW-4), 3)
			label += " " + colorText(cFgBase, qLines[0])
			lines = append(lines, label)
			for _, ln := range qLines[1:] {
				lines = append(lines, "     "+colorText(cFgBase, ln))
			}
		} else {
			lines = append(lines, label)
		}
		switch {
		case p.answered && p.answer != "":
			for _, ln := range askWrapLines("✔ "+p.answer, textW, 4) {
				lines = append(lines, "    "+colorText(cSuccessSubtle, ln))
			}
		case hasResult:
			lines = append(lines, "    "+colorText(cFgMuted, "✘ 未回答"))
		default:
			lines = append(lines, "    "+colorText(cFgMuted, "… 等待回答"))
		}
		// 等待态把选项摘要出来，回看历史时知道当时可选什么。
		if !p.answered && !hasResult {
			if opts := askOptionSummary(in.Questions, i); opts != "" {
				opts, _ = truncateByWidth(opts, max(10, textW-6))
				lines = append(lines, "    "+colorText(cFgMostSubtle, "选项: "+opts))
			}
		}
	}
	return strings.Join(lines, "\n")
}

func askOptionSummary(qs []askViewQuestion, i int) string {
	if i < 0 || i >= len(qs) {
		return ""
	}
	parts := make([]string, 0, len(qs[i].Options))
	for _, o := range qs[i].Options {
		if l := strings.TrimSpace(o.Label); l != "" {
			parts = append(parts, l)
		}
	}
	return strings.Join(parts, " · ")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// itoa 避免为一个数字引入 strconv（与项目其他手写小工具一致）。
func itoa(n int) string {
	if n <= 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
