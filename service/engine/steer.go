package engine

import (
	"context"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

const steerQueuedUserMessageExtKey = "trpc_agent.steer.queued_user_message"

func isSteerConsumedEvent(ev *event.Event) bool {
	if ev == nil || ev.Extensions == nil {
		return false
	}
	_, ok := ev.Extensions[steerQueuedUserMessageExtKey]
	return ok
}

type steerPullPlugin struct {
	onBoundary func(ctx context.Context, inv *agent.Invocation)
}

func (p *steerPullPlugin) Name() string {
	return "hyperbot.steer_pull"
}

func (p *steerPullPlugin) Register(r *plugin.Registry) {
	r.AfterToolMessages(func(ctx context.Context, args *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
		if args != nil && args.Invocation != nil {
			p.onBoundary(ctx, args.Invocation)
		}
		return nil, nil
	})
}

// pullAndEnqueueSteer 在工具批次完成边界同步拉取主会话待注入的 Worker 终态事件与排队用户输入，
// 按方案 A 合并为单条 user 消息注入当前 run 的 steer 队列。
func (r *runtimeState) pullAndEnqueueSteer(ctx context.Context, inv *agent.Invocation) {
	if inv == nil || inv.AgentName != r.agentID || inv.RunOptions.RequestID == "" || r.agentRunner == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}

	scope := scopeFromInv(inv)
	userItems := r.sink.drainSteer(scope)
	workerEvents := r.sink.drainWorkerEvents(scope)
	if len(userItems) == 0 && len(workerEvents) == 0 {
		return
	}

	userParts := make([]string, 0, len(userItems))
	for _, s := range userItems {
		if strings.TrimSpace(s) != "" {
			userParts = append(userParts, s)
		}
	}
	if len(userParts) == 0 && len(workerEvents) == 0 {
		r.sink.emitSteerConsumed(scope)
		return
	}

	merged := ComposeSteerPrompt(workerEvents, userParts)
	if merged == "" {
		if len(userItems) > 0 {
			r.sink.emitSteerConsumed(scope)
		}
		if len(workerEvents) > 0 {
			r.sink.emitWorkerEventsConsumed(scope)
		}
		return
	}
	if err := runner.EnqueueUserMessage(r.agentRunner, inv.RunOptions.RequestID, model.NewUserMessage(merged)); err != nil {
		log.WarnfContext(ctx, "pullAndEnqueueSteer failed (req_id=%s): %v", inv.RunOptions.RequestID, err)
		if len(userItems) > 0 {
			r.sink.restoreSteer(scope)
		}
		if len(workerEvents) > 0 {
			r.sink.restoreWorkerEvents(scope)
		}
	}
}
