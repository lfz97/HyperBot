package gateway

import (
	"context"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Engine 定义 Gateway 对纯执行内核的最小消费契约，便于单测注入桩实现。
type Engine interface {
	SetSink(s engine.EngineSink)
	Start(ctx context.Context, cfg *config.Config) (engine.RuntimeInfo, []engine.Notice, error)
	ApplyConfig(ctx context.Context, cfg *config.Config) (engine.RuntimeInfo, error)
	RunTurn(ctx context.Context, req engine.TurnRequest) engine.TurnOutcome
	Cancel(requestID string) bool
	StartGoal(ctx context.Context, userID, sessionID, objective string) error
	ListSessions(ctx context.Context, userID string) ([]engine.SessionMeta, error)
	LoadSession(ctx context.Context, userID, sessionID string) (*engine.SessionSnapshot, error)
	SkillItems() []engine.SkillItem
	StartupInfo() engine.RuntimeInfo
	Shutdown()
}

// EngineOptions 携带 Gateway 按管理权限为单个 Agent 装配的宿主注入项：
// 宿主工具与纯内存内置技能均仅挂载到主 agent（Worker 不可见）。
type EngineOptions struct {
	HostTools     []tool.Tool
	BuiltinSkills skill.Repository
}

// EngineFactory 按 agentID 与宿主注入项构造独立 Engine 实例。
type EngineFactory func(agentID string, opts EngineOptions) Engine
