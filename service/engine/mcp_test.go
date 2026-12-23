package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func namesOf(ts []tool.ToolSet) []string {
	got := []string{}
	for _, t := range ts {
		got = append(got, t.Name())
	}
	return got
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestStartMountsBorrowedMCPAndLocalExecFromToolPool(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	dataDir := filepath.Join(cfgDir, "agents", "main")
	cwd := filepath.Join(root, "cwd")
	outDir := filepath.Join(root, "output")
	for _, d := range []string{cfgDir, skillsDir, dataDir, cwd, outDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pool := toolsets.NewPool()
	t.Cleanup(pool.Close)

	leased, err := pool.Acquire(1, "main", cwd, outDir, []toolsets.NamedMCP{
		{
			ID: "http1",
			Config: config.MCPServer{
				Enabled:  true,
				Type:     config.MCPTypeStreamableHTTP,
				Endpoint: "http://127.0.0.1:19999/mcp",
			},
		},
		{
			ID: "http_off",
			Config: config.MCPServer{
				Enabled:  false,
				Type:     config.MCPTypeStreamableHTTP,
				Endpoint: "http://127.0.0.1:19998/mcp",
			},
		},
		{
			ID: "stdio1",
			Config: config.MCPServer{
				Enabled: true,
				Type:    config.MCPTypeStdin,
				Command: "definitely-not-invoked-at-flush",
				Args:    []string{"--flag"},
			},
		},
	})
	if err != nil {
		t.Fatalf("pool.Acquire: %v", err)
	}

	cfg := &config.Config{
		AgentID:   "main",
		AgentName: "HyperBot",
		Workspace: cwd,
		DataDir:   dataDir,
		SkillDirs: []string{skillsDir},
		OutputDir: outDir,
		Model: config.Model{
			Model:         "deepseek-chat",
			BaseURL:       "https://api.deepseek.com",
			APIKey:        "sk-test",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 64000,
			MaxTokens:     16384,
		},
	}

	e := New(WithBorrowedTools(leased))
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { e.Shutdown() })

	if got := namesOf(e.runtime.mcpToolsets); !equalStrings(got, []string{"http1", "stdio1"}) {
		t.Fatalf("Start 应挂载 2 个启用的借用 MCP（禁用跳过），实际 %v", got)
	}
	if info := e.StartupInfo(); info.MCP != 2 {
		t.Fatalf("StartupInfo 应包含正确的 mcp 计数 2，实际 %d", info.MCP)
	}

	hasTool := func(tools []tool.Tool, name string) bool {
		for _, tl := range tools {
			if tl != nil && tl.Declaration() != nil && tl.Declaration().Name == name {
				return true
			}
		}
		return false
	}
	if len(e.runtime.builtinToolsets) != 1 || len(e.runtime.workerToolsets) != 1 {
		t.Fatalf("expected 1 main and 1 worker borrowed localexec, got %d/%d", len(e.runtime.builtinToolsets), len(e.runtime.workerToolsets))
	}
	if !hasTool(e.runtime.builtinToolsets[0].Tools(context.Background()), "command_run") ||
		!hasTool(e.runtime.workerToolsets[0].Tools(context.Background()), "command_run") {
		t.Fatal("main and worker must both mount borrowed localexec command_run")
	}
}
