package guard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestToolPathClaimsCoverAllBuiltinFileToolsAndSchema(t *testing.T) {
	var all []tool.Tool
	all = append(all, functions.GetFileOperationsTools()...)
	all = append(all, functions.GetFileSystemTools()...)
	all = append(all, functions.GetViewImageTools()...)

	for _, tl := range all {
		decl := tl.Declaration()
		if decl == nil {
			t.Fatalf("tool %T has nil declaration", tl)
		}
		fields, ok := toolPathClaims[decl.Name]
		if !ok {
			t.Errorf("tool %q is missing from toolPathClaims", decl.Name)
			continue
		}
		if decl.InputSchema == nil {
			t.Errorf("tool %q has nil InputSchema", decl.Name)
			continue
		}
		for _, f := range fields {
			if _, exists := decl.InputSchema.Properties[f.jsonKey]; !exists {
				t.Errorf("tool %q claims jsonKey %q which does not exist in InputSchema.Properties (%v)",
					decl.Name, f.jsonKey, decl.InputSchema.Properties)
			}
		}
	}
}

func TestNewPathGuardIgnoresEmptyAndZeroDenyRules(t *testing.T) {
	if g := NewPathGuard(); g != nil {
		t.Fatalf("NewPathGuard() = %v, want nil", g)
	}
	if g := NewPathGuard(
		PathRule{Path: "   ", Deny: OpAll},
		PathRule{Path: "/tmp/x", Deny: 0},
	); g != nil {
		t.Fatalf("NewPathGuard(invalid) = %v, want nil", g)
	}

	var nilGuard *PathGuard
	if reason, blocked := nilGuard.Check("/ws", "/cfg/gateway.json", OpWrite); blocked || reason != "" {
		t.Fatalf("nil guard Check = (%q, %v), want (\"\", false)", reason, blocked)
	}
	if reason, blocked := nilGuard.CheckTool("/ws", &tool.BeforeToolArgs{
		ToolName:  functions.WriteFileToolName,
		Arguments: []byte(`{"Path":"/cfg/gateway.json"}`),
	}); blocked || reason != "" {
		t.Fatalf("nil guard CheckTool = (%q, %v), want (\"\", false)", reason, blocked)
	}
}

func TestPathGuardCheckAndCheckTool(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	cfgDir := filepath.Join(root, "cfg")
	stateDir := filepath.Join(cfgDir, "state")
	state2Dir := filepath.Join(cfgDir, "state2")
	secretFile := filepath.Join(cfgDir, "secret.json")
	gatewayFile := filepath.Join(cfgDir, "gateway.json")
	gatewayBak := filepath.Join(cfgDir, "gateway.json.bak")
	skillsDir := filepath.Join(cfgDir, "skills")

	for _, dir := range []string{ws, stateDir, state2Dir, skillsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		gatewayFile,
		gatewayBak,
		secretFile,
		filepath.Join(stateDir, "schedules.json"),
		filepath.Join(state2Dir, "file.json"),
		filepath.Join(ws, "app.go"),
	} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Symlink to protected file and symlinked parent directory (macOS /var -> /private/var pattern).
	linkToGateway := filepath.Join(ws, "link_gateway.json")
	if err := os.Symlink(gatewayFile, linkToGateway); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	cfgAlias := filepath.Join(root, "cfg_alias")
	if err := os.Symlink(cfgDir, cfgAlias); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	g := NewPathGuard(
		PathRule{Path: gatewayFile, Deny: OpMutate, Reason: "use /model"},
		PathRule{Path: stateDir, Deny: OpMutate, Reason: "use schedule_*"},
		PathRule{Path: secretFile, Deny: OpAll, Reason: "secret file blocked"},
	)

	cases := []struct {
		name        string
		workDir     string
		toolName    string
		args        string
		wantBlocked bool
		wantSubstr  string
	}{
		{
			name:        "write exact file abs",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(gatewayFile) + `}`,
			wantBlocked: true,
			wantSubstr:  "use /model",
		},
		{
			name:        "write exact file via relative traversal",
			workDir:     ws,
			toolName:    functions.EditFileToolName,
			args:        `{"Path":"../cfg/gateway.json"}`,
			wantBlocked: true,
			wantSubstr:  "Do not attempt to bypass",
		},
		{
			name:        "case-insensitive JSON key bypass blocked",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"path":` + quote(gatewayFile) + `}`,
			wantBlocked: true,
			wantSubstr:  "use /model",
		},
		{
			name:        "write nested existing file under protected dir",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(filepath.Join(stateDir, "schedules.json")) + `}`,
			wantBlocked: true,
			wantSubstr:  "use schedule_*",
		},
		{
			name:        "write nested non-existing file under protected dir",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(filepath.Join(stateDir, "new", "file.json")) + `}`,
			wantBlocked: true,
			wantSubstr:  "use schedule_*",
		},
		{
			name:        "make_dir inside protected dir",
			workDir:     ws,
			toolName:    functions.MakeDirToolName,
			args:        `{"Path":` + quote(filepath.Join(stateDir, "sub")) + `}`,
			wantBlocked: true,
		},
		{
			name:        "similar prefix dir allowed",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(filepath.Join(state2Dir, "file.json")) + `}`,
			wantBlocked: false,
		},
		{
			name:        "similar prefix file allowed",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(gatewayBak) + `}`,
			wantBlocked: false,
		},
		{
			name:        "symlink to protected file blocked",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(linkToGateway) + `}`,
			wantBlocked: true,
			wantSubstr:  "use /model",
		},
		{
			name:        "symlinked parent dir blocked for existing file",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(filepath.Join(cfgAlias, "gateway.json")) + `}`,
			wantBlocked: true,
			wantSubstr:  "use /model",
		},
		{
			name:        "symlinked parent dir blocked for non-existing file",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":` + quote(filepath.Join(cfgAlias, "state", "future.json")) + `}`,
			wantBlocked: true,
			wantSubstr:  "use schedule_*",
		},
		{
			name:        "read OpMutate file allowed",
			workDir:     ws,
			toolName:    functions.ReadFileToolName,
			args:        `{"Path":` + quote(gatewayFile) + `}`,
			wantBlocked: false,
		},
		{
			name:        "grep OpMutate file allowed",
			workDir:     ws,
			toolName:    functions.GrepToolName,
			args:        `{"Path":` + quote(gatewayFile) + `,"Regex":"key"}`,
			wantBlocked: false,
		},
		{
			name:        "list_dir OpMutate dir allowed",
			workDir:     ws,
			toolName:    functions.ListDirToolName,
			args:        `{"Path":` + quote(stateDir) + `}`,
			wantBlocked: false,
		},
		{
			name:        "file_stat OpMutate file allowed",
			workDir:     ws,
			toolName:    functions.FileStatToolName,
			args:        `{"Path":` + quote(gatewayFile) + `}`,
			wantBlocked: false,
		},
		{
			name:        "diff_files OpMutate file allowed",
			workDir:     ws,
			toolName:    functions.DiffFilesToolName,
			args:        `{"PathA":` + quote(gatewayFile) + `,"PathB":` + quote(gatewayBak) + `}`,
			wantBlocked: false,
		},
		{
			name:        "glob OpMutate dir allowed",
			workDir:     ws,
			toolName:    functions.GlobToolName,
			args:        `{"Root":` + quote(stateDir) + `,"Regex":".*"}`,
			wantBlocked: false,
		},
		{
			name:        "view_image OpMutate file allowed",
			workDir:     ws,
			toolName:    functions.ViewImageToolName,
			args:        `{"Path":` + quote(gatewayFile) + `}`,
			wantBlocked: false,
		},
		{
			name:        "copy_path from OpMutate src to ws allowed",
			workDir:     ws,
			toolName:    functions.CopyPathToolName,
			args:        `{"Src":` + quote(gatewayFile) + `,"Dst":"copy.json"}`,
			wantBlocked: false,
		},
		{
			name:        "copy_path to OpMutate dst blocked",
			workDir:     ws,
			toolName:    functions.CopyPathToolName,
			args:        `{"Src":"app.go","Dst":` + quote(gatewayFile) + `}`,
			wantBlocked: true,
		},
		{
			name:        "move_path from OpMutate src blocked",
			workDir:     ws,
			toolName:    functions.MovePathToolName,
			args:        `{"OldPath":` + quote(gatewayFile) + `,"NewPath":"moved.json"}`,
			wantBlocked: true,
		},
		{
			name:        "move_path to OpMutate dst blocked",
			workDir:     ws,
			toolName:    functions.MovePathToolName,
			args:        `{"OldPath":"app.go","NewPath":` + quote(gatewayFile) + `}`,
			wantBlocked: true,
		},
		{
			name:        "read OpAll file blocked",
			workDir:     ws,
			toolName:    functions.ReadFileToolName,
			args:        `{"Path":` + quote(secretFile) + `}`,
			wantBlocked: true,
			wantSubstr:  "secret file blocked",
		},
		{
			name:        "copy_path from OpAll src blocked",
			workDir:     ws,
			toolName:    functions.CopyPathToolName,
			args:        `{"Src":` + quote(secretFile) + `,"Dst":"leaked.json"}`,
			wantBlocked: true,
		},
		{
			name:        "glob default root inside OpAll blocked",
			workDir:     cfgDir,
			toolName:    functions.GlobToolName,
			args:        `{"Regex":".*"}`,
			wantBlocked: false, // secretFile is child, not ancestor; glob OpRead only checks target inside rule
		},
		{
			name:        "delete_file ancestor dir blocked",
			workDir:     ws,
			toolName:    functions.DeleteFileToolName,
			args:        `{"Path":` + quote(cfgDir) + `}`,
			wantBlocked: true,
			wantSubstr:  "contains protected path",
		},
		{
			name:        "move_path ancestor dir blocked",
			workDir:     ws,
			toolName:    functions.MovePathToolName,
			args:        `{"OldPath":` + quote(cfgDir) + `,"NewPath":` + quote(filepath.Join(ws, "stolen")) + `}`,
			wantBlocked: true,
			wantSubstr:  "contains protected path",
		},
		{
			name:        "delete_file sibling subdir allowed",
			workDir:     ws,
			toolName:    functions.DeleteFileToolName,
			args:        `{"Path":` + quote(skillsDir) + `}`,
			wantBlocked: false,
		},
		{
			name:        "unclaimed tool allowed",
			workDir:     ws,
			toolName:    "command_run",
			args:        `{"Process":"echo","Args":["hi"]}`,
			wantBlocked: false,
		},
		{
			name:        "malformed JSON allowed through",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":`,
			wantBlocked: false,
		},
		{
			name:        "blank path allowed through",
			workDir:     ws,
			toolName:    functions.WriteFileToolName,
			args:        `{"Path":"   "}`,
			wantBlocked: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, blocked := g.CheckTool(tc.workDir, &tool.BeforeToolArgs{
				ToolName:  tc.toolName,
				Arguments: []byte(tc.args),
			})
			if blocked != tc.wantBlocked {
				t.Fatalf("blocked = %v (reason=%q), want %v", blocked, reason, tc.wantBlocked)
			}
			if tc.wantBlocked && tc.wantSubstr != "" && !strings.Contains(reason, tc.wantSubstr) {
				t.Fatalf("reason = %q, want substring %q", reason, tc.wantSubstr)
			}
		})
	}

	// Verify glob default Root="." triggers when workDir itself is inside an OpAll rule.
	dirAllGuard := NewPathGuard(PathRule{Path: cfgDir, Deny: OpAll, Reason: "no access"})
	if reason, blocked := dirAllGuard.CheckTool(cfgDir, &tool.BeforeToolArgs{
		ToolName:  functions.GlobToolName,
		Arguments: []byte(`{"Regex":".*"}`),
	}); !blocked || !strings.Contains(reason, "no access") {
		t.Fatalf("glob with default Root='.' in OpAll dir = (%q, %v), want blocked", reason, blocked)
	}
}

func quote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestPathGuardExceptAndSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	agentsDir := filepath.Join(homeDir, "agents")
	mainDir := filepath.Join(agentsDir, "main")
	opsDir := filepath.Join(agentsDir, "ops")
	mainCfg := filepath.Join(mainDir, "agent.json")
	mainSoul := filepath.Join(mainDir, "SOUL.md")
	opsSoul := filepath.Join(opsDir, "SOUL.md")
	for _, dir := range []string{mainDir, opsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{mainCfg, mainSoul, opsSoul} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	parentRule := PathRule{Path: agentsDir, Except: []string{mainDir}, Deny: OpMutate, Reason: "agents isolated"}
	childRule := PathRule{Path: mainCfg, Deny: OpMutate, Reason: "agent.json protected"}

	// Both rule orders must behave identically.
	for _, tc := range []struct {
		name  string
		rules []PathRule
	}{
		{"parent-then-child", []PathRule{parentRule, childRule}},
		{"child-then-parent", []PathRule{childRule, parentRule}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewPathGuard(tc.rules...)
			// Editable file inside Except allowed for write/delete.
			for _, op := range []PathOp{OpWrite, OpDelete, OpRead} {
				if reason, blocked := g.Check(root, mainSoul, op); blocked {
					t.Errorf("op %d on %s blocked unexpectedly: %s", op, mainSoul, reason)
				}
			}
			// Child deny rule inside Except still blocks write/delete, allows read.
			for _, op := range []PathOp{OpWrite, OpDelete} {
				if reason, blocked := g.Check(root, mainCfg, op); !blocked || !strings.Contains(reason, "agent.json protected") {
					t.Errorf("op %d on %s = (%q, %v), want child deny", op, mainCfg, reason, blocked)
				}
			}
			if reason, blocked := g.Check(root, mainCfg, OpRead); blocked {
				t.Errorf("read on %s blocked unexpectedly: %s", mainCfg, reason)
			}
			// Sibling agent dir remains protected by parent rule for write/delete, readable.
			for _, target := range []string{opsSoul, filepath.Join(agentsDir, "new-agent", "agent.json")} {
				for _, op := range []PathOp{OpWrite, OpDelete} {
					if reason, blocked := g.Check(root, target, op); !blocked || !strings.Contains(reason, "agents isolated") {
						t.Errorf("op %d on %s = (%q, %v), want parent deny", op, target, reason, blocked)
					}
				}
				if reason, blocked := g.Check(root, target, OpRead); blocked {
					t.Errorf("read on %s blocked unexpectedly: %s", target, reason)
				}
			}
			// Writing directly to agents/ root hits parent deny; reading stays allowed.
			if reason, blocked := g.Check(root, agentsDir, OpWrite); !blocked || !strings.Contains(reason, "agents isolated") {
				t.Errorf("write on %s = (%q, %v), want parent deny", agentsDir, reason, blocked)
			}
			if reason, blocked := g.Check(root, agentsDir, OpRead); blocked {
				t.Errorf("read on %s blocked unexpectedly: %s", agentsDir, reason)
			}
			// Deleting homeDir, agents/, or mainDir (contains agent.json) must be blocked (whichever rule fires first).
			for _, ancestor := range []string{homeDir, agentsDir, mainDir} {
				if _, blocked := g.Check(root, ancestor, OpDelete); !blocked {
					t.Errorf("delete ancestor %s must be blocked", ancestor)
				}
			}
		})
	}

	// Symlink escape from inside Except to sibling protected dir (direct file & nested non-existent path).
	g := NewPathGuard(parentRule, childRule)
	fileLink := filepath.Join(mainDir, "escape.md")
	dirLink := filepath.Join(mainDir, "ops-link")
	if err := os.Symlink(opsSoul, fileLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(opsDir, dirLink); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	for _, escaped := range []string{fileLink, filepath.Join(dirLink, "sub", "new.md")} {
		for _, op := range []PathOp{OpWrite, OpDelete} {
			if reason, blocked := g.Check(root, escaped, op); !blocked || !strings.Contains(reason, "agents isolated") {
				t.Errorf("symlink escape op %d on %s = (%q, %v), want blocked", op, escaped, reason, blocked)
			}
		}
	}

	// Root alias symlink: logical and real paths inside Except stay allowed; sibling stays blocked.
	aliasHome := filepath.Join(root, "home-alias")
	if err := os.Symlink(homeDir, aliasHome); err != nil {
		t.Fatalf("symlink aliasHome: %v", err)
	}
	aliasMainSoul := filepath.Join(aliasHome, "agents", "main", "SOUL.md")
	aliasOpsSoul := filepath.Join(aliasHome, "agents", "ops", "SOUL.md")
	if reason, blocked := g.Check(root, aliasMainSoul, OpWrite); blocked {
		t.Errorf("write via root alias inside Except %s blocked unexpectedly: %s", aliasMainSoul, reason)
	}
	if _, blocked := g.Check(root, aliasOpsSoul, OpWrite); !blocked {
		t.Errorf("write via root alias to sibling %s must be blocked", aliasOpsSoul)
	}
}
