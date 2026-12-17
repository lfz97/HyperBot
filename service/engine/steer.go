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
	if r == nil || p.onBoundary == nil {
		return
	}
	r.AfterToolMessages(func(ctx context.Context, args *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
		if args != nil && args.Invocation != nil {
			p.onBoundary(ctx, args.Invocation)
		}
		return nil, nil
	})
}

// pullAndEnqueueSteer 在工具批次完成边界同步拉取主会话排队用户输入并注入当前 run 的 steer 队列。
func (r *runtimeState) pullAndEnqueueSteer(ctx context.Context, inv *agent.Invocation) {
	if inv == nil || inv.AgentName != r.agentID || inv.RunOptions.RequestID == "" || r.agentRunner == nil || r.agentRunner.Runner == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}

	scope := scopeFromInv(inv)
	items := r.sink.drainSteer(scope)
	if len(items) == 0 {
		return
	}

	parts := make([]string, 0, len(items))
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		r.sink.emitSteerConsumed(scope)
		return
	}

	merged := strings.Join(parts, "\n\n")
	if err := runner.EnqueueUserMessage(r.agentRunner.Runner, inv.RunOptions.RequestID, model.NewUserMessage(merged)); err != nil {
		log.Warnf("pullAndEnqueueSteer failed (reqID=%s): %v", inv.RunOptions.RequestID, err)
		r.sink.restoreSteer(scope)
	}
}
