package gateway

import (
	"context"

	"HyperBot/service/engine"
)

// Engine 定义 Gateway 对纯执行内核的最小消费契约，便于单测注入桩实现。
type Engine interface {
	SetSink(s engine.EngineSink)
	Prepare() (hasConfig bool, notices []engine.Notice, err error)
	ModelFields() map[string]string
	SaveConfig(vals map[string]string) error
	RefreshConfig(ctx context.Context) (engine.RuntimeInfo, error)
	Start() (engine.RuntimeInfo, []engine.Notice, error)
	RunTurn(ctx context.Context, req engine.TurnRequest) engine.TurnOutcome
	Cancel(requestID string) bool
	StartGoal(ctx context.Context, sessionID, objective string) error
	ListSessions(ctx context.Context) ([]engine.SessionMeta, error)
	LoadSession(ctx context.Context, id string) (*engine.SessionSnapshot, error)
	SkillItems() []engine.SkillItem
	StartupInfo() engine.RuntimeInfo
}
