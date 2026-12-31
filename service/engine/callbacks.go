package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/logx"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// ToolGuard 定义引擎在 BeforeTool 阶段校验工具调用权限的最小契约。
type ToolGuard interface {
	CheckTool(workDir string, args *tool.BeforeToolArgs) (reason string, blocked bool)
}

// PathReadGuard 为 ToolGuard 的可选扩展接口，供目录遍历类工具（如 glob）在入栈前跳过受保护路径。
type PathReadGuard interface {
	IsReadBlocked(workDir, path string) bool
}

func newTokenClampFor(modelConfig config.Model, counter model.TokenCounter) *TokenClampConfig {
	return &TokenClampConfig{
		Counter:       counter,
		ContextWindow: modelConfig.ContextWindow,
		CfgMaxTokens:  modelConfig.MaxTokens,
	}
}

// mainCallbacksWith 构建主 agent 的全量框架回调（WithModelCallbacks/WithToolCallbacks 为整体覆盖语义）。
func (r *runtimeState) mainCallbacksWith(modelConfig config.Model, counter model.TokenCounter) []llmagent.Option {
	opts := []llmagent.Option{
		llmagent.WithModelCallbacks(r.mainModelCallbacksWith(modelConfig, counter)),
	}
	// 所有 BeforeTool/AfterTool 回调必须注册在同一次 WithToolCallbacks 里（整体覆盖语义）。
	toolCallbacks := tool.NewCallbacks().RegisterAfterTool(r.todoSnapshotAfterTool)
	if r.toolGuard != nil {
		toolCallbacks.RegisterBeforeTool(r.toolGuardBeforeTool)
	}
	if modelConfig.Vision {
		toolCallbacks.RegisterAfterTool(viewSteerAfterTool(r.enqueueViewImage))
	}
	opts = append(opts, llmagent.WithToolCallbacks(toolCallbacks))
	return opts
}

// toolGuardBeforeTool 在工具执行前调用注入的 ToolGuard；拦截时通过 CustomResult 短路，
// 避免直接返回 error 触发框架 toolAdmissionError 而中止整轮 turn。
func (r *runtimeState) toolGuardBeforeTool(
	_ context.Context,
	args *tool.BeforeToolArgs,
) (*tool.BeforeToolResult, error) {
	if r.toolGuard == nil || args == nil {
		return nil, nil
	}
	if reason, blocked := r.toolGuard.CheckTool(r.workDir, args); blocked {
		logx.Agent(r.agentID).Warnf("tool guard blocked tool=%s: %s", args.ToolName, reason)
		return &tool.BeforeToolResult{
			CustomResult:   tool.PermissionResultFor(args.ToolName, tool.DenyPermission(reason)),
			SkipStateDelta: true,
		}, nil
	}
	return nil, nil
}

// todoSnapshotAfterTool 在 todo_write 成功后读取 invocation 的内存 session
// state（键为 inv.Branch），把清单快照交给 TUI 渲染。不访问会话库。
func (r *runtimeState) todoSnapshotAfterTool(
	ctx context.Context,
	args *tool.AfterToolArgs,
) (*tool.AfterToolResult, error) {
	if args == nil || args.ToolName != functions.TodoWriteToolName || args.Error != nil {
		return nil, nil
	}
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil || inv.Session == nil {
		return nil, nil
	}
	items, err := todo.GetTodos(inv.Session, inv.Branch)
	if err != nil {
		return nil, nil
	}
	r.sink.emitTodo(scopeFromInv(inv), items)
	return nil, nil
}

// mainModelCallbacksWith 构建主 agent 的模型回调。max_tokens 钳制参数是本次装配时的
// 配置快照，直接由闭包捕获：不放进 runtimeState 字段，避免热换模型更新快照时与
// 上一代 agent 的在途 BeforeModel 回调并发读写同一份状态。
func (r *runtimeState) mainModelCallbacksWith(modelConfig config.Model, counter model.TokenCounter) *model.Callbacks {
	clamp := newTokenClampFor(modelConfig, counter)
	workDir := r.workDir
	return model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			var status string
			injectBaseStatus(ctx, workDir, &status)
			injectTodoStatus(ctx, &status)
			injectMemoryStatus(ctx, args.Request.Messages, &status)
			r.appendFlightStatus(ctx, &status)
			injectGoalStatus(ctx, &status)

			// 追加到消息末尾以维持前缀缓存，依赖禁用 system 前置重排
			args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
			trimViewImages(args.Request.Messages, r.viewImageLimit())
			clampMaxTokens(ctx, args.Request, clamp)
			return nil, nil
		},
	).RegisterAfterModel(rejectTruncatedEmptyAfterModel)
}

// rejectTruncatedEmptyAfterModel 拦截因 max_tokens 耗尽（如深度思考占满输出配额）导致的空正文无工具调用响应，
// 将其转为流式错误而非静默放行给 Goal 重试或当成 turn completed。
func rejectTruncatedEmptyAfterModel(
	_ context.Context,
	args *model.AfterModelArgs,
) (*model.AfterModelResult, error) {
	if args == nil || args.Error != nil || args.Response == nil || args.Response.Error != nil {
		return nil, nil
	}
	resp := args.Response
	if resp.IsPartial || !resp.Done || resp.IsToolCallResponse() || len(resp.Choices) == 0 {
		return nil, nil
	}
	truncated := false
	for _, ch := range resp.Choices {
		if strings.TrimSpace(ch.Message.Content) != "" || len(ch.Message.ContentParts) > 0 || len(ch.Message.ToolCalls) > 0 {
			return nil, nil
		}
		if ch.FinishReason != nil {
			reason := strings.ToLower(strings.TrimSpace(*ch.FinishReason))
			if reason == "length" || reason == "max_tokens" {
				truncated = true
			}
		}
	}
	if !truncated {
		return nil, nil
	}
	if resp.Usage != nil && resp.Usage.CompletionTokens > 0 {
		return nil, fmt.Errorf(
			"model output truncated by max_tokens before producing content or tool calls (completion_tokens=%d, prompt_tokens=%d)",
			resp.Usage.CompletionTokens,
			resp.Usage.PromptTokens,
		)
	}
	return nil, errors.New("model output truncated by max_tokens before producing content or tool calls")
}

// workerCallbacksWith 构建 Worker 的全量框架回调：注入基础状态栏、max_tokens 钳制与 ToolGuard（若已配置）。
func (r *runtimeState) workerCallbacksWith(modelConfig config.Model, counter model.TokenCounter) []llmagent.Option {
	clamp := newTokenClampFor(modelConfig, counter)
	workDir := r.workDir
	opts := []llmagent.Option{
		llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
			func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				// 标记 Worker 子会话以便 /resume 在 ListSessions 中剔除
				if inv, ok := agent.InvocationFromContext(ctx); ok {
					r.tagInvocationWorker(ctx, inv)
				}

				var status string
				injectBaseStatus(ctx, workDir, &status)

				args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
				clampMaxTokens(ctx, args.Request, clamp)
				return nil, nil
			},
		).RegisterAfterModel(rejectTruncatedEmptyAfterModel)),
	}
	if r.toolGuard != nil {
		opts = append(opts, llmagent.WithToolCallbacks(
			tool.NewCallbacks().RegisterBeforeTool(r.toolGuardBeforeTool),
		))
	}
	return opts
}

func scopeFromInv(inv *agent.Invocation) EventScope {
	if inv == nil {
		return EventScope{}
	}
	var scope EventScope
	scope.RequestID = inv.RunOptions.RequestID
	if inv.Session != nil {
		scope.UserID = inv.Session.UserID
		scope.SessionID = inv.Session.ID
	}
	return scope
}

// appendFlightStatus 将当前会话的在途及近期结束的后台任务摘要追加到状态栏。
func (r *runtimeState) appendFlightStatus(ctx context.Context, status *string) {
	if r.tasks == nil {
		return
	}
	r.tasks.AppendFlightStatus(ctx, status)
}
