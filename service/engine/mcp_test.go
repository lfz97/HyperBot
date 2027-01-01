package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func findEngineTool(tools []tool.Tool, name string) tool.Tool {
	for _, tl := range tools {
		if tl != nil && tl.Declaration() != nil && tl.Declaration().Name == name {
			return tl
		}
	}
	return nil
}

func newTestMCPConfig(cwd, dataDir, skillsDir, outDir string, mcps []config.NamedMCP) *config.Config {
	return &config.Config{
		AgentID:   "main",
		AgentName: "HyperBot",
		WorkDir:   cwd,
		DataDir:   dataDir,
		SkillDirs: []string{skillsDir},
		OutputDir: outDir,
		MCPs:      mcps,
		Model: config.Model{
			Model:         "deepseek-chat",
			BaseURL:       "https://api.deepseek.com",
			APIKey:        "sk-test",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 64000,
			MaxTokens:     16384,
		},
	}
}

func TestStartMountsMCPBrokerFromConfigAndLocalExecFromToolPool(t *testing.T) {
	root := t.TempDir()
	cfgDir := layout.DefaultHome(root).Dir()
	skillsDir := layout.NewHome(cfgDir).Agent("main").SkillsDir()
	dataDir := layout.NewHome(cfgDir).Agent("main").Dir()
	cwd := filepath.Join(root, "cwd")
	outDir := filepath.Join(root, "output")
	for _, d := range []string{cfgDir, skillsDir, dataDir, cwd, outDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pool := toolsets.NewPool()
	t.Cleanup(pool.Close)

	leased, err := pool.Acquire(1, "main", cwd, outDir)
	if err != nil {
		t.Fatalf("pool.Acquire: %v", err)
	}

	cfg := newTestMCPConfig(cwd, dataDir, skillsDir, outDir, []config.NamedMCP{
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

	e := New(WithBorrowedTools(leased))
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { e.Shutdown() })

	if !slices.Equal(e.runtime.mcpServers, []string{"http1", "stdio1"}) {
		t.Fatalf("Start 应登记 2 个启用的 MCP 服务（禁用跳过），实际 %v", e.runtime.mcpServers)
	}
	if info := e.StartupInfo(); info.MCP != 2 {
		t.Fatalf("StartupInfo 应包含正确的 mcp 计数 2，实际 %d", info.MCP)
	}

	brokerNames := []string{
		toolsets.MCPListServersToolName,
		toolsets.MCPListToolsToolName,
		toolsets.MCPInspectToolsToolName,
		toolsets.MCPCallToolName,
	}
	mainTools := e.runtime.mainAgent.Load().Tools()
	workerTools := e.runtime.worker.Load().Tools()
	for _, name := range brokerNames {
		if findEngineTool(mainTools, name) == nil {
			t.Fatalf("mainAgent missing MCP broker tool %q", name)
		}
		if findEngineTool(workerTools, name) == nil {
			t.Fatalf("worker missing MCP broker tool %q", name)
		}
	}

	listServers := findEngineTool(mainTools, toolsets.MCPListServersToolName).(tool.CallableTool)
	rawRes, err := listServers.Call(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatalf("mcp_list_servers failed: %v", err)
	}
	rawJSON, err := json.Marshal(rawRes)
	if err != nil {
		t.Fatalf("marshal list_servers output: %v", err)
	}
	var parsed struct {
		Servers []struct {
			Name string `json:"name"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatalf("unmarshal list_servers output: %v", err)
	}
	var gotServers []string
	for _, s := range parsed.Servers {
		gotServers = append(gotServers, s.Name)
	}
	if !slices.Equal(gotServers, []string{"http1", "stdio1"}) {
		t.Fatalf("mcp_list_servers returned %v, want [http1 stdio1]", gotServers)
	}

	if len(e.runtime.mainToolSets) != 1 || len(e.runtime.workerToolSets) != 1 {
		t.Fatalf("expected 1 main and 1 worker borrowed localexec, got %d/%d", len(e.runtime.mainToolSets), len(e.runtime.workerToolSets))
	}
	if findEngineTool(e.runtime.mainToolSets[0].Tools(context.Background()), "command_run") == nil ||
		findEngineTool(e.runtime.workerToolSets[0].Tools(context.Background()), "command_run") == nil {
		t.Fatal("main and worker must both mount borrowed localexec command_run")
	}
}

func TestStartWithoutEnabledMCPMountsZeroBrokerTools(t *testing.T) {
	root := t.TempDir()
	cfgDir := layout.DefaultHome(root).Dir()
	skillsDir := layout.NewHome(cfgDir).Agent("main").SkillsDir()
	dataDir := layout.NewHome(cfgDir).Agent("main").Dir()
	cwd := filepath.Join(root, "cwd")
	outDir := filepath.Join(root, "output")
	for _, d := range []string{cfgDir, skillsDir, dataDir, cwd, outDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pool := toolsets.NewPool()
	t.Cleanup(pool.Close)

	leased, err := pool.Acquire(1, "main", cwd, outDir)
	if err != nil {
		t.Fatalf("pool.Acquire: %v", err)
	}

	cfg := newTestMCPConfig(cwd, dataDir, skillsDir, outDir, []config.NamedMCP{
		{
			ID: "http_off",
			Config: config.MCPServer{
				Enabled:  false,
				Type:     config.MCPTypeStreamableHTTP,
				Endpoint: "http://127.0.0.1:19998/mcp",
			},
		},
	})

	e := New(WithBorrowedTools(leased))
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { e.Shutdown() })

	if info := e.StartupInfo(); info.MCP != 0 {
		t.Fatalf("StartupInfo().MCP = %d, want 0", info.MCP)
	}
	mainTools := e.runtime.mainAgent.Load().Tools()
	workerTools := e.runtime.worker.Load().Tools()
	for _, name := range []string{
		toolsets.MCPListServersToolName,
		toolsets.MCPListToolsToolName,
		toolsets.MCPInspectToolsToolName,
		toolsets.MCPCallToolName,
	} {
		if findEngineTool(mainTools, name) != nil {
			t.Fatalf("mainAgent must not mount broker tool %q when 0 MCPs enabled", name)
		}
		if findEngineTool(workerTools, name) != nil {
			t.Fatalf("worker must not mount broker tool %q when 0 MCPs enabled", name)
		}
	}
}
