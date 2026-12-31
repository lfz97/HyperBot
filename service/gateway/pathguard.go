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
		Label:    layout.GatewayConfigFile,
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.GatewayConfig()) },
		Deny:     guard.OpMutate,
		Owner:    "human-managed (models, API keys, observability)",
		Guidance: "direct the user to /model or manual editing",
	},
	{
		Label:    layout.MCPConfigFile,
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.MCPConfig()) },
		Deny:     guard.OpMutate,
		Owner:    "managed via host tools",
		Guidance: fmt.Sprintf("use %s or %s instead", MCPUpsertToolName, MCPRemoveToolName),
	},
	{
		Label:    layout.AdaptersConfigFile,
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.AdaptersConfig()) },
		Deny:     guard.OpMutate,
		Owner:    "human-managed (HTTP/IM adapters and credentials)",
		Guidance: "direct the user to /im or manual editing",
	},
	{
		Label:    layout.AdaptersFolder + "/",
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.AdaptersDir()) },
		Deny:     guard.OpAll,
		Owner:    "managed by host adapters (scheduler, IM, HTTP)",
		Guidance: fmt.Sprintf("use %s or %s for scheduled tasks", api.ScheduleUpsertToolName, api.ScheduleDeleteToolName),
	},
	{
		Label:   layout.RunFolder + "/",
		Resolve: func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.RunDir()) },
		Deny:    guard.OpAll,
		Owner:   "managed by the host runtime and TUI client (daemon discovery token, client state)",
	},
	{
		Label:    layout.StateFolder + "/",
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.StateDir()) },
		Deny:     guard.OpMutate,
		Owner:    "managed by the host runtime (IM reply bindings)",
		Guidance: fmt.Sprintf("use %s or %s for scheduled tasks", api.ScheduleUpsertToolName, api.ScheduleDeleteToolName),
	},
	{
		Label:    layout.AgentsFolder + "/",
		Resolve:  func(h layout.Home, _ layout.Agent) []string { return nonEmpty(h.AgentsDir()) },
		Except:   func(_ layout.Home, a layout.Agent) []string { return nonEmpty(a.Dir()) },
		Deny:     guard.OpMutate,
		Owner:    "isolated per agent (other agent directories are protected)",
		Guidance: fmt.Sprintf("use %s or %s to manage agents, or only edit files inside your own agent directory", GatewayAddAgentToolName, GatewayUpdateAgentToolName),
	},
	{
		Label:    layout.AgentConfigFile,
		Resolve:  func(_ layout.Home, a layout.Agent) []string { return nonEmpty(a.Config()) },
		Deny:     guard.OpMutate,
		Owner:    "managed via host tools",
		Guidance: fmt.Sprintf("use %s instead", GatewayUpdateAgentToolName),
	},
	{
		Label:   layout.SessionDBFile,
		Resolve: func(_ layout.Home, a layout.Agent) []string { return a.SessionDBFiles() },
		Deny:    guard.OpMutate,
		Owner:   "managed by the HyperBot runtime",
	},
	{
		Label:   layout.MemoryDBFile,
		Resolve: func(_ layout.Home, a layout.Agent) []string { return a.MemoryDBFiles() },
		Deny:    guard.OpMutate,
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

// buildAgentPathGuard 为单个 Agent 封装默认的写/删保护规则（只拦写删、不拦读）。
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
