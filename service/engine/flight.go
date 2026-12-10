package engine

import (
	"context"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const taskRunWaitingNotice = "background Worker running; waiting for completion..."

// AppendFlightStatus 将当前会话的在途及近期结束的后台任务摘要追加到状态栏。
func (e *Engine) AppendFlightStatus(ctx context.Context, status *string) {
	if (*e).tasks == nil {
		return
	}
	(*e).tasks.AppendFlightStatus(ctx, status)
}

func (e *Engine) beforeTaskRunWait(ctx context.Context) error {
	if (*e).tasks == nil {
		return nil
	}
	inv, _ := agent.InvocationFromContext(ctx)
	waited, err := (*e).tasks.BeforeModelWait(ctx, inv)
	if waited || err != nil {
		e.clearTaskRunNotice()
	}
	return err
}

func (e *Engine) appendTaskRunNudge(ctx context.Context, req *model.Request) {
	if (*e).tasks == nil {
		return
	}
	inv, _ := agent.InvocationFromContext(ctx)
	(*e).tasks.AppendPendingNudge(inv, req)
}

func (e *Engine) afterTaskRunGuard(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
	if (*e).tasks == nil {
		return nil, nil
	}
	inv, _ := agent.InvocationFromContext(ctx)
	res, blocked := (*e).tasks.AfterModelGuard(ctx, inv, args)
	if !blocked {
		return nil, nil
	}
	e.discardTrailingDeltas()
	e.setNotice(NoticeWarning, taskRunWaitingNotice)
	return res, nil
}

func (e *Engine) clearTaskRunNotice() {
	e.mu.Lock()
	if e.notice.Kind == NoticeWarning && e.notice.Text == taskRunWaitingNotice {
		e.notice = notice{Kind: NoticeNone, SetAt: time.Now()}
	}
	e.mu.Unlock()
}
