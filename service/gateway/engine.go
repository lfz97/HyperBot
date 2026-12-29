package gateway

import (
	"context"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"

	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Engine 定义 Gateway 对纯执行内核的最小消费契约，便于单测注入桩实现。
type Engine interface {
	SetSink(s engine.EngineSink)
	Start(ctx context.Context, cfg *config.Config) (engine.RuntimeInfo, []engine.Notice, error)
	RunTurn(ctx context.Context, req engine.TurnRequest) engine.TurnOutcome
	Cancel(requestID string) bool
	StartGoal(ctx context.Context, userID, sessionID, objective string) error
	ListSessions(ctx context.Context, userID string) ([]engine.SessionMeta, error)
	LoadSession(ctx context.Context, userID, sessionID string) (*engine.SessionSnapshot, error)
	SkillItems() []engine.SkillItem
	ActiveTaskRuns(ctx context.Context, userID, sessionID string) []engine.TaskRunActive
	ActiveGoal(ctx context.Context, userID, sessionID string) string
	Shutdown()
}

// EngineOptions 携带 Gateway 为单个主 Agent 装配的宿主注入项：
// 宿主工具与纯内存内置技能均对等挂载到全部主 Agent（Worker 不可见）；
// BorrowedTools 为 ToolPool 托管的有状态工具借用句柄（Engine.Shutdown 不关闭它们）。
type EngineOptions struct {
	HostTools     []tool.Tool
	BuiltinSkills skill.Repository
	ToolFilter    tool.FilterFunc
	ToolGuard     engine.ToolGuard
	BorrowedTools toolsets.AgentTools
}

// EngineFactory 按 agentID 与宿主注入项构造独立 Engine 实例。
type EngineFactory func(agentID string, opts EngineOptions) Engine
