package gateway

import (
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/engine/tools/functions"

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

	blockedWrites := []string{
		filepath.Join(homeDir, DefaultConfigFile),
		filepath.Join(homeDir, DefaultMCPFile),
		filepath.Join(homeDir, DefaultAdaptersFile),
		filepath.Join(homeDir, DefaultTUIFile),
		filepath.Join(homeDir, DefaultStateFolder, "schedules.json"),
		filepath.Join(homeDir, DefaultStateFolder, "im-reply-bindings.json"),
		filepath.Join(paths.dataDir, DefaultAgentFile),
		filepath.Join(paths.dataDir, sessionDBFile),
		filepath.Join(paths.dataDir, sessionDBFile+"-wal"),
		filepath.Join(paths.dataDir, sessionDBFile+"-shm"),
		filepath.Join(paths.dataDir, memoryDBFile),
		filepath.Join(paths.dataDir, memoryDBFile+"-wal"),
		filepath.Join(paths.dataDir, memoryDBFile+"-shm"),
	}
	for _, target := range blockedWrites {
		args := []byte(`{"Path":"` + strings.ReplaceAll(target, `\`, `\\`) + `"}`)
		if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
			ToolName:  functions.WriteFileToolName,
			Arguments: args,
		}); !blocked || reason == "" {
			t.Errorf("write to %s = (%q, %v), want blocked", target, reason, blocked)
		}
		if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
			ToolName:  functions.DeleteFileToolName,
			Arguments: args,
		}); !blocked || reason == "" {
			t.Errorf("delete of %s = (%q, %v), want blocked", target, reason, blocked)
		}
		// Read operations remain allowed.
		for _, readTool := range []string{functions.ReadFileToolName, functions.GrepToolName, functions.ListDirToolName} {
			if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
				ToolName:  readTool,
				Arguments: args,
			}); blocked {
				t.Errorf("%s on %s blocked unexpectedly: %s", readTool, target, reason)
			}
		}
	}

	// Deleting ancestor directories containing protected files must be blocked.
	for _, ancestor := range []string{homeDir, paths.dataDir} {
		args := []byte(`{"Path":"` + strings.ReplaceAll(ancestor, `\`, `\\`) + `"}`)
		if _, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
			ToolName:  functions.DeleteFileToolName,
			Arguments: args,
		}); !blocked {
			t.Errorf("delete of ancestor %s must be blocked", ancestor)
		}
	}

	allowedWrites := []string{
		filepath.Join(ws, "main.go"),
		filepath.Join(paths.dataDir, PersonaSoulFile),
		filepath.Join(paths.dataDir, PersonaAgentsFile),
		filepath.Join(paths.dataDir, PersonaUserFile),
		filepath.Join(paths.dataDir, DefaultSkillsFolder, "demo", "SKILL.md"),
	}
	for _, target := range allowedWrites {
		args := []byte(`{"Path":"` + strings.ReplaceAll(target, `\`, `\\`) + `"}`)
		if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
			ToolName:  functions.WriteFileToolName,
			Arguments: args,
		}); blocked {
			t.Errorf("write to %s blocked unexpectedly: %s", target, reason)
		}
		if reason, blocked := pg.CheckTool(ws, &tool.BeforeToolArgs{
			ToolName:  functions.DeleteFileToolName,
			Arguments: args,
		}); blocked {
			t.Errorf("delete of %s blocked unexpectedly: %s", target, reason)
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
