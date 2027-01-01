package engine

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"HyperBot/service/engine/tools/functions"

	"github.com/mackerelio/go-osstat/memory"
	"github.com/rivo/uniseg"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/log"
	agentmemory "trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	memoryQuerySentences     = 5
	memoryChannelResults     = 5
	memorySimilarityDefault  = 0.22
	memoryGatedScoreMinScale = 0.30
)

// injectBaseStatus 向状态栏追加当前时间、工作目录与内存占用。
func injectBaseStatus(_ context.Context, workDir string, status *string) {
	datenow := time.Now().Format("2006-01-02 15:04:05")
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			workDir = "UNKNOWN"
		}
	}
	var memTotalStr string
	var memNowStr string
	memoryInfo, err := memory.Get()
	if err == nil {
		memTotalStr = strconv.FormatUint(memoryInfo.Total/1024/1024, 10)
		memNowStr = strconv.FormatUint(memoryInfo.Used/1024/1024, 10)
	} else {
		memTotalStr = "UNKNOWN"
		memNowStr = "UNKNOWN"
	}
	*status += fmt.Sprintf(`[STATUS] TIMENOW: %s , CWD: %s , MEMORY USAGE: %s/%s MB`, datenow, workDir, memNowStr, memTotalStr)
}

// injectTodoStatus 向状态栏追加当前待办清单。
func injectTodoStatus(ctx context.Context, status *string) {
	todoStatus := functions.TodoStatusBar(ctx)
	if todoStatus != "" {
		if *status != "" {
			*status += "\n"
		}
		*status += todoStatus
	}
}

// injectGoalStatus 向状态栏追加当前活动目标（仅限 active 状态）。
func injectGoalStatus(ctx context.Context, status *string) {
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil || inv.Session == nil {
		return
	}
	g, ok, err := goalext.GetGoal(inv.Session)
	if err != nil || !ok || g.Status != goalext.GoalStatusActive {
		return
	}
	appendStatusBlock(status, fmt.Sprintf("[GOAL] STATUS: %s | OBJECTIVE: %s", g.Status, g.Objective))
}

// injectMemoryStatus 基于用户输入与本轮推理尾部检索相关记忆并追加到状态栏。
func injectMemoryStatus(ctx context.Context, messages []model.Message, status *string) {
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil || inv.MemoryService == nil || inv.Session == nil {
		return
	}
	userQuery, reasoningQuery := buildMemoryQueries(messages)
	if userQuery == "" {
		return
	}
	userKey := agentmemory.UserKey{AppName: inv.Session.AppName, UserID: inv.Session.UserID}
	search := func(query string) ([]*agentmemory.Entry, error) {
		return inv.MemoryService.SearchMemories(ctx, userKey, query,
			agentmemory.WithSearchOptions(agentmemory.SearchOptions{
				Query:               query,
				MaxResults:          memoryChannelResults,
				SimilarityThreshold: memorySimilarityDefault,
			}))
	}

	userEntries, err := search(userQuery)
	if err != nil {
		log.WarnfContext(ctx, "[MEMORY] turn=%s user search failed: %v", inv.InvocationID, err)
		return
	}
	var reasoningEntries []*agentmemory.Entry
	if reasoningQuery != "" {
		reasoningEntries, err = search(reasoningQuery)
		if err != nil {
			log.WarnfContext(ctx, "[MEMORY] turn=%s reasoning search failed: %v", inv.InvocationID, err)
			return
		}
	}

	block, logLine := renderMemoryEntries(userEntries, reasoningEntries, reasoningQuery != "")
	log.InfofContext(ctx, "[MEMORY] turn=%s user_query=%q reasoning_query=%q %s",
		inv.InvocationID, userQuery, reasoningQuery, logLine)
	appendStatusBlock(status, block)
}

// buildMemoryQueries 提取最近一条真实用户输入及本轮助手推理文本作为记忆检索查询。
func buildMemoryQueries(messages []model.Message) (string, string) {
	var reasoningParts []string
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		switch msg.Role {
		case model.RoleUser:
			content := strings.TrimSpace(msg.Content)
			if content == "" {
				continue
			}
			query := ParseUserMessage(content).MemoryQuery
			if query == "" {
				continue
			}
			slices.Reverse(reasoningParts)
			reasoning := strings.Join(reasoningParts, " ")
			return query, tailSentences(reasoning, memoryQuerySentences)
		case model.RoleAssistant:
			if reasoning := strings.TrimSpace(msg.ReasoningContent); reasoning != "" {
				reasoningParts = append(reasoningParts, reasoning)
			}
		}
	}
	return "", ""
}

func tailSentences(s string, maxSentences int) string {
	rest := strings.TrimSpace(s)
	if rest == "" || maxSentences <= 0 {
		return ""
	}
	var sentences []string
	state := -1
	for rest != "" {
		var seg string
		seg, rest, state = uniseg.FirstSentenceInString(rest, state)
		if seg == "" {
			break
		}
		if sentence := strings.TrimSpace(seg); sentence != "" {
			sentences = append(sentences, sentence)
		}
	}
	if len(sentences) > maxSentences {
		sentences = sentences[len(sentences)-maxSentences:]
	}
	return strings.Join(sentences, " ")
}

// renderMemoryEntries 去重并按各自渠道最高分（带门控下限）归一化渲染双路记忆检索结果。
func renderMemoryEntries(userEntries, reasoningEntries []*agentmemory.Entry, includeReasoning bool) (string, string) {
	seen := make(map[string]bool)
	userEntries = prepareMemoryEntries(userEntries, seen)
	reasoningEntries = prepareMemoryEntries(reasoningEntries, seen)

	var sb strings.Builder
	sb.WriteString("[MEMORY]")
	appendMemoryChannel(&sb, "USER", userEntries)
	logLine := fmt.Sprintf("user=%d %s", len(userEntries), memoryEntryTags(userEntries))
	if includeReasoning {
		appendMemoryChannel(&sb, "REASONING", reasoningEntries)
		logLine += fmt.Sprintf(" reasoning=%d %s", len(reasoningEntries), memoryEntryTags(reasoningEntries))
	}
	return sb.String(), strings.TrimSpace(logLine)
}

func prepareMemoryEntries(entries []*agentmemory.Entry, seen map[string]bool) []*agentmemory.Entry {
	prepared := make([]*agentmemory.Entry, 0, memoryChannelResults)
	for _, entry := range entries {
		if entry == nil || entry.Memory == nil || strings.TrimSpace(entry.Memory.Memory) == "" || seen[entry.ID] {
			continue
		}
		seen[entry.ID] = true
		prepared = append(prepared, entry)
		if len(prepared) == memoryChannelResults {
			break
		}
	}
	return prepared
}

func appendMemoryChannel(sb *strings.Builder, label string, entries []*agentmemory.Entry) {
	sb.WriteString("\n[" + label + "]")
	if len(entries) == 0 {
		sb.WriteString(" 0 hits")
		return
	}
	maxScore := 0.0
	for _, entry := range entries {
		if entry.Score > maxScore {
			maxScore = entry.Score
		}
	}
	if maxScore < memoryGatedScoreMinScale {
		maxScore = memoryGatedScoreMinScale
	}
	for _, entry := range entries {
		percentage := 0
		if maxScore > 0 {
			percentage = int(entry.Score/maxScore*100 + 0.5)
		}
		sb.WriteString(fmt.Sprintf("\n- possibly relevant (%d%%): %s", percentage, entryText(entry)))
	}
}

func memoryEntryTags(entries []*agentmemory.Entry) string {
	tags := make([]string, 0, len(entries))
	for _, entry := range entries {
		tags = append(tags, fmt.Sprintf("%s:%.2f", entry.ID, entry.Score))
	}
	return strings.Join(tags, " ")
}

func appendStatusBlock(status *string, block string) {
	if block == "" {
		return
	}
	if *status != "" {
		*status += "\n"
	}
	*status += block
}

func entryText(e *agentmemory.Entry) string {
	return strings.Join(strings.Fields(e.Memory.Memory), " ")
}
