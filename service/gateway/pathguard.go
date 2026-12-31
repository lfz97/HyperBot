package gateway

import (
	"fmt"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/tools/guard"
	"HyperBot/service/layout"
)

type protectedPathSpec struct {
	Label    string
	Resolve  func(h layout.Home, a layout.Agent) []string
	Except   func(h layout.Home, a layout.Agent) []string
	Deny     guard.PathOp
	Owner    string
	Guidance string
}

func (s protectedPathSpec) reason() string {
	action := "Direct modification or deletion is blocked"
	if s.Deny == guard.OpAll {
		action = "Direct reading, modification, or deletion is blocked"
	}
	base := fmt.Sprintf("%s is %s. %s", s.Label, s.Owner, action)
	if s.Guidance == "" {
		return base + "."
	}
	return base + "; " + s.Guidance + "."
}

func nonEmpty(path string) []string {
	if path == "" {
		return nil
	}
	return []string{path}
}

var defaultProtectedPaths = []protectedPathSpec{
	{
		Label:    layout.GatewayFolder + "/",
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.GatewayDir()) },
		Deny:     guard.OpAll,
		Owner:    "managed by the HyperBot gateway (models, MCP definitions, agents, observability)",
		Guidance: fmt.Sprintf("use %s / %s / %s / %s / %s / %s or direct the user to /model and /agent", GatewayListAgentsToolName, GatewayAddAgentToolName, GatewayUpdateAgentToolName, MCPListToolName, MCPUpsertToolName, MCPRemoveToolName),
	},
	{
		Label:    layout.HTTPFolder + "/",
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.HTTPDir()) },
		Deny:     guard.OpAll,
		Owner:    "managed by the HyperBot HTTP control plane (listen address and Bearer token)",
		Guidance: "direct the user to edit http/config.json manually if needed",
	},
	{
		Label:    layout.AdaptersFolder + "/",
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.AdaptersDir()) },
		Deny:     guard.OpAll,
		Owner:    "managed by host adapters (scheduler, IM)",
		Guidance: fmt.Sprintf("use %s or %s for scheduled tasks, or direct the user to /im", api.ScheduleUpsertToolName, api.ScheduleDeleteToolName),
	},
	{
		Label:   layout.RunFolder + "/",
		Resolve: func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.RunDir()) },
		Deny:    guard.OpAll,
		Owner:   "managed by the host runtime and TUI client (daemon discovery token, client state)",
	},
	{
		Label:    layout.AgentsFolder + "/",
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.AgentsDir()) },
		Except:   func(_ layout.Home, a layout.Agent) []string { return nonEmpty(a.Dir()) },
		Deny:     guard.OpAll,
		Owner:    "isolated per agent (other agent directories are protected)",
		Guidance: fmt.Sprintf("use %s or %s to manage agents, or only access files inside your own agent directory", GatewayAddAgentToolName, GatewayUpdateAgentToolName),
	},
	{
		Label:   layout.SessionDBFile,
		Resolve: func(_ layout.Home, a layout.Agent) []string { return a.SessionDBFiles() },
		Deny:    guard.OpAll,
		Owner:   "managed by the HyperBot runtime",
	},
	{
		Label:   layout.MemoryDBFile,
		Resolve: func(_ layout.Home, a layout.Agent) []string { return a.MemoryDBFiles() },
		Deny:    guard.OpAll,
		Owner:   "managed by the HyperBot runtime",
	},
}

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

// buildAgentPathGuard 为单个 Agent 封装默认的路径隔离与防读写保护规则。
func buildAgentPathGuard(p agentPaths) *guard.PathGuard {
	var rules []guard.PathRule
	for _, spec := range defaultProtectedPaths {
		paths := spec.Resolve(p.home, p.agent)
		if len(paths) == 0 {
			continue
		}
		var except []string
		if spec.Except != nil {
			except = spec.Except(p.home, p.agent)
		}
		reason := spec.reason()
		for _, target := range paths {
			rules = append(rules, guard.PathRule{
				Path:   target,
				Except: except,
				Deny:   spec.Deny,
				Reason: reason,
			})
		}
	}
	return guard.NewPathGuard(rules...)
}
