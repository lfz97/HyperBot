package gateway

import (
	"context"
	"fmt"
	"strings"

	"HyperBot/service/api"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type scheduleUpsertToolRequest struct {
	ID          string  `json:"id,omitempty" jsonschema:"description=Existing schedule ID to update. Omit to create a new scheduled task."`
	Name        *string `json:"name,omitempty" jsonschema:"description=Short human-readable task name (required when creating)."`
	Cron        *string `json:"cron,omitempty" jsonschema:"description=Standard 5-field crontab expression (e.g. '0 8 * * 1-5' or '@hourly'). Mutually exclusive with run_at and run_after."`
	Timezone    *string `json:"timezone,omitempty" jsonschema:"description=Optional IANA timezone (e.g. 'Asia/Shanghai'). Defaults to host local timezone."`
	RunAt       *string `json:"run_at,omitempty" jsonschema:"description=One-off fire time in RFC3339 or local 'YYYY-MM-DD HH:MM:SS' format. Mutually exclusive with cron and run_after."`
	RunAfter    *string `json:"run_after,omitempty" jsonschema:"description=One-off relative delay as a Go duration (e.g. '30m', '2h', '1h30m'). Resolved immediately on the server; mutually exclusive with cron and run_at."`
	Command     *string `json:"command,omitempty" jsonschema:"description=Optional shell command run on each tick before waking the agent. If it exits 0 with empty stdout, the run is skipped at 0 token cost; any stdout output or non-zero exit wakes the current conversation with the captured output. Pass empty string to clear."`
	Prompt      *string `json:"prompt,omitempty" jsonschema:"description=Self-contained natural-language instruction delivered to this conversation when triggered (required when command is empty)."`
	Enabled     *bool   `json:"enabled,omitempty" jsonschema:"description=Whether the schedule is active. Defaults to true when creating; set false to pause or true to resume."`
	TimeoutSec  *int    `json:"timeout_sec,omitempty" jsonschema:"description=Optional shell command timeout in seconds (1-300, default 30)."`
	CooldownSec *int    `json:"cooldown_sec,omitempty" jsonschema:"description=Optional minimum seconds between waking the conversation for the same schedule (default 0)."`
}

type scheduleListToolRequest struct{}

type scheduleListToolResult struct {
	AgentID string            `json:"agent_id"`
	Jobs    []api.ScheduleJob `json:"jobs"`
}

type scheduleDeleteToolRequest struct {
	ID string `json:"id" jsonschema:"description=Schedule ID to delete."`
}

func (g *Gateway) scheduleService() api.ScheduleService {
	g.mu.Lock()
	svc := g.schedule
	g.mu.Unlock()
	return svc
}

// SetScheduleService 注入外围定时调度服务（通常在 boot.Serve 组装期调用），供主 Agent 通过宿主工具管理定时任务。
func (g *Gateway) SetScheduleService(svc api.ScheduleService) {
	g.mu.Lock()
	g.schedule = svc
	g.mu.Unlock()
}

func (g *Gateway) scheduleTools(agentID string) []tool.Tool {
	if g.scheduleService() == nil {
		return nil
	}
	return []tool.Tool{
		function.NewFunctionTool(
			func(ctx context.Context, req scheduleUpsertToolRequest) (api.ScheduleJob, error) {
				return g.handleScheduleUpsert(ctx, agentID, req)
			},
			function.WithName(api.ScheduleUpsertToolName),
			function.WithDescription("Create, update, pause, or resume a scheduled task bound to the current conversation. Target user and session are captured automatically from the active invocation context. Use run_after (e.g. '30m') or run_at for one-off reminders, or cron for recurring schedules. For high-frequency monitoring, supply a shell command that prints nothing and exits 0 when healthy (0 token cost) and prints text or exits non-zero only when attention is needed."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, _ scheduleListToolRequest) (scheduleListToolResult, error) {
				svc := g.scheduleService()
				if svc == nil {
					return scheduleListToolResult{}, fmt.Errorf("scheduler service is not configured")
				}
				return scheduleListToolResult{
					AgentID: agentID,
					Jobs:    svc.List(agentID),
				}, nil
			},
			function.WithName(api.ScheduleListToolName),
			function.WithDescription("List all scheduled tasks owned by the current agent, including their IDs, schedules, next_run_at, last_status, and commands/prompts."),
			function.WithConcurrencySafe(true),
		),
		function.NewFunctionTool(
			func(_ context.Context, req scheduleDeleteToolRequest) (map[string]string, error) {
				svc := g.scheduleService()
				if svc == nil {
					return nil, fmt.Errorf("scheduler service is not configured")
				}
				id := strings.TrimSpace(req.ID)
				if err := svc.Delete(agentID, id); err != nil {
					return nil, err
				}
				return map[string]string{
					"status": "deleted",
					"id":     id,
				}, nil
			},
			function.WithName(api.ScheduleDeleteToolName),
			function.WithDescription("Permanently delete a scheduled task owned by the current agent by ID."),
			function.WithConcurrencySafe(false),
		),
	}
}

func (g *Gateway) handleScheduleUpsert(ctx context.Context, agentID string, req scheduleUpsertToolRequest) (api.ScheduleJob, error) {
	svc := g.scheduleService()
	if svc == nil {
		return api.ScheduleJob{}, fmt.Errorf("scheduler service is not configured")
	}

	var target api.SessionKey
	if strings.TrimSpace(req.ID) == "" {
		inv, ok := agent.InvocationFromContext(ctx)
		if !ok || inv == nil || inv.Session == nil {
			return api.ScheduleJob{}, fmt.Errorf("no active session invocation context")
		}
		target = (api.SessionKey{
			AgentID:   agentID,
			UserID:    inv.Session.UserID,
			SessionID: inv.Session.ID,
		}).Normalize()
	}

	return svc.Upsert(api.SchedulePatch{
		ID:          req.ID,
		AgentID:     agentID,
		TargetKey:   target,
		Name:        req.Name,
		Cron:        req.Cron,
		Timezone:    req.Timezone,
		RunAt:       req.RunAt,
		RunAfter:    req.RunAfter,
		Command:     req.Command,
		Prompt:      req.Prompt,
		Enabled:     req.Enabled,
		TimeoutSec:  req.TimeoutSec,
		CooldownSec: req.CooldownSec,
	})
}
