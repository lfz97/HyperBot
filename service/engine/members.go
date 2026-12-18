package engine

import (
	"fmt"
	"strings"

	"HyperBot/service/engine/config"
	functionTools "HyperBot/service/engine/tools/functions"

	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/tiktoken"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const workerAgentName = "Worker"

// agentRole 描述主 agent 与 Worker 装配时的差异化配置。
type agentRole struct {
	name        string
	prompt      string
	description string
	extraTools  []tool.Tool
	toolsets    []tool.ToolSet
	skillRepo   skill.Repository
	withGoal    bool
	// 须通过 mainCallbacks/workerCallbacks 整体装配，避免回调相互覆盖
	callbacks []llmagent.Option
}

// buildAgent 按角色配置构造 LLMAgent 实例。
func (r *runtimeState) buildAgent(role agentRole, modelConfig config.Model) (*llmagent.LLMAgent, error) {
	tools := make([]tool.Tool, 0, len(r.builtinTools)+len(role.extraTools))
	tools = append(tools, r.builtinTools...)
	tools = append(tools, role.extraTools...)

	mcps := r.mcpToolsets
	toolsets := make([]tool.ToolSet, 0, 1+len(mcps)+len(role.toolsets))
	toolsets = append(toolsets, r.builtinToolsets...)
	toolsets = append(toolsets, role.toolsets...)
	toolsets = append(toolsets, mcps...)

	counter, _ := tiktoken.New(modelConfig.Model)

	opts := []llmagent.Option{
		llmagent.WithGenerationConfig(buildGenerationConfig(modelConfig)), llmagent.WithTools(tools),
		llmagent.WithGlobalInstruction(role.prompt),
		llmagent.WithToolSets(toolsets),
		llmagent.WithRefreshToolSetsOnRun(true),
		llmagent.WithSkillsLoadedContentInToolResults(true),
		llmagent.WithAddSessionSummary(true),
		// 摘要以 user 消息注入，避免与 system prompt 冲突及破坏前缀缓存
		llmagent.WithSessionSummaryInjectionMode(llmagent.SessionSummaryInjectionUser),
		llmagent.WithSyncSummaryIntraRun(true),
		llmagent.WithEnableParallelTools(true),
	}
	opts = append(opts, contextCompactionOptions(modelConfig.ContextWindow, counter)...)
	if role.skillRepo != nil {
		// SkillRepo 为 nil 时必须跳过 WithSkills，否则工具声明会 panic
		opts = append(opts,
			llmagent.WithSkills(role.skillRepo),
			// 仅注入技能知识，执行统一经由 localexec
			llmagent.WithSkillToolProfile(llmagent.SkillToolProfileKnowledgeOnly),
		)
	}
	if role.description != "" {
		opts = append(opts, llmagent.WithDescription(role.description))
	}
	if role.withGoal {
		// 关闭扩展内置 guidance 注入，防止动态前置消息破坏前缀缓存
		opts = append(opts, llmagent.WithExtensions(
			goalext.New(
				goalext.WithGuidance(false),
				goalext.WithMaxRetries(3),
			),
		))
	}
	opts = append(opts, role.callbacks...)
	return configBaseAgent(
		role.name,
		modelConfig,
		opts,
	)
}

func buildGenerationConfig(modelConfig config.Model) model.GenerationConfig {
	genCfg := model.GenerationConfig{
		MaxTokens:       &modelConfig.MaxTokens,
		Stream:          modelConfig.Stream,
		ReasoningEffort: modelConfig.ReasoningEffortPtr(),
	}
	if strings.EqualFold(modelConfig.APIType, config.APITypeAnthropic) && genCfg.ReasoningEffort != nil {
		// Anthropic adaptive thinking 依赖 ThinkingEnabled=true 才会下发 output_config.effort
		enabled := true
		genCfg.ThinkingEnabled = &enabled
	}
	return genCfg
}

// initMainAgent 使用当前配置快照装配交互式主 agent。
func (r *runtimeState) initMainAgent() (*llmagent.LLMAgent, error) {
	return r.initMainAgentWith(r.config.snapshot().Model)
}

func (r *runtimeState) initMainAgentWith(modelConfig config.Model) (*llmagent.LLMAgent, error) {
	extra := make([]tool.Tool, 0, 16)
	if r.memoryService != nil {
		extra = append(extra, r.memoryService.Tools()...)
	}
	extra = append(extra, functionTools.GetTodoTools()...)
	if r.tasks != nil {
		extra = append(extra, r.tasks.Tools()...)
	}
	// 仅主 agent 注册 view_image，Worker 无可延续的用户对话流接收图片
	if modelConfig.Vision {
		extra = append(extra, functionTools.GetViewImageToolsInDir(r.workspace)...)
	}

	// 宿主级工具只挂主 agent：Worker 是无状态后台执行体，不持有控制面能力
	extra = append(extra, r.hostTools...)
	return r.buildAgent(agentRole{
		name:        r.agentID,
		prompt:      r.systemPrompt,
		description: fmt.Sprintf("%s — interactive command-line assistant: talks to the user, executes directly, and dispatches self-contained background work to Workers via task runs.", r.displayName()),
		extraTools:  extra,
		skillRepo:   r.mainSkillRepo(),
		withGoal:    true,
		callbacks:   r.mainCallbacksWith(modelConfig),
	}, modelConfig)
}

// initWorker 使用当前配置快照装配无状态后台执行 Worker agent。
func (r *runtimeState) initWorker() (*llmagent.LLMAgent, error) {
	return r.initWorkerWith(r.config.snapshot().Model)
}

func (r *runtimeState) initWorkerWith(modelConfig config.Model) (*llmagent.LLMAgent, error) {
	return r.buildAgent(agentRole{
		name:        workerAgentName,
		prompt:      r.workerPrompt,
		description: "Worker — stateless background execution agent. Give it one self-contained task; it executes with the standard tool set and returns a final report. No memory, no delegation, no follow-up questions.",
		toolsets:    r.workerToolsets,
		skillRepo:   r.skillRepo,
		callbacks:   r.workerCallbacksWith(modelConfig),
	}, modelConfig)
}

const (
	// pre-LLM 同步摘要兜底的窗口占比阈值（高于常规摘要器阈值 0.70）
	contextCompactionThresholdRatio = 0.75
)

// compactionTokenThresholds 根据上下文窗口大小返回工具结果的 Pass 1 与 Pass 2 token 阈值。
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
		// 必须开启 ContextCompaction 以启用 pre-LLM 同步摘要兜底
		llmagent.WithEnableContextCompaction(true),
		llmagent.WithContextCompactionThresholdRatio(contextCompactionThresholdRatio),
		llmagent.WithContextCompactionToolResultMaxTokens(pass1MaxTokens),
		llmagent.WithContextCompactionOversizedToolResultMaxTokens(pass2MaxTokens),
		// 关闭按需召回工具，避免 Pass 2 截断提示诱发重复 session_load 循环
		llmagent.WithEnableOnDemandSession(false),
		llmagent.WithContextCompactionTokenCounter(counter),
	}
}
