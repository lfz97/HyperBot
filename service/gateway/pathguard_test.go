package gateway

import (
	"path/filepath"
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
