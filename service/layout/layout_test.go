package layout

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestHomeAndNestedResolvers(t *testing.T) {
	userHome := filepath.Join(t.TempDir(), "user")
	h := DefaultHome(userHome)
	wantRoot := filepath.Join(userHome, HomeFolder)
	if h.Dir() != wantRoot {
		t.Fatalf("DefaultHome.Dir() = %q, want %q", h.Dir(), wantRoot)
	}

	checks := []struct {
		name string
		got  string
		want string
	}{
		{"GatewayConfig", h.GatewayConfig(), filepath.Join(wantRoot, GatewayConfigFile)},
		{"MCPConfig", h.MCPConfig(), filepath.Join(wantRoot, MCPConfigFile)},
		{"AdaptersConfig", h.AdaptersConfig(), filepath.Join(wantRoot, AdaptersConfigFile)},
		{"GatewayDir", h.GatewayDir(), filepath.Join(wantRoot, GatewayFolder)},
		{"GatewayDB", h.GatewayDB(), filepath.Join(wantRoot, GatewayFolder, GatewayDBFile)},
		{"AdaptersDir", h.AdaptersDir(), filepath.Join(wantRoot, AdaptersFolder)},
		{"HTTPAdapterDir", h.HTTPAdapterDir(), filepath.Join(wantRoot, AdaptersFolder, HTTPAdapterFolder)},
		{"HTTPConfig", h.HTTPConfig(), filepath.Join(wantRoot, AdaptersFolder, HTTPAdapterFolder, HTTPConfigFile)},
		{"IMAdapterDir", h.IMAdapterDir(), filepath.Join(wantRoot, AdaptersFolder, IMAdapterFolder)},
		{"IMDB", h.IMDB(), filepath.Join(wantRoot, AdaptersFolder, IMAdapterFolder, IMDBFile)},
		{"SchedulerAdapterDir", h.SchedulerAdapterDir(), filepath.Join(wantRoot, AdaptersFolder, SchedulerAdapterFolder)},
		{"SchedulerDB", h.SchedulerDB(), filepath.Join(wantRoot, AdaptersFolder, SchedulerAdapterFolder, SchedulerDBFile)},
		{"RunDir", h.RunDir(), filepath.Join(wantRoot, RunFolder)},
		{"DaemonState", h.DaemonState(), filepath.Join(wantRoot, RunFolder, DaemonStateFile)},
		{"TUIConfig", h.TUIConfig(), filepath.Join(wantRoot, RunFolder, TUIConfigFile)},
		{"StateDir", h.StateDir(), filepath.Join(wantRoot, StateFolder)},
		{"IMBindings", h.IMBindings(), filepath.Join(wantRoot, StateFolder, IMBindingsFile)},
		{"CacheDir", h.CacheDir(), filepath.Join(wantRoot, CacheFolder)},
		{"ToolOutputsDir", h.ToolOutputsDir(), filepath.Join(wantRoot, CacheFolder, ToolOutputsFolder)},
		{"IMInboxDir", h.IMInboxDir(), filepath.Join(wantRoot, CacheFolder, IMInboxFolder)},
		{"LogsDir", h.LogsDir(), filepath.Join(wantRoot, LogsFolder)},
		{"AgentsDir", h.AgentsDir(), filepath.Join(wantRoot, AgentsFolder)},
		{"Join", h.Join("a", "b"), filepath.Join(wantRoot, "a", "b")},
	}
	for _, tc := range checks {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}

	ag := h.Agent(" ops ")
	wantAgent := filepath.Join(wantRoot, AgentsFolder, "ops")
	agentChecks := []struct {
		name string
		got  string
		want string
	}{
		{"Agent.Dir", ag.Dir(), wantAgent},
		{"Agent.Config", ag.Config(), filepath.Join(wantAgent, AgentConfigFile)},
		{"Agent.SkillsDir", ag.SkillsDir(), filepath.Join(wantAgent, SkillsFolder)},
		{"Agent.Soul", ag.Soul(), filepath.Join(wantAgent, SoulFile)},
		{"Agent.AgentsRules", ag.AgentsRules(), filepath.Join(wantAgent, AgentsRulesFile)},
		{"Agent.UserProfile", ag.UserProfile(), filepath.Join(wantAgent, UserProfileFile)},
		{"Agent.WorkerRules", ag.WorkerRules(), filepath.Join(wantAgent, WorkerRulesFile)},
		{"Agent.SessionDB", ag.SessionDB(), filepath.Join(wantAgent, SessionDBFile)},
		{"Agent.SessionDBWAL", ag.SessionDBWAL(), filepath.Join(wantAgent, SessionDBWALFile)},
		{"Agent.SessionDBSHM", ag.SessionDBSHM(), filepath.Join(wantAgent, SessionDBSHMFile)},
		{"Agent.MemoryDB", ag.MemoryDB(), filepath.Join(wantAgent, MemoryDBFile)},
		{"Agent.MemoryDBWAL", ag.MemoryDBWAL(), filepath.Join(wantAgent, MemoryDBWALFile)},
		{"Agent.MemoryDBSHM", ag.MemoryDBSHM(), filepath.Join(wantAgent, MemoryDBSHMFile)},
		{"Agent.Join", ag.Join("extra"), filepath.Join(wantAgent, "extra")},
	}
	for _, tc := range agentChecks {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}

	wantSess := []string{
		filepath.Join(wantAgent, SessionDBFile),
		filepath.Join(wantAgent, SessionDBWALFile),
		filepath.Join(wantAgent, SessionDBSHMFile),
	}
	if got := ag.SessionDBFiles(); !slices.Equal(got, wantSess) {
		t.Errorf("Agent.SessionDBFiles() = %v, want %v", got, wantSess)
	}
	wantMem := []string{
		filepath.Join(wantAgent, MemoryDBFile),
		filepath.Join(wantAgent, MemoryDBWALFile),
		filepath.Join(wantAgent, MemoryDBSHMFile),
	}
	if got := ag.MemoryDBFiles(); !slices.Equal(got, wantMem) {
		t.Errorf("Agent.MemoryDBFiles() = %v, want %v", got, wantMem)
	}

	logs := h.Logs()
	wantLogs := filepath.Join(wantRoot, LogsFolder)
	logChecks := []struct {
		name string
		got  string
		want string
	}{
		{"Logs.Dir", logs.Dir(), wantLogs},
		{"Logs.Daemon", logs.Daemon(), filepath.Join(wantLogs, DaemonLogFile)},
		{"Logs.Adapter", logs.Adapter(), filepath.Join(wantLogs, AdapterLogFile)},
		{"Logs.TUI", logs.TUI(), filepath.Join(wantLogs, TUILogFile)},
		{"Logs.AgentsDir", logs.AgentsDir(), filepath.Join(wantLogs, LogAgentsDir)},
		{"Logs.Agent", logs.Agent(" main "), filepath.Join(wantLogs, LogAgentsDir, "main.log")},
	}
	for _, tc := range logChecks {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestEmptyRootsAndBlankIdentifiers(t *testing.T) {
	if h := DefaultHome("  "); h.Dir() != "" {
		t.Fatalf("DefaultHome(blank) = %q, want empty", h.Dir())
	}
	h := NewHome("  ")
	for name, got := range map[string]string{
		"Dir":                 h.Dir(),
		"Join":                h.Join("x"),
		"GatewayConfig":       h.GatewayConfig(),
		"MCPConfig":           h.MCPConfig(),
		"AdaptersConfig":      h.AdaptersConfig(),
		"GatewayDir":          h.GatewayDir(),
		"GatewayDB":           h.GatewayDB(),
		"AdaptersDir":         h.AdaptersDir(),
		"HTTPAdapterDir":      h.HTTPAdapterDir(),
		"HTTPConfig":          h.HTTPConfig(),
		"IMAdapterDir":        h.IMAdapterDir(),
		"IMDB":                h.IMDB(),
		"SchedulerAdapterDir": h.SchedulerAdapterDir(),
		"SchedulerDB":         h.SchedulerDB(),
		"RunDir":              h.RunDir(),
		"DaemonState":         h.DaemonState(),
		"TUIConfig":           h.TUIConfig(),
		"StateDir":            h.StateDir(),
		"IMBindings":          h.IMBindings(),
		"CacheDir":            h.CacheDir(),
		"ToolOutputsDir":      h.ToolOutputsDir(),
		"IMInboxDir":          h.IMInboxDir(),
		"LogsDir":             h.LogsDir(),
		"AgentsDir":           h.AgentsDir(),
		"Agent":               h.Agent("main").Dir(),
		"Logs":                h.Logs().Daemon(),
	} {
		if got != "" {
			t.Errorf("empty Home.%s() = %q, want empty", name, got)
		}
	}

	nonEmpty := NewHome(filepath.Join(t.TempDir(), HomeFolder))
	if ag := nonEmpty.Agent("   "); ag.Dir() != "" || ag.Config() != "" || ag.SessionDBFiles() != nil || ag.MemoryDBFiles() != nil {
		t.Fatalf("blank agentID returned non-empty Agent: %+v", ag)
	}
	if got := nonEmpty.Logs().Agent("   "); got != "" {
		t.Fatalf("blank log agent name = %q, want empty", got)
	}

	emptyAgent := NewAgentDir("")
	for name, got := range map[string]string{
		"Dir":          emptyAgent.Dir(),
		"Join":         emptyAgent.Join("x"),
		"Config":       emptyAgent.Config(),
		"SkillsDir":    emptyAgent.SkillsDir(),
		"Soul":         emptyAgent.Soul(),
		"AgentsRules":  emptyAgent.AgentsRules(),
		"UserProfile":  emptyAgent.UserProfile(),
		"WorkerRules":  emptyAgent.WorkerRules(),
		"SessionDB":    emptyAgent.SessionDB(),
		"SessionDBWAL": emptyAgent.SessionDBWAL(),
		"SessionDBSHM": emptyAgent.SessionDBSHM(),
		"MemoryDB":     emptyAgent.MemoryDB(),
		"MemoryDBWAL":  emptyAgent.MemoryDBWAL(),
		"MemoryDBSHM":  emptyAgent.MemoryDBSHM(),
	} {
		if got != "" {
			t.Errorf("empty Agent.%s() = %q, want empty", name, got)
		}
	}
	if emptyAgent.SessionDBFiles() != nil || emptyAgent.MemoryDBFiles() != nil {
		t.Fatalf("empty Agent DB file slices must be nil")
	}

	emptyLogs := NewLogsDir(" ")
	if emptyLogs.Dir() != "" || emptyLogs.Daemon() != "" || emptyLogs.Adapter() != "" || emptyLogs.TUI() != "" || emptyLogs.AgentsDir() != "" || emptyLogs.Agent("main") != "" {
		t.Fatalf("empty Logs returned non-empty path: %+v", emptyLogs)
	}
}
