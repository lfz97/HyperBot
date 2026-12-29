package engine

import (
	"fmt"
	"strings"
)

const (
	EventKindView     = "view"
	EventKindTaskRun  = "taskrun"
	EventKindSchedule = "schedule"

	eventTagOpenPrefix = `<hyperbot-event kind="`
	eventTagOpenSuffix = `">`
	eventTagClose      = `</hyperbot-event>`
	escapedTagClose    = `&lt;/hyperbot-event&gt;`
)

// SteerAck 标识轮中注入消息消费后需要确认的队列类型位掩码。
type SteerAck uint8

const (
	SteerAckNone   SteerAck = 0
	SteerAckUser   SteerAck = 1 << 0
	SteerAckWorker SteerAck = 1 << 1
)

// TaskRunEvent 描述向主会话汇报的异步 Worker 终态状态信号（不含原始 Result 输出）。
type TaskRunEvent struct {
	RunID     string
	AgentName string
	Status    string
	Elapsed   string
	Error     string
}

// TaskRunActive 描述仍在后台执行的 Worker 任务摘要，供 /status 实时展示。
type TaskRunActive struct {
	RunID     string
	AgentName string
	Status    string
	Elapsed   string
	Task      string
}

// ParsedUserMessage 描述 role="user" 消息经统一信封解析后的投影、检索、标题与确认信息。
type ParsedUserMessage struct {
	Records     []Record
	MemoryQuery string
	TitleText   string
	Ack         SteerAck
}

type eventPolicy struct {
	emitRecord bool
	formatText func(body string) string
	ack        SteerAck
}

var eventPolicies = map[string]eventPolicy{
	EventKindView: {
		emitRecord: false,
		ack:        SteerAckNone,
	},
	EventKindSchedule: {
		emitRecord: false,
		ack:        SteerAckNone,
	},
	EventKindTaskRun: {
		emitRecord: true,
		formatText: compactTaskRunDisplay,
		ack:        SteerAckWorker,
	},
}

// FormatSystemEvent 将内部事件正文封装为带明确闭合边界的 <hyperbot-event kind="...">...</hyperbot-event> 信封。
func FormatSystemEvent(kind, body string) string {
	kind = strings.TrimSpace(kind)
	safeBody := strings.ReplaceAll(body, eventTagClose, escapedTagClose)
	if strings.Contains(safeBody, "\n") {
		return fmt.Sprintf("%s%s%s\n%s\n%s", eventTagOpenPrefix, kind, eventTagOpenSuffix, strings.Trim(safeBody, "\n"), eventTagClose)
	}
	return fmt.Sprintf("%s%s%s%s%s", eventTagOpenPrefix, kind, eventTagOpenSuffix, safeBody, eventTagClose)
}

// WrapSystemEvent 将外部传入的原始触发文本幂等包裹为指定 kind 的系统事件信封。
func WrapSystemEvent(kind, body string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, eventTagOpenPrefix) {
		return trimmed
	}
	return FormatSystemEvent(kind, trimmed)
}

// FormatTaskRunEventBody 格式化仅包含状态与耗时的 Worker 终态通知正文（绝不包含原始 Result 输出）。
func FormatTaskRunEventBody(events []TaskRunEvent) string {
	if len(events) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Background task runs finished:")
	for _, ev := range events {
		agent := strings.TrimSpace(ev.AgentName)
		if agent == "" {
			agent = workerAgentName
		}
		id := strings.TrimSpace(ev.RunID)
		status := strings.TrimSpace(ev.Status)
		if status == "" {
			status = "completed"
		}
		elapsed := strings.TrimSpace(ev.Elapsed)

		b.WriteString("\n- ")
		b.WriteString(agent)
		if id != "" {
			b.WriteString("(")
			b.WriteString(id)
			b.WriteString(")")
		}
		b.WriteString(" ")
		b.WriteString(status)
		if elapsed != "" {
			b.WriteString(" (")
			b.WriteString(elapsed)
			b.WriteString(")")
		}
		if status == "failed" {
			if errText := strings.TrimSpace(ev.Error); errText != "" {
				b.WriteString(": ")
				b.WriteString(errText)
			}
		}
	}
	b.WriteString("\nUse get_task_run (or read_task_run_transcript) to inspect the result before reporting.")
	return b.String()
}

// ComposeSteerPrompt 按方案 A 合并待注入的 Worker 终态事件（在前）与用户输入（在后）为单条消息。
func ComposeSteerPrompt(workerEvents []TaskRunEvent, userInputs []string) string {
	var parts []string
	if body := FormatTaskRunEventBody(workerEvents); body != "" {
		parts = append(parts, FormatSystemEvent(EventKindTaskRun, body))
	}
	for _, s := range userInputs {
		if strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

// ParseUserMessage 解析 role="user" 消息前导的统一信封块与尾部真实用户文本，
// 兼容历史持久化记录中的旧版 [view] attached 前缀。
func ParseUserMessage(content string) ParsedUserMessage {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ParsedUserMessage{}
	}
	// 兼容旧版 session.db 中持久化的纯文本图片标记。
	if strings.HasPrefix(trimmed, ViewMarkerPrefix) {
		return ParsedUserMessage{Ack: SteerAckNone}
	}

	var parsed ParsedUserMessage
	rest := trimmed
	for strings.HasPrefix(rest, eventTagOpenPrefix) {
		kind, body, after, ok := peelLeadingEvent(rest)
		if !ok {
			break
		}
		policy, known := eventPolicies[kind]
		if !known {
			// 未知事件类型向前兼容为单行 RecSystem，不污染记忆与标题。
			if text := compactOneLine(body); text != "" {
				parsed.Records = append(parsed.Records, Record{Type: RecSystem, Text: text})
			}
		} else {
			if policy.emitRecord {
				text := ""
				if policy.formatText != nil {
					text = policy.formatText(body)
				} else {
					text = compactOneLine(body)
				}
				if text != "" {
					parsed.Records = append(parsed.Records, Record{Type: RecSystem, Text: text})
				}
			}
			parsed.Ack |= policy.ack
		}
		rest = strings.TrimSpace(after)
	}

	if rest != "" {
		parsed.Records = append(parsed.Records, Record{Type: RecUser, Text: rest})
		parsed.MemoryQuery = rest
		parsed.TitleText = rest
		parsed.Ack |= SteerAckUser
	}
	return parsed
}

// ProjectUserRecords 将提交给模型的 user 消息投影为待落盘/展示的时间线记录。
func ProjectUserRecords(content string) []Record {
	return ParseUserMessage(content).Records
}

// ExtractSystemEventPreview 提取系统事件信封（或普通文本）的首行紧凑预览，用于 /status 缓冲展示。
func ExtractSystemEventPreview(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	if _, body, _, ok := peelLeadingEvent(trimmed); ok {
		trimmed = body
	}
	for _, line := range strings.Split(trimmed, "\n") {
		if compacted := compactOneLine(line); compacted != "" {
			return truncatePreviewRunes(compacted, 120)
		}
	}
	return ""
}

// DescribeTurnPrompt 从提交给主 Agent 的 prompt 提取规范化触发来源（user/worker/schedule/mixed）与紧凑首行摘要（≤120 rune）。
func DescribeTurnPrompt(content string) (source, summary string) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || strings.HasPrefix(trimmed, ViewMarkerPrefix) {
		return "user", ""
	}
	var (
		hasView         bool
		hasWorker       bool
		hasSchedule     bool
		workerParts     []string
		scheduleSummary string
	)
	rest := trimmed
	for strings.HasPrefix(rest, eventTagOpenPrefix) {
		kind, body, after, ok := peelLeadingEvent(rest)
		if !ok {
			break
		}
		switch kind {
		case EventKindView:
			// 隐藏图片标记不计入触发来源或摘要
			hasView = true
		case EventKindTaskRun:
			hasWorker = true
			if text := compactTaskRunDisplay(body); text != "" {
				workerParts = append(workerParts, text)
			}
		case EventKindSchedule:
			hasSchedule = true
			if scheduleSummary == "" {
				scheduleSummary = firstCompactLine(body)
			}
		default:
			// 未知类型交由兜底逻辑提取首行预览
		}
		rest = strings.TrimSpace(after)
	}
	userText := firstCompactLine(rest)
	workerSummary := strings.Join(workerParts, " · ")

	switch {
	case userText != "" && hasWorker:
		if workerSummary != "" {
			return "mixed", truncatePreviewRunes(userText+" · "+workerSummary, 120)
		}
		return "mixed", truncatePreviewRunes(userText, 120)
	case userText != "":
		return "user", truncatePreviewRunes(userText, 120)
	case hasWorker:
		return "worker", truncatePreviewRunes(workerSummary, 120)
	case hasSchedule:
		return "schedule", truncatePreviewRunes(scheduleSummary, 120)
	case hasView:
		return "user", ""
	default:
		return "user", ExtractSystemEventPreview(content)
	}
}

func firstCompactLine(s string) string {
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if compacted := compactOneLine(line); compacted != "" {
			return compacted
		}
	}
	return ""
}

func peelLeadingEvent(s string) (kind, body, after string, ok bool) {
	if !strings.HasPrefix(s, eventTagOpenPrefix) {
		return "", "", "", false
	}
	openEnd := strings.Index(s[len(eventTagOpenPrefix):], eventTagOpenSuffix)
	if openEnd < 0 {
		return "", "", "", false
	}
	kind = strings.TrimSpace(s[len(eventTagOpenPrefix) : len(eventTagOpenPrefix)+openEnd])
	if kind == "" {
		return "", "", "", false
	}
	bodyStart := len(eventTagOpenPrefix) + openEnd + len(eventTagOpenSuffix)
	closeIdx := strings.Index(s[bodyStart:], eventTagClose)
	if closeIdx < 0 {
		return "", "", "", false
	}
	body = strings.ReplaceAll(s[bodyStart:bodyStart+closeIdx], escapedTagClose, eventTagClose)
	body = strings.TrimSpace(body)
	after = s[bodyStart+closeIdx+len(eventTagClose):]
	return kind, body, after, true
}

func compactTaskRunDisplay(body string) string {
	var bullets []string
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "- ") {
			item := strings.TrimSpace(strings.TrimPrefix(t, "- "))
			if item != "" {
				bullets = append(bullets, item)
			}
		}
	}
	if len(bullets) > 0 {
		return strings.Join(bullets, " · ")
	}
	return compactOneLine(body)
}

func compactOneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncatePreviewRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes]) + "…"
}
