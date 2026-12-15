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

// fakeToolset 记录 Close 调用状态，用于验证 MCP 工具集复用与关闭行为。
type fakeToolset struct {
	name   string
	closed bool
}

func (f *fakeToolset) Tools(context.Context) []tool.Tool { return nil }
func (f *fakeToolset) Close() error                      { f.closed = true; return nil }
func (f *fakeToolset) Name() string                      { return f.name }

func fakes(names ...string) []tool.ToolSet {
	out := []tool.ToolSet{}
	for _, n := range names {
		out = append(out, &fakeToolset{name: n})
	}
	return out
}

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

func engineWith(running []tool.ToolSet) *Engine {
	e := New()
	e.runtime.mcpToolsets = running
	return e
}

func TestDiffInitialLoad(t *testing.T) {
	e := engineWith(nil)
	latest := fakes("a", "b")
	e.runtime.diffMCPtoolsets(latest)

	if got := namesOf(e.runtime.mcpToolsets); !equalStrings(got, []string{"a", "b"}) {
		t.Fatalf("空状态应原样启用清单，得到 %v", got)
	}
	if e.runtime.mcpToolsets[0] != latest[0] || e.runtime.mcpToolsets[1] != latest[1] {
		t.Fatal("新增条目应启用新造的实例")
	}
}

func TestDiffSameNameReusesRunningInstances(t *testing.T) {
	running := fakes("a", "b")
	e := engineWith(running)
	fa := running[0].(*fakeToolset)
	fb := running[1].(*fakeToolset)

	e.runtime.diffMCPtoolsets(fakes("a", "b"))

	if fa.closed || fb.closed {
		t.Fatalf("同名实例不应被 Close: a.closed=%v b.closed=%v", fa.closed, fb.closed)
	}
	if e.runtime.mcpToolsets[0] != tool.ToolSet(fa) || e.runtime.mcpToolsets[1] != tool.ToolSet(fb) {
		t.Fatal("同名实例应指针原样复用（运行中的实例），而不是换成新造的")
	}
}

func TestDiffRename(t *testing.T) {
	running := fakes("a", "b")
	e := engineWith(running)
	fa := running[0].(*fakeToolset)
	fb := running[1].(*fakeToolset)

	latest := fakes("b", "c")
	e.runtime.diffMCPtoolsets(latest)

	if !fa.closed {
		t.Fatal("改名的旧实例（a）应被 Close（stdio 杀子进程）")
	}
	if fb.closed {
		t.Fatal("未受影响的实例（b）不应被 Close")
	}
	if len(e.runtime.mcpToolsets) != 2 {
		t.Fatalf("应为 2 个实例，得到 %v", namesOf(e.runtime.mcpToolsets))
	}
	byName := map[string]tool.ToolSet{}
	for _, ts := range e.runtime.mcpToolsets {
		byName[ts.Name()] = ts
	}
	if byName["b"] != tool.ToolSet(fb) {
		t.Fatal("b 应指针复用（运行中的实例）")
	}
	if byName["c"] != latest[1] {
		t.Fatal("新名字 c 应启用新造的实例")
	}
}

func TestDiffRemovalAndDisable(t *testing.T) {
	running := fakes("a", "b")
	e := engineWith(running)
	fa := running[0].(*fakeToolset)
	fb := running[1].(*fakeToolset)

	e.runtime.diffMCPtoolsets(nil)

	if !fa.closed || !fb.closed {
		t.Fatalf("消失的实例都应被关闭: a.closed=%v b.closed=%v", fa.closed, fb.closed)
	}
	if len(e.runtime.mcpToolsets) != 0 {
		t.Fatal("清单空了应清空 toolsets")
	}
}

type fpFakeToolset struct {
	fakeToolset
	fingerprint string
}

func (f *fpFakeToolset) ConfigFingerprint() string { return f.fingerprint }

func TestDiffSameNameChecksFingerprint(t *testing.T) {
	running := &fpFakeToolset{fakeToolset: fakeToolset{name: "a"}, fingerprint: "fp-1"}
	e := engineWith([]tool.ToolSet{running})

	// 名称和指纹都相同：复用旧实例，不关闭。
	same := &fpFakeToolset{fakeToolset: fakeToolset{name: "a"}, fingerprint: "fp-1"}
	e.runtime.diffMCPtoolsets([]tool.ToolSet{same})
	if running.closed || e.runtime.mcpToolsets[0] != tool.ToolSet(running) {
		t.Fatal("同名同指纹实例应原样复用而不关闭")
	}

	// 同名但指纹变化：关闭旧实例并挂载新实例。
	changed := &fpFakeToolset{fakeToolset: fakeToolset{name: "a"}, fingerprint: "fp-2"}
	e.runtime.diffMCPtoolsets([]tool.ToolSet{changed})
	if !running.closed {
		t.Fatal("同名但配置指纹变化时应关闭旧实例")
	}
	if e.runtime.mcpToolsets[0] != tool.ToolSet(changed) {
		t.Fatal("同名但配置指纹变化时应启用新实例")
	}

	// 同名但一方实现指纹、一方未实现：视为配置变更并重建。
	unfingerprinted := &fakeToolset{name: "a"}
	e.runtime.diffMCPtoolsets([]tool.ToolSet{unfingerprinted})
	if !changed.closed || e.runtime.mcpToolsets[0] != tool.ToolSet(unfingerprinted) {
		t.Fatal("指纹接口出现差异时应关闭旧实例并切换为新实例")
	}
}

func TestDiffRealMCPToolSetsRebuildsOnConfigChange(t *testing.T) {
	baseHTTP := config.HttpMCP{
		Enabled:     true,
		Name:        "srv",
		Type:        config.Streamable_HTTP,
		Endpoint:    "http://127.0.0.1:8080/mcp",
		Headers:     map[string]string{"Authorization": "Bearer a"},
		Description: "v1",
		Timeout:     0,
	}
	initial := toolsets.HttpMCP(baseHTTP)
	e := engineWith([]tool.ToolSet{initial})
	t.Cleanup(func() {
		for _, ts := range e.runtime.mcpToolsets {
			_ = ts.Close()
		}
	})

	// 等价配置（Timeout 0 vs 120）应原样复用指针。
	equiv := baseHTTP
	equiv.Timeout = 120
	e.runtime.diffMCPtoolsets([]tool.ToolSet{toolsets.HttpMCP(equiv)})
	if e.runtime.mcpToolsets[0] != initial {
		t.Fatal("等效 HttpMCP 配置（timeout 0 vs 120）应复用运行中实例")
	}

	httpEdits := []struct {
		name string
		edit func(*config.HttpMCP)
	}{
		{"endpoint", func(c *config.HttpMCP) { c.Endpoint = "http://127.0.0.1:9090/mcp" }},
		{"headers", func(c *config.HttpMCP) { c.Headers = map[string]string{"Authorization": "Bearer b"} }},
		{"timeout", func(c *config.HttpMCP) { c.Timeout = 240 }},
		{"type", func(c *config.HttpMCP) { c.Type = config.SSE }},
		{"description", func(c *config.HttpMCP) { c.Description = "v2" }},
	}
	for _, tc := range httpEdits {
		t.Run("http_"+tc.name, func(t *testing.T) {
			prev := toolsets.HttpMCP(baseHTTP)
			e := engineWith([]tool.ToolSet{prev})
			t.Cleanup(func() {
				for _, ts := range e.runtime.mcpToolsets {
					_ = ts.Close()
				}
			})
			cfg := baseHTTP
			tc.edit(&cfg)
			next := toolsets.HttpMCP(cfg)
			e.runtime.diffMCPtoolsets([]tool.ToolSet{next})
			if e.runtime.mcpToolsets[0] != next || e.runtime.mcpToolsets[0] == prev {
				t.Fatalf("HttpMCP 修改 %s 后应重建实例", tc.name)
			}
		})
	}

	baseStdin := config.StdinMCP{
		Enabled:     true,
		Name:        "srv",
		Command:     "uvx",
		Args:        []string{"mcp-server-fetch"},
		Description: "v1",
		Timeout:     60,
	}
	stdinEdits := []struct {
		name string
		edit func(*config.StdinMCP)
	}{
		{"command", func(c *config.StdinMCP) { c.Command = "npx" }},
		{"args", func(c *config.StdinMCP) { c.Args = []string{"mcp-server-fetch", "--v2"} }},
		{"timeout", func(c *config.StdinMCP) { c.Timeout = 180 }},
		{"description", func(c *config.StdinMCP) { c.Description = "v2" }},
	}
	for _, tc := range stdinEdits {
		t.Run("stdin_"+tc.name, func(t *testing.T) {
			prev := toolsets.StdinMCP(baseStdin)
			e := engineWith([]tool.ToolSet{prev})
			t.Cleanup(func() {
				for _, ts := range e.runtime.mcpToolsets {
					_ = ts.Close()
				}
			})
			cfg := baseStdin
			tc.edit(&cfg)
			next := toolsets.StdinMCP(cfg)
			e.runtime.diffMCPtoolsets([]tool.ToolSet{next})
			if e.runtime.mcpToolsets[0] != next || e.runtime.mcpToolsets[0] == prev {
				t.Fatalf("StdinMCP 修改 %s 后应重建实例", tc.name)
			}
		})
	}

	// 同名在 HttpMCP 与 StdinMCP 间切换时必须重建。
	t.Run("http_to_stdin_same_name", func(t *testing.T) {
		prev := toolsets.HttpMCP(baseHTTP)
		e := engineWith([]tool.ToolSet{prev})
		t.Cleanup(func() {
			for _, ts := range e.runtime.mcpToolsets {
				_ = ts.Close()
			}
		})
		next := toolsets.StdinMCP(baseStdin)
		e.runtime.diffMCPtoolsets([]tool.ToolSet{next})
		if e.runtime.mcpToolsets[0] != next || e.runtime.mcpToolsets[0] == prev {
			t.Fatal("同名 HttpMCP 切换为 StdinMCP 时应重建实例")
		}
	})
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

func TestFlushPopulatesMCPCountForStartupBanner(t *testing.T) {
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
		AgentID:             "main",
		AgentName:           "HyperBot",
		IncludeBuiltinGuide: true,
		DefaultUserID:       "uid-test",
		Workspace:     cwd,
		DataDir:       dataDir,
		SkillDirs:     []string{skillsDir},
		OutputDir:     filepath.Join(root, "output"),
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

	if _, err := e.ApplyConfig(context.Background(), cfg); err != nil {
		t.Fatalf("ApplyConfig failed: %v", err)
	}
	if len(e.runtime.mcpToolsets) != 2 {
		t.Fatalf("ApplyConfig 应保留 2 个启用的 MCP，实际 %d", len(e.runtime.mcpToolsets))
	}
}
