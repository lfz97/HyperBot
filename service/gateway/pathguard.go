package gateway

import (
	"path/filepath"

	"HyperBot/service/engine"
	"HyperBot/service/engine/tools/guard"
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
	if p.configDir != "" {
		rules = append(rules,
			guard.PathRule{
				Path:   filepath.Join(p.configDir, DefaultConfigFile),
				Deny:   guard.OpMutate,
				Reason: "gateway.json is human-managed (models, API keys, observability). Direct edits are blocked; direct the user to /model or manual editing.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.configDir, DefaultMCPFile),
				Deny:   guard.OpMutate,
				Reason: "mcp.json is managed via host tools. Direct edits are blocked; use mcp_upsert or mcp_remove instead.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.configDir, DefaultAdaptersFile),
				Deny:   guard.OpMutate,
				Reason: "adapters.json is human-managed (HTTP/IM adapters and credentials). Direct edits are blocked; direct the user to /im or manual editing.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.configDir, DefaultTUIFile),
				Deny:   guard.OpMutate,
				Reason: "tui.json is managed by the TUI client. Direct edits are blocked.",
			},
			guard.PathRule{
				Path:   filepath.Join(p.configDir, DefaultStateFolder),
				Deny:   guard.OpMutate,
				Reason: "state/ holds host runtime state (schedules, IM reply bindings). Direct edits are blocked; use schedule_upsert or schedule_delete for scheduled tasks.",
			},
		)
	}
	if p.dataDir != "" {
		const (
			sessionDBReason = "session.db is managed by the HyperBot runtime. Direct modification or deletion is blocked."
			memoryDBReason  = "memory.db is managed by the HyperBot runtime. Direct modification or deletion is blocked."
		)
		rules = append(rules,
			guard.PathRule{
				Path:   filepath.Join(p.dataDir, DefaultAgentFile),
				Deny:   guard.OpMutate,
				Reason: "agent.json is managed via host tools. Direct edits are blocked; use gateway_update_agent instead.",
			},
			guard.PathRule{Path: filepath.Join(p.dataDir, "session.db"), Deny: guard.OpMutate, Reason: sessionDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, "session.db-wal"), Deny: guard.OpMutate, Reason: sessionDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, "session.db-shm"), Deny: guard.OpMutate, Reason: sessionDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, "memory.db"), Deny: guard.OpMutate, Reason: memoryDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, "memory.db-wal"), Deny: guard.OpMutate, Reason: memoryDBReason},
			guard.PathRule{Path: filepath.Join(p.dataDir, "memory.db-shm"), Deny: guard.OpMutate, Reason: memoryDBReason},
		)
	}
	return guard.NewPathGuard(rules...)
}
