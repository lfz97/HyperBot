package engine

// members.go 主 agent 与 Worker 的装配路径。两者是同一份实现的两个实例而非两套
// 代码：共用模型参数、内置工具、执行工具集、技能库与上下文压缩策略——差别只有
// 提示词、专属工具（记忆/todo/taskrun 调度面只给主 agent）与状态栏开关。
// 给主 agent 加工具或改压缩参数，Worker 自动同步。

import (
	"errors"
	"fmt"

	"HyperBot/service/engine/agent"
	"HyperBot/service/engine/config"
	functionTools "HyperBot/service/engine/tools/functions"

	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/tiktoken"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// workerAgentName 是 taskrun 派发的执行 agent 名（runner 具名注册，见 newRunner）。
const workerAgentName = "Worker"

// agentRole 是一次 agent 装配里"有差异"的部分。
type agentRole struct {
	name        string
	prompt      string
	description string

	// extraTools 只给主 agent：记忆、todo、taskrun 调度面。
	// Worker 一个都不挂——它调不动别人，也不维护跨轮状态。
	extraTools []tool.Tool

	// withGoal 只给主 agent：Goal 是 engagement 的完成定义，Worker 不持有。
	withGoal bool

	// callbacks 是这个 agent 的全部框架回调（状态栏、max_tokens 钳制、view 图片
	// 投递），由 agent.MainCallbacks / agent.WorkerCallbacks 一次装齐：WithModelCallbacks
	// 与 WithToolCallbacks 都是整体覆盖语义，不在别处零散追加。
	callbacks []llmagent.Option
}

// buildAgent 装配主 agent 与 Worker 的唯一入口。
func (e *Engine) buildAgent(role agentRole, modelConfig config.Model) (*llmagent.LLMAgent, error) {
	// ConfigBaseAgent 对未知 APIType 是静默不设模型（agent 建得出来、跑起来才失败），
	// 这里先挡住，给出可读的配置错误。
	apiType := modelConfig.APIType
	if apiType != "openai" && apiType != "anthropic" {
		return nil, errors.New("unsupported API type, check the Model.APIType field in your config")
	}

	tools := make([]tool.Tool, 0, len((*e).builtinTools)+len(role.extraTools))
	tools = append(tools, (*e).builtinTools...)
	tools = append(tools, role.extraTools...)

	// 执行工具集与 MCP 工具集是共享实例：同一份作业表、同一批 MCP 子进程。
	toolsets := make([]tool.ToolSet, 0, 1+len((*e).mcpToolsets))
	toolsets = append(toolsets, (*e).builtinToolsets...)
	toolsets = append(toolsets, (*e).mcpToolsets...)

	// tiktoken 计数器：compaction 阈值判定与 max_tokens 钳制共用；失败为 nil，各自 fail-open
	counter, _ := tiktoken.New(modelConfig.Model)

	opts := []llmagent.Option{
		llmagent.WithGenerationConfig(model.GenerationConfig{
			MaxTokens:       &modelConfig.MaxTokens,
			Stream:          modelConfig.Stream,
			ReasoningEffort: modelConfig.ReasoningEffortPtr(), // 思考强度，来自配置 reasoning_effort 字段，留空不下发
		}), llmagent.WithTools(tools),
		llmagent.WithGlobalInstruction(role.prompt),
		llmagent.WithToolSets(toolsets),
		llmagent.WithRefreshToolSetsOnRun(true),
		llmagent.WithSkillsLoadedContentInToolResults(true),
		llmagent.WithAddSessionSummary(true),                                           //启用上下文压缩注入
		llmagent.WithSessionSummaryInjectionMode(llmagent.SessionSummaryInjectionUser), //摘要注入到user message，不与system prompt中的SOP规则竞争优先级
		llmagent.WithSyncSummaryIntraRun(true),                                         //在同一次对话中同步更新摘要
		llmagent.WithEnableParallelTools(true),                                         //启用并行工具调用，提升工具调用效率
	}
	opts = append(opts, contextCompactionOptions(modelConfig.ContextWindow, counter)...)
	if (*e).SkillRepo != nil {
		// SkillRepo 为 nil 时必须跳过（loadSkills 忽略了 NewFSRepository 的错误）：
		// WithSkills(nil) 仍会挂载 skill 工具，其 Declaration 在 nil repo 上直接 panic。
		opts = append(opts,
			llmagent.WithSkills((*e).SkillRepo),
			//仅注入知识，不注入执行工具的能力，统一通过localexec执行
			llmagent.WithSkillToolProfile(llmagent.SkillToolProfileKnowledgeOnly),
		)
	}
	if role.description != "" {
		opts = append(opts, llmagent.WithDescription(role.description))
	}
	if role.withGoal {
		// Goal 的静态说明已经写进 systemprompt.md；关闭扩展的 guidance 注入，
		// 避免每次 BeforeModel 在 system 前部插一条动态消息破坏前缀缓存。
		opts = append(opts, llmagent.WithExtensions(
			goalext.New(
				goalext.WithGuidance(false),
				goalext.WithMaxRetries(3),
			),
		))
	}
	opts = append(opts, role.callbacks...)
	return agent.ConfigBaseAgent(
		role.name,
		modelConfig,
		opts,
	), nil
}

// initMainAgent 装配主 agent：与用户对话、自己执行、按需派 Worker。
func (e *Engine) initMainAgent() (*llmagent.LLMAgent, error) {
	modelConfig := e.config.snapshot().Model
	extra := make([]tool.Tool, 0, 16)
	if (*e).SqliteMemoryService != nil {
		extra = append(extra, (*e).SqliteMemoryService.Tools()...) //记忆工具加入全局工具列表，Agent 才能调用
	}
	extra = append(extra, functionTools.GetTodoTools()...) // 框架内置 todo_write：计划只由主 agent 持有
	if (*e).taskTools != nil {
		extra = append(extra, (*e).taskTools.All()...) // start/list/get/wait/cancel/read_task_run_transcript
	}
	// view_image 只给主 agent：图片作为当前对话的排队输入送回同一轮，Worker 没有可
	// 延续的用户对话，送进去的图片消息没有归宿。
	var enqueueView func(model.Message) error
	if modelConfig.Vision {
		extra = append(extra, functionTools.GetViewImageTools()...)
		enqueueView = e.enqueueViewImage
	}

	// 状态栏 + 动态max_tokens钳制（公式见 agent/maxtokens.go）。
	// display 与 flight 都是 e：Engine 同时实现 SetTodoText（engineState.go）与
	// AppendFlightStatus（flight.go），flight 非 nil 才注入在途任务摘要。
	counter, _ := tiktoken.New(modelConfig.Model)
	clamp := &agent.TokenClampConfig{
		Counter:       counter,
		ContextWindow: modelConfig.ContextWindow,
		CfgMaxTokens:  modelConfig.MaxTokens,
	}
	return e.buildAgent(agentRole{
		name:        (*e).Agentname,
		prompt:      (*e).Systemprompt,
		description: fmt.Sprintf("%s — interactive command-line assistant: talks to the user, executes directly, and dispatches self-contained background work to Workers via task runs.", (*e).Agentname),
		extraTools:  extra,
		withGoal:    true,
		callbacks:   agent.MainCallbacks(e, e, clamp, enqueueView),
	}, modelConfig)
}

// initWorker 装配后台任务执行者：同一套工具、同一份技能库、同一个模型，
// 但没有记忆、没有 todo、没有调度权——它只把手里那一件事做完并交回报告。
func (e *Engine) initWorker() (*llmagent.LLMAgent, error) {
	modelConfig := e.config.snapshot().Model
	// Worker 只注入基础状态栏（时间/工作目录/内存）+ max_tokens 钳制：
	// 不读主对话的 todo、不查记忆、不关心在途的兄弟任务。
	counter, _ := tiktoken.New(modelConfig.Model)
	clamp := &agent.TokenClampConfig{
		Counter:       counter,
		ContextWindow: modelConfig.ContextWindow,
		CfgMaxTokens:  modelConfig.MaxTokens,
	}
	return e.buildAgent(agentRole{
		name:        workerAgentName,
		prompt:      (*e).WorkerPrompt,
		description: "Worker — stateless background execution agent. Give it one self-contained task; it executes with the shared tools and returns a final report. No memory, no delegation, no follow-up questions.",
		callbacks:   agent.WorkerCallbacks(clamp),
	}, modelConfig)
}

const (
	// contextCompactionThresholdRatio 触发 pre-LLM 同步摘要保护（maybeCompactContextBeforeLLM）
	// 的窗口比例；设为 0.75，略高于摘要器阈值 0.70 作为第二道同步兜底线。
	contextCompactionThresholdRatio = 0.75
)

// compactionTokenThresholds 按模型 ContextWindow 缩放 Pass 1 / Pass 2 工具结果预算：
//   - ≥500K（1M 档）：Pass 1=32768, Pass 2=24576——常规 <64KB 代码/日志（约 10K–22K tokens）
//     零 Pass 1 KV 前缀缓存击穿，仅极端高密度大文本触发 Pass 2 首尾截断。
//   - 128K–500K 档：Pass 1=24576, Pass 2=16384——放行常用 8K–16K 文件同时控住单轮突发风险。
//   - ≤64K / 未知窗口：回落 8192/8192 安全基线。
func compactionTokenThresholds(contextWindow int) (pass1MaxTokens, pass2MaxTokens int) {
	switch {
	case contextWindow >= 500000:
		return 32768, 24576
	case contextWindow >= 128000:
		return 24576, 16384
	default:
		return 8192, 8192
	}
}

func contextCompactionOptions(contextWindow int, counter model.TokenCounter) []llmagent.Option {
	pass1MaxTokens, pass2MaxTokens := compactionTokenThresholds(contextWindow)
	return []llmagent.Option{
		// 保留 EnableContextCompaction(true)：除 Pass 2 首尾保护外，llmflow 依赖该开关开启
		// pre-LLM 同步摘要兜底（maybeCompactContextBeforeLLM），关闭它会导致大任务先破窗再摘要。
		llmagent.WithEnableContextCompaction(true),
		llmagent.WithContextCompactionThresholdRatio(contextCompactionThresholdRatio),
		llmagent.WithContextCompactionToolResultMaxTokens(pass1MaxTokens),
		llmagent.WithContextCompactionOversizedToolResultMaxTokens(pass2MaxTokens),
		// 关闭按需召回工具（session_load / session_search）：消融实验显示工程任务常规 0 调用，
		// 而在单轮突发触发 Pass 2 时，recovery 提示反而诱发重复 session_load 放大环路。
		llmagent.WithEnableOnDemandSession(false),
		llmagent.WithContextCompactionTokenCounter(counter),
	}
}
