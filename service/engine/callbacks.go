package engine

import (
	"context"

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
	if reason, blocked := r.toolGuard.CheckTool(r.workspace, args); blocked {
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
	workspace := r.workspace
	return model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			// 若上一轮终态回复被 AfterModelGuard 拦截，先在此阻塞到至少一个 Worker 结束再重建状态栏
			if err := r.beforeTaskRunWait(ctx); err != nil {
				return nil, err
			}

			var status string
			injectBaseStatus(ctx, workspace, &status)
			injectTodoStatus(ctx, &status)
			injectMemoryStatus(ctx, args.Request.Messages, &status)
			r.appendFlightStatus(ctx, &status)
			injectGoalStatus(ctx, &status)

			// 追加到消息末尾以维持前缀缓存，依赖禁用 system 前置重排
			args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
			// 唤醒引导放在状态栏之后，保证前文的 injectMemoryStatus 仍基于真实用户输入检索
			r.appendTaskRunNudge(ctx, args.Request)
			trimViewImages(args.Request.Messages, r.viewImageLimit())
			clampMaxTokens(ctx, args.Request, clamp)
			return nil, nil
		},
	// 在仍有在途 Worker 时拦截模型早产终态并保活循环，交由下一轮 BeforeModel 阻塞等待结果
	).RegisterAfterModel(
		func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
			return r.afterTaskRunGuard(ctx, args)
		},
	)
}

// workerCallbacksWith 构建 Worker 的全量框架回调：注入基础状态栏、max_tokens 钳制与 ToolGuard（若已配置）。
func (r *runtimeState) workerCallbacksWith(modelConfig config.Model, counter model.TokenCounter) []llmagent.Option {
	clamp := newTokenClampFor(modelConfig, counter)
	workspace := r.workspace
	opts := []llmagent.Option{
		llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
			func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				// 标记 Worker 子会话以便 /resume 在 ListSessions 中剔除
				if inv, ok := agent.InvocationFromContext(ctx); ok {
					r.tagInvocationWorker(ctx, inv)
				}

				var status string
				injectBaseStatus(ctx, workspace, &status)

				args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
				clampMaxTokens(ctx, args.Request, clamp)
				return nil, nil
			},
		)),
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

// beforeTaskRunWait 在 BeforeModel 状态栏生成前检查并阻塞等待在途后台 Worker（由 AfterModelGuard 置位触发）。
func (r *runtimeState) beforeTaskRunWait(ctx context.Context) error {
	if r.tasks == nil {
		return nil
	}
	inv, _ := agent.InvocationFromContext(ctx)
	waited, err := r.tasks.BeforeModelWait(ctx, inv)
	if waited || err != nil {
		r.clearTaskRunNotice(scopeFromInv(inv))
	}
	return err
}

// appendTaskRunNudge 将阻塞等待结束后生成的非持久化 [TASKRUN] 唤醒消息追加在状态栏之后。
func (r *runtimeState) appendTaskRunNudge(ctx context.Context, req *model.Request) {
	if r.tasks == nil {
		return
	}
	inv, _ := agent.InvocationFromContext(ctx)
	r.tasks.AppendPendingNudge(inv, req)
}

// afterTaskRunGuard 在仍有后台 Worker 运行时拦截早产终态回复，回滚流式尾增量并提示等待中。
func (r *runtimeState) afterTaskRunGuard(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
	if r.tasks == nil {
		return nil, nil
	}
	inv, _ := agent.InvocationFromContext(ctx)
	res, blocked := r.tasks.AfterModelGuard(ctx, inv, args)
	if !blocked {
		return nil, nil
	}
	scope := scopeFromInv(inv)
	r.sink.emitDiscardDeltas(scope)
	r.sink.emitNotice(scope, Notice{
		Kind:   NoticeWarning,
		Source: NoticeSourceTaskRun,
		Code:   NoticeCodeTaskRunWaiting,
	})
	r.pullAndEnqueueSteer(ctx, inv)
	return res, nil
}

// clearTaskRunNotice 仅清除本守卫设置的等待中提示，避免误清其它来源通知。
func (r *runtimeState) clearTaskRunNotice(scope EventScope) {
	r.sink.emitNotice(scope, Notice{
		Kind:   NoticeNone,
		Source: NoticeSourceTaskRun,
	})
}
