package engine

import (
	"fmt"
	"strings"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/models"
	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/logx"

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
	toolSets    []tool.ToolSet
	skillRepo   skill.Repository
	toolFilter  tool.FilterFunc
	withGoal    bool
	// 须通过 mainCallbacksWith/workerCallbacksWith 整体装配，避免回调相互覆盖
	callbacks []llmagent.Option
}

// newTokenCounter 构造 BPE 计数器；构造失败时返回无类型 nil，避免向 model.TokenCounter 存入 typed-nil 指针。
func newTokenCounter(modelName string) model.TokenCounter {
	counter, err := tiktoken.New(modelName)
	if err != nil {
		return nil
	}
	return counter
}

// buildAgent 按角色配置构造 LLMAgent 实例。
func (r *runtimeState) buildAgent(role agentRole, modelConfig config.Model, counter model.TokenCounter) (*llmagent.LLMAgent, error) {
	tools := make([]tool.Tool, 0, len(r.builtinTools)+len(role.extraTools))
	tools = append(tools, r.builtinTools...)
	tools = append(tools, role.extraTools...)

	mcps := r.mcpToolSets
	toolSets := make([]tool.ToolSet, 0, len(role.toolSets)+len(mcps))
	toolSets = append(toolSets, role.toolSets...)
	toolSets = append(toolSets, mcps...)

	opts := []llmagent.Option{
		llmagent.WithGenerationConfig(buildGenerationConfig(modelConfig)), llmagent.WithTools(tools),
		llmagent.WithGlobalInstruction(role.prompt),
		llmagent.WithToolSets(toolSets),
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
	if role.toolFilter != nil {
		opts = append(opts, llmagent.WithToolFilter(role.toolFilter))
	}
	if role.withGoal {
		agentID := r.agentID
		// 关闭扩展内置 guidance 注入，防止动态前置消息破坏前缀缓存
		opts = append(opts, llmagent.WithExtensions(
			goalext.New(
				goalext.WithGuidance(false),
				goalext.WithMaxRetries(3),
				goalext.WithOnEnforce(func(evt goalext.EnforceEvent) {
					goalID := ""
					if evt.Goal != nil {
						goalID = evt.Goal.ID
					}
					if evt.Reason == goalext.ReasonExhausted {
						logx.Agent(agentID).Warnf("goal enforce exhausted: goal=%s attempt=%d/%d", goalID, evt.AttemptNumber, evt.MaxRetries)
						return
					}
					logx.Agent(agentID).Infof("goal enforce blocked premature finish: goal=%s attempt=%d/%d", goalID, evt.AttemptNumber, evt.MaxRetries)
				}),
			),
		))
	}
	opts = append(opts, role.callbacks...)
	mdl, err := models.New(modelConfig, models.Options{AllowImageContent: modelConfig.Vision})
	if err != nil {
		return nil, err
	}
	opts = append(opts, llmagent.WithModel(mdl))
	return llmagent.New(role.name, opts...), nil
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

func (r *runtimeState) initMainAgentWith(modelConfig config.Model, counter model.TokenCounter) (*llmagent.LLMAgent, error) {
	extra := make([]tool.Tool, 0, 16)
	if r.memoryService != nil {
		extra = append(extra, r.memoryService.Tools()...)
	}
	extra = append(extra, functions.GetTodoTools()...)
	if r.tasks != nil {
		extra = append(extra, r.tasks.Tools()...)
	}
	// 仅主 agent 注册 view_image，Worker 无可延续的用户对话流接收图片
	if modelConfig.Vision {
		extra = append(extra, functions.GetViewImageToolsInDir(r.workDir)...)
	}

	// 宿主级工具只挂主 agent：Worker 是无状态后台执行体，不持有控制面能力
	extra = append(extra, r.hostTools...)
	return r.buildAgent(agentRole{
		name:        r.agentID,
		prompt:      r.mainSystemPrompt,
		description: fmt.Sprintf("%s — interactive command-line assistant: talks to the user, executes directly, and dispatches self-contained background work to Workers via task runs.", r.displayName()),
		extraTools:  extra,
		toolSets:    r.mainToolSets,
		skillRepo:   r.mainSkillRepo(),
		toolFilter:  r.toolFilter,
		withGoal:    true,
		callbacks:   r.mainCallbacksWith(modelConfig, counter),
	}, modelConfig, counter)
}

func (r *runtimeState) initWorkerWith(modelConfig config.Model, counter model.TokenCounter) (*llmagent.LLMAgent, error) {
	return r.buildAgent(agentRole{
		name:        workerAgentName,
		prompt:      r.workerSystemPrompt,
		description: "Worker — stateless background execution agent. Give it one self-contained task; it executes with the standard tool set and returns a final report. No memory, no delegation, no follow-up questions.",
		toolSets:    r.workerToolSets,
		skillRepo:   r.skillRepo,
		callbacks:   r.workerCallbacksWith(modelConfig, counter),
	}, modelConfig, counter)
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
