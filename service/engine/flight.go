package engine

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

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

// AppendFlightStatus 将当前会话的在途及近期结束的后台任务摘要追加到状态栏。
func (r *runtimeState) AppendFlightStatus(ctx context.Context, status *string) {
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
		Code:   "taskrun_waiting",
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
