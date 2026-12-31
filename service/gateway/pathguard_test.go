package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestBuildAgentPathGuardDefaults(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, "cfg")
	ws := filepath.Join(root, "ws")
	paths := resolveAgentPaths("main", StoreOptions{
		HomeDir: homeDir,
		WorkDir: ws,
	})
	pg := buildAgentPathGuard(paths)
	if pg == nil {
		t.Fatal("buildAgentPathGuard returned nil")
	}

	home := layout.NewHome(homeDir)
	ag := home.Agent("main")
	ops := home.Agent("ops")
	newAg := home.Agent("new-agent")
	blockedAll := []string{
		home.GatewayDir(),
		home.GatewayDB(),
		home.ObservabilityConfig(),
		home.TUIConfig(),
		home.DaemonState(),
		home.SchedulerDB(),
		home.IMDB(),
		home.HTTPDir(),
		home.HTTPConfig(),
		ag.SessionDB(),
		ag.SessionDBWAL(),
		ag.SessionDBSHM(),
		ag.MemoryDB(),
		ag.MemoryDBWAL(),
		ag.MemoryDBSHM(),
		ops.Dir(),
		ops.Soul(),
		filepath.Join(ops.SkillsDir(), "demo", "SKILL.md"),
		ops.SessionDB(),
		newAg.Dir(),
	}
	for _, target := range blockedAll {
		args := []byte(`{"Path":"` + strings.ReplaceAll(target, `\`, `\\`) + `"}`)
		for _, opTool := range []string{
			functions.ReadFileToolName,
			functions.GrepToolName,
			functions.ListDirToolName,
			functions.WriteFileToolName,
			functions.DeleteFileToolName,
		} {
			if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
				ToolName:  opTool,
				Arguments: args,
			}); !blocked || reason == "" {
				t.Errorf("%s on %s = (%q, %v), want blocked (OpAll)", opTool, target, reason, blocked)
			}
		}
	}

	// Creating a new sibling agent directory via make_dir must be blocked.
	makeDirArgs := []byte(`{"Path":"` + strings.ReplaceAll(newAg.Dir(), `\`, `\\`) + `"}`)
	if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
		ToolName:  functions.MakeDirToolName,
		Arguments: makeDirArgs,
	}); !blocked || reason == "" {
		t.Errorf("make_dir on %s = (%q, %v), want blocked", newAg.Dir(), reason, blocked)
	}

	// Deleting ancestor directories containing protected files must be blocked.
	for _, ancestor := range []string{homeDir, home.AgentsDir(), ag.Dir()} {
		args := []byte(`{"Path":"` + strings.ReplaceAll(ancestor, `\`, `\\`) + `"}`)
		if _, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
			ToolName:  functions.DeleteFileToolName,
			Arguments: args,
		}); !blocked {
			t.Errorf("delete of ancestor %s must be blocked", ancestor)
		}
	}

	// Listing own agent directory stays allowed.
	ownDirArgs := []byte(`{"Path":"` + strings.ReplaceAll(ag.Dir(), `\`, `\\`) + `"}`)
	if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
		ToolName:  functions.ListDirToolName,
		Arguments: ownDirArgs,
	}); blocked {
		t.Errorf("list_dir on own dir %s blocked unexpectedly: %s", ag.Dir(), reason)
	}

	allowedRW := []string{
		filepath.Join(ws, "main.go"),
		ag.Soul(),
		ag.AgentsRules(),
		ag.UserProfile(),
		ag.WorkerRules(),
		filepath.Join(ag.SkillsDir(), "demo", "SKILL.md"),
	}
	for _, target := range allowedRW {
		args := []byte(`{"Path":"` + strings.ReplaceAll(target, `\`, `\\`) + `"}`)
		for _, opTool := range []string{functions.ReadFileToolName, functions.WriteFileToolName, functions.DeleteFileToolName} {
			if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
				ToolName:  opTool,
				Arguments: args,
			}); blocked {
				t.Errorf("%s on %s blocked unexpectedly: %s", opTool, target, reason)
			}
		}
	}
}

func TestBuildAgentPathGuardGlobSkip(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, "cfg")
	ws := filepath.Join(root, "ws")
	home := layout.NewHome(homeDir)
	ag := home.Agent("main")
	ops := home.Agent("ops")

	mustWrite := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	allowedLog := filepath.Join(home.LogsDir(), "daemon.log")
	mustWrite(home.GatewayDB())
	mustWrite(home.IMDB())
	mustWrite(home.DaemonState())
	mustWrite(ops.Soul())
	mustWrite(ag.Soul())
	mustWrite(filepath.Join(ag.SkillsDir(), "demo", "SKILL.md"))
	mustWrite(ag.SessionDB())
	mustWrite(ag.SessionDBWAL())
	mustWrite(ag.MemoryDB())
	mustWrite(allowedLog)

	pg := buildAgentPathGuard(resolveAgentPaths("main", StoreOptions{HomeDir: homeDir, WorkDir: ws}))
	var globTool tool.CallableTool
	for _, tl := range functions.GetFileSystemToolsInDir(ws, functions.WithGlobSkipFunc(func(p string) bool {
		return pg.IsReadBlocked(ws, p)
	})) {
		if tl.Declaration().Name == functions.GlobToolName {
			globTool = tl.(tool.CallableTool)
			break
		}
	}
	if globTool == nil {
		t.Fatal("glob tool not found")
	}

	runGlob := func(searchRoot string) []string {
		t.Helper()
		req, err := json.Marshal(map[string]any{"Regex": ".*", "Root": searchRoot, "Depth": -1})
		if err != nil {
			t.Fatal(err)
		}
		out, err := globTool.Call(context.Background(), req)
		if err != nil {
			t.Fatalf("glob(%s): %v", searchRoot, err)
		}
		resMap := out.(map[string]string)
		var matches []string
		if err := json.Unmarshal([]byte(resMap["Matches"]), &matches); err != nil {
			t.Fatalf("unmarshal Matches: %v", err)
		}
		return matches
	}

	homeMatches := runGlob(homeDir)
	if !slices.Contains(homeMatches, allowedLog) {
		t.Fatalf("glob(home) missing allowed log %q: %v", allowedLog, homeMatches)
	}
	for _, forbidden := range []string{home.GatewayDB(), home.IMDB(), home.DaemonState(), ops.Soul(), ag.SessionDB(), ag.MemoryDB()} {
		if slices.Contains(homeMatches, forbidden) {
			t.Fatalf("glob(home) leaked protected path %q: %v", forbidden, homeMatches)
		}
	}

	ownMatches := runGlob(ag.Dir())
	for _, want := range []string{ag.Soul(), filepath.Join(ag.SkillsDir(), "demo", "SKILL.md")} {
		if !slices.Contains(ownMatches, want) {
			t.Fatalf("glob(ownAgentDir) missing %q: %v", want, ownMatches)
		}
	}
	for _, forbidden := range []string{ag.SessionDB(), ag.SessionDBWAL(), ag.MemoryDB()} {
		if slices.Contains(ownMatches, forbidden) {
			t.Fatalf("glob(ownAgentDir) leaked protected db %q: %v", forbidden, ownMatches)
		}
	}
}

func TestGatewayToolGuardReturnsUntypedNilWhenNoHomeDir(t *testing.T) {
	gwNilStore := &Gateway{}
	if g := gwNilStore.toolGuard("main"); g != nil {
		t.Fatalf("toolGuard with nil store = %#v, want untyped nil", g)
	}
	gwEmptyOpts := &Gateway{store: NewConfigStore(StoreOptions{})}
	if g := gwEmptyOpts.toolGuard("main"); g != nil {
		t.Fatalf("toolGuard with empty homeDir = %#v, want untyped nil", g)
	}
}
