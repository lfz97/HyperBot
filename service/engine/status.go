package engine

import (
	"context"
	"fmt"
	"log"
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
	agentmemory "trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	memoryQuerySentences = 5
	memoryChannelResults = 5 // 每路 5 条，双路合计最多 10 条
)

// 状态栏：在消息末尾追加当前状态（时间、工作目录、内存、todo、相关记忆、在途任务）。
// 追加在末尾而非头部：状态栏每次变化，放头部会破坏自动前缀缓存（实测尾部99%命中 vs 头部0）；
// 因此必须关闭框架的 system 前置重排（openai.WithOptimizeForCache，见 openai.go）。
// 状态栏不进 session（仅存在于当次请求副本），不污染摘要/上下文压缩。
// 注入动作分散在各 inject* 函数里，注册点统一在 callbacks.go（mainCallbacks /
// workerCallbacks）；clamp 非 nil 时在注入后做动态 max_tokens 钳制。

// Worker 只注入基础状态栏（时间、工作目录、内存）+ max_tokens 钳制，不读主对话
// 的 todo 清单、不做记忆检索、不关心在途的兄弟任务——那些是主 agent 的全局视野，
// 混进 Worker 的请求只会稀释它对单一任务的注意力（装配见 workerCallbacks）。

// 基础状态栏：时间、工作目录、内存。
func injectBaseStatus(_ context.Context, status *string) {
	datenow := time.Now().Format("2006-01-02 15:04:05")
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "UNKNOWN"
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
	*status += fmt.Sprintf(`[STATUS] TIMENOW: %s , CWD: %s , MEMORY USAGE: %s/%s MB`, datenow, cwd, memNowStr, memTotalStr)
}

// 追加当前 agent 的 todo 清单到 prompt [STATUS] 尾部（无清单时为空串不追加）。
// 清单变化只在尾部，不破坏前缀缓存；TUI 的 TodoBar 直接从消息记录中提取最近一次有效 todo_write 调用，不经回调推送。
func injectTodoStatus(ctx context.Context, status *string) {
	todoStatus := functionTools.TodoStatusBar(ctx)
	if todoStatus != "" {
		if *status != "" {
			*status += "\n"
		}
		*status += todoStatus
	}
}

// injectGoalStatus 把当前 active goal 追加到尾部状态栏。Goal 扩展的静态
// guidance 已关闭（避免破坏前缀缓存），因此 objective 由这里每次模型调用注入；
// terminal goal 不再追加，避免已经结束的目标继续干扰当前回合。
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

// 每次模型调用独立检索：用户完整输入召回相似任务，当前轮所有 reasoning 的尾部
// 五句召回执行现场经验。reasoning 不存在时只查用户输入，不使用 content 兜底。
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
				SimilarityThreshold: 0.03,
			}))
	}

	userEntries, err := search(userQuery)
	if err != nil {
		log.Printf("[MEMORY] turn=%s user search failed: %v", inv.InvocationID, err)
		return
	}
	var reasoningEntries []*agentmemory.Entry
	if reasoningQuery != "" {
		reasoningEntries, err = search(reasoningQuery)
		if err != nil {
			log.Printf("[MEMORY] turn=%s reasoning search failed: %v", inv.InvocationID, err)
			return
		}
	}

	block, logLine := renderMemoryEntries(userEntries, reasoningEntries, reasoningQuery != "")
	log.Printf("[MEMORY] turn=%s user_query=%q reasoning_query=%q %s",
		inv.InvocationID, userQuery, reasoningQuery, logLine)
	appendStatusBlock(status, block)
}

// buildMemoryQueries 收集当前轮所有 assistant 的 reasoning，遇到最近 user 即停。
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
			// view 工具插入的图片消息是引擎生成的标记文本，不是用户表达；
			// 用它做召回查询只会把 "[view] attached ..." 送进检索。
			if IsViewMarker(content) {
				continue
			}
			slices.Reverse(reasoningParts)
			reasoning := strings.Join(reasoningParts, " ")
			return content, tailSentences(reasoning, memoryQuerySentences)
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

// renderMemoryEntries 分渠道展示并按渠道内最高分归一化；不同 query 的原始分不直接比较。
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
	for _, entry := range entries {
		percentage := 0
		if maxScore > 0 {
			percentage = int(entry.Score/maxScore*100 + 0.5)
		}
		sb.WriteString(fmt.Sprintf("\n- 可能与当前相关（%d%%）：%s", percentage, entryText(entry)))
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
	if e == nil || e.Memory == nil {
		return ""
	}
	return strings.Join(strings.Fields(e.Memory.Memory), " ")
}
