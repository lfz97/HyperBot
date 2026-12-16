package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"HyperBot/service/engine/config"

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

func TestLoadMCPFromConfig(t *testing.T) {
	e := New()
	e.runtime.config.replace(&config.Config{
		HttpMcp: []config.HttpMCP{
			{Name: "http1", Enabled: true, Type: config.Streamable_HTTP, Endpoint: "http://x"},
			{Name: "off", Enabled: false, Type: config.Streamable_HTTP, Endpoint: "http://z"},
			{Enabled: true, Type: config.Streamable_HTTP, Endpoint: "http://y"},
		},
		StdinMcp: []config.StdinMCP{
			{Name: "stdio1", Enabled: true, Command: "npx", Args: []string{"-y", "mcp"}},
		},
	})

	latest := e.runtime.loadMCPFromConfig()

	if got := namesOf(latest); !equalStrings(got, []string{"http1", "mcp_1", "stdio1"}) {
		t.Fatalf("应构建 http1/mcp_1/stdio1（禁用跳过、未命名给默认名），得到 %v", got)
	}
}

func TestStartPopulatesMCPCountForStartupBanner(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	dataDir := filepath.Join(cfgDir, "agents", "main")
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{cfgDir, skillsDir, dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &config.Config{
		AgentID:   "main",
		AgentName: "HyperBot",
		Workspace: cwd,
		DataDir:   dataDir,
		SkillDirs: []string{skillsDir},
		OutputDir: filepath.Join(root, "output"),
		Model: config.Model{
			Model:         "deepseek-chat",
			BaseURL:       "https://api.deepseek.com",
			APIKey:        "sk-test",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 64000,
			MaxTokens:     16384,
		},
		HttpMcp: []config.HttpMCP{
			{
				Name:     "http1",
				Enabled:  true,
				Type:     config.Streamable_HTTP,
				Endpoint: "http://127.0.0.1:19999/mcp",
			},
			{
				Name:     "http_off",
				Enabled:  false,
				Type:     config.Streamable_HTTP,
				Endpoint: "http://127.0.0.1:19998/mcp",
			},
		},
		StdinMcp: []config.StdinMCP{
			{
				Name:    "stdio1",
				Enabled: true,
				Command: "definitely-not-invoked-at-flush",
				Args:    []string{"--flag"},
			},
		},
	}

	e := New()
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { e.Shutdown() })

	if len(e.runtime.mcpToolsets) != 2 {
		t.Fatalf("Start 应装载 2 个启用的 MCP（惰性未连接），实际 %d (%v)", len(e.runtime.mcpToolsets), namesOf(e.runtime.mcpToolsets))
	}
	info := e.StartupInfo()
	if info.MCP != 2 {
		t.Fatalf("StartupInfo 应包含正确的 mcp 计数 2，实际 %d", info.MCP)
	}
}
