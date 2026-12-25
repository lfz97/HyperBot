package gateway

import (
	"path/filepath"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/tools/guard"
)

const (
	sessionDBFile = "session.db"
	memoryDBFile  = "memory.db"
)

func (g *Gateway) toolGuard(agentID string) engine.ToolGuard {
	if g.store == nil {
		return nil
	}
	p := resolveAgentPaths(agentID, g.store.Options())
	pg := buildAgentPathGuard(p)
	if pg == nil {
		return nil
	}
	return pg
}

// buildAgentPathGuard 为单个 Agent 封装默认的写/删保护规则（只拦写删、不拦读）。
func buildAgentPathGuard(p agentPaths) *guard.PathGuard {
	var rules []guard.PathRule
	if p.homeDir != "" {
		rules = append(rules,
			guard.PathRule{
				Path:   filepath.Join(p.homeDir, DefaultConfigFile),
				Deny:   guard.OpMutate,
				Reason: DefaultConfigFile + " is human-managed (models, API keys, observability). Direct edits are blocked; direct the user to /model or manual editing.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.homeDir, DefaultMCPFile),
				Deny:   guard.OpMutate,
				Reason: DefaultMCPFile + " is managed via host tools. Direct edits are blocked; use " + MCPUpsertToolName + " or " + MCPRemoveToolName + " instead.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.homeDir, DefaultAdaptersFile),
				Deny:   guard.OpMutate,
				Reason: DefaultAdaptersFile + " is human-managed (HTTP/IM adapters and credentials). Direct edits are blocked; direct the user to /im or manual editing.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.homeDir, DefaultTUIFile),
				Deny:   guard.OpMutate,
				Reason: DefaultTUIFile + " is managed by the TUI client. Direct edits are blocked.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.homeDir, DefaultStateFolder),
				Deny:   guard.OpMutate,
				Reason: DefaultStateFolder + "/ holds host runtime state (schedules, IM reply bindings). Direct edits are blocked; use " + api.ScheduleUpsertToolName + " or " + api.ScheduleDeleteToolName + " for scheduled tasks.",
			},
		)
	}
	if p.dataDir != "" {
		const (
			sessionDBReason = sessionDBFile + " is managed by the HyperBot runtime. Direct modification or deletion is blocked."
			memoryDBReason  = memoryDBFile + " is managed by the HyperBot runtime. Direct modification or deletion is blocked."
		)
		rules = append(rules,
			guard.PathRule{
				Path:   filepath.Join(p.dataDir, DefaultAgentFile),
				Deny:   guard.OpMutate,
				Reason: DefaultAgentFile + " is managed via host tools. Direct edits are blocked; use " + GatewayUpdateAgentToolName + " instead.",
			},
			guard.PathRule{Path: filepath.Join(p.dataDir, sessionDBFile), Deny: guard.OpMutate, Reason: sessionDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, sessionDBFile+"-wal"), Deny: guard.OpMutate, Reason: sessionDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, sessionDBFile+"-shm"), Deny: guard.OpMutate, Reason: sessionDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, memoryDBFile), Deny: guard.OpMutate, Reason: memoryDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, memoryDBFile+"-wal"), Deny: guard.OpMutate, Reason: memoryDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, memoryDBFile+"-shm"), Deny: guard.OpMutate, Reason: memoryDBReason},
		)
	}
	return guard.NewPathGuard(rules...)
}
