package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// newAdminToolGateway 建一个已加载配置、按 agentID 返回独立 fakeEngine 的网关。
func newAdminToolGateway(t *testing.T, cfg *GatewayConfig, engines map[string]*fakeEngine) (*Gateway, map[string]EngineOptions) {
	t.Helper()
	store, _ := newTestConfigStore(t, cfg)
	seenOpts := make(map[string]EngineOptions)
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			seenOpts[agentID] = opts
			if fe, ok := engines[agentID]; ok {
				return fe
			}
			fe := newFakeEngine()
			engines[agentID] = fe
			return fe
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return gw, seenOpts
}

func callAdminTool(t *testing.T, gw *Gateway, agentID, name, args string) (any, error) {
	t.Helper()
	for _, tl := range gw.adminTools(agentID) {
		decl := tl.Declaration()
		if decl == nil || decl.Name != name {
			continue
		}
		callable, ok := tl.(tool.CallableTool)
		if !ok {
			t.Fatalf("tool %q is not callable through the framework", name)
		}
		return callable.Call(context.Background(), []byte(args))
	}
	t.Fatalf("admin tool %q not found", name)
	return nil, nil
}

func adminToolConfig() *GatewayConfig {
	cfg := DefaultGatewayConfig("uid-admin")
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-super-secret"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents.Items["ops"] = AgentConfig{
		Name:  "Reviewer",
		Model: DefaultModelPreset,
		HttpMcp: []config.HttpMCP{{
			Enabled: true, Name: "rea", Type: config.Streamable_HTTP,
			Endpoint: "http://127.0.0.1:19999/mcp",
			Headers:  map[string]string{"Authorization": "Bearer super-secret"},
		}},
	}
	return cfg
}

func TestAdminToolsNeverLeakCredentials(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newAdminToolGateway(t, adminToolConfig(), engines)

	res, err := callAdminTool(t, gw, "main", "gateway_list_agents", `{}`)
	if err != nil {
		t.Fatalf("gateway_list_agents: %v", err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "sk-super-secret") || strings.Contains(string(raw), "super-secret") || strings.Contains(string(raw), "baseurl") {
		t.Fatalf("gateway_list_agents leaked credentials or baseurl: %s", raw)
	}
	list, ok := res.(listAgentsResult)
	if !ok {
		t.Fatalf("unexpected result type %T", res)
	}
	if len(list.Agents) != 2 || len(list.Models) != 1 {
		t.Fatalf("unexpected summary: %+v", list)
	}
	for _, a := range list.Agents {
		if a.ID == "main" && !a.Admin {
			t.Error("main must be reported as admin")
		}
		if a.ID == "ops" && a.Admin {
			t.Error("ops must not be admin")
		}
	}

	mcpRes, err := callAdminTool(t, gw, "main", "mcp_list", `{"agent_id":"ops"}`)
	if err != nil {
		t.Fatalf("mcp_list: %v", err)
	}
	raw, _ = json.Marshal(mcpRes)
	if strings.Contains(string(raw), "super-secret") {
		t.Fatalf("mcp_list leaked header values: %s", raw)
	}
	if !strings.Contains(string(raw), maskedSecret) {
		t.Fatalf("mcp_list must mask header values: %s", raw)
	}
}

func TestAddAgentGuardrails(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, seenOpts := newAdminToolGateway(t, adminToolConfig(), engines)

	for _, args := range []string{
		`{"id":"../escape","model":"default"}`,
		`{"id":"Bad ID","model":"default"}`,
		`{"id":"ops","model":"default"}`,
		`{"id":"reviewer","model":"no-such-preset"}`,
		`{"id":"reviewer"}`,
	} {
		if _, err := callAdminTool(t, gw, "main", "gateway_add_agent", args); err == nil {
			t.Errorf("gateway_add_agent(%s) must be rejected", args)
		}
	}
	if _, err := os.Stat(filepath.Join(gw.store.Options().ConfigDir, "agents", "..", "escape")); !os.IsNotExist(err) {
		t.Errorf("invalid id must not create directories, stat err = %v", err)
	}

	res, err := callAdminTool(t, gw, "main", "gateway_add_agent",
		`{"id":"reviewer","name":"Go Reviewer","model":"default","soul":"Be strict.","rules":"Cite files."}`)
	if err != nil {
		t.Fatalf("gateway_add_agent: %v", err)
	}
	out := res.(map[string]string)
	if out["admin"] != "false" || out["status"] != "started" {
		t.Fatalf("unexpected add result: %+v", out)
	}
	dataDir := filepath.Join(gw.store.Options().ConfigDir, "agents", "reviewer")
	for name, want := range map[string]string{PersonaSoulFile: "Be strict.", PersonaAgentsFile: "Cite files."} {
		raw, err := os.ReadFile(filepath.Join(dataDir, name))
		if err != nil || !strings.Contains(string(raw), want) {
			t.Errorf("%s = (%q, %v), want %q", name, raw, err, want)
		}
	}
	cfg := gw.store.Snapshot()
	if IsAgentAdmin("reviewer", cfg.Agents.Items["reviewer"]) {
		t.Error("agents created via gateway_add_agent must never be admin")
	}
	if engines["reviewer"] == nil {
		t.Fatal("new agent must be started immediately")
	}
	if st, _, _ := fakeStats(engines["reviewer"]); st != 1 {
		t.Fatalf("new agent start calls = %d, want 1", st)
	}
	if revOpts, ok := seenOpts["reviewer"]; !ok || len(revOpts.HostTools) != 0 || revOpts.BuiltinSkills != nil {
		t.Fatalf("new agent engine must not receive host tools or builtin skills: %+v", revOpts)
	}

	// 验证 invalid addAgent (如非法 MCP) 先校验失败，绝不留下孤儿 SOUL.md 目录
	if _, err := callAdminTool(t, gw, "main", "gateway_add_agent",
		`{"id":"broken","model":"default","soul":"Should never persist.","http_mcp":[{"enabled":true,"name":"bad"}]}`); err == nil {
		t.Fatal("add_agent with invalid http_mcp must fail")
	}
	if _, err := os.Stat(filepath.Join(gw.store.Options().ConfigDir, "agents", "broken")); !os.IsNotExist(err) {
		t.Fatalf("failed add_agent must not leave orphan agent directory, stat err = %v", err)
	}
}

func TestMCPUpsertPreservesSecretsAndValidates(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newAdminToolGateway(t, adminToolConfig(), engines)

	// 不带 headers 的更新必须保留已存密钥
	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"rea","timeout":600}`); err != nil {
		t.Fatalf("mcp_upsert: %v", err)
	}
	ag := gw.store.Snapshot().Agents.Items["ops"]
	if len(ag.HttpMcp) != 1 || ag.HttpMcp[0].Headers["Authorization"] != "Bearer super-secret" || ag.HttpMcp[0].Timeout != 600 {
		t.Fatalf("upsert lost stored headers or timeout: %+v", ag.HttpMcp)
	}

	// 脱敏占位符不得被当成真实密钥写回
	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"rea","headers":{"Authorization":"***"}}`); err == nil {
		t.Fatal("masked placeholder must be rejected")
	}
	// 跨 transport 撞名拒绝
	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"stdin","name":"rea","command":"echo"}`); err == nil {
		t.Fatal("cross-kind name collision must be rejected")
	}
	// 新建 http 缺 endpoint 拒绝
	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"newone"}`); err == nil {
		t.Fatal("http server without endpoint must be rejected")
	}
	// 非法 kind 拒绝
	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"grpc","name":"x"}`); err == nil {
		t.Fatal("invalid kind must be rejected")
	}

	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"stdin","name":"local","command":"npx","args":["-y","server"]}`); err != nil {
		t.Fatalf("stdin upsert: %v", err)
	}
	if _, err := callAdminTool(t, gw, "main", "mcp_remove",
		`{"agent_id":"ops","kind":"http","name":"rea"}`); err != nil {
		t.Fatalf("mcp_remove: %v", err)
	}
	ag = gw.store.Snapshot().Agents.Items["ops"]
	if len(ag.HttpMcp) != 0 || len(ag.StdinMcp) != 1 || ag.StdinMcp[0].Name != "local" {
		t.Fatalf("unexpected MCP state after remove: %+v", ag)
	}
	if _, err := callAdminTool(t, gw, "main", "mcp_remove",
		`{"agent_id":"ops","kind":"http","name":"rea"}`); err == nil {
		t.Fatal("removing a missing server must fail")
	}
	// 热应用已推给目标 Engine
	if _, ap, _ := fakeStats(engines["ops"]); ap == 0 {
		t.Fatal("MCP change must be hot-applied to the target engine")
	}
}

// fakeStats 在 fakeEngine 自己的锁内读取计数，避免与 Submit 协程的收尾写入竞争。
func fakeStats(f *fakeEngine) (startCalls, applyCalls, shutdowns int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls, f.applyCalls, f.shutdowns
}

func TestStructuralRebuildRetiresBusyEngineUntilIdle(t *testing.T) {
	oldEng := newFakeEngine()
	newEng := newFakeEngine()
	started := make(chan struct{})
	release := make(chan struct{})
	oldEng.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		}
		return engine.TurnOutcomeCompleted
	}

	cfg := DefaultGatewayConfig("uid-rebuild")
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-rebuild"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents.Items[DefaultAgentID] = AgentConfig{Name: "HyperBot", Model: DefaultModelPreset, Workspace: "/ws-a"}
	store, _ := newTestConfigStore(t, cfg)
	var factoryCalls int
	gw := New(Options{
		Store: store,
		EngineFactory: func(_ string, _ EngineOptions) Engine {
			factoryCalls++
			if factoryCalls == 1 {
				return oldEng
			}
			return newEng
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	key := SessionKey{AgentID: DefaultAgentID, UserID: "uid-rebuild", SessionID: "chat-rebuild"}
	if _, ok := gw.Submit(key, "long task"); !ok {
		t.Fatal("Submit failed")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start")
	}

	// 改 workspace：必须重建实例，且在途 turn 不被强杀
	updated := store.Snapshot()
	ag := updated.Agents.Items[DefaultAgentID]
	ag.Workspace = "/ws-b"
	updated.Agents.Items[DefaultAgentID] = ag
	if err := gw.ApplyGatewayConfig(context.Background(), updated); err != nil {
		t.Fatalf("ApplyGatewayConfig: %v", err)
	}
	if _, _, sh := fakeStats(oldEng); sh != 0 {
		t.Fatal("busy retired engine must not be shut down mid-turn")
	}
	if st, _, _ := fakeStats(newEng); st != 1 {
		t.Fatalf("replacement engine must be started, got %d", st)
	}
	gw.mu.Lock()
	active := gw.agents[DefaultAgentID]
	retiredCount := len(gw.retired)
	gw.mu.Unlock()
	if active != newEng || retiredCount != 1 {
		t.Fatalf("active=%v retired=%d, want the new engine and one retired", active == newEng, retiredCount)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, sh := fakeStats(oldEng); sh == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, sh := fakeStats(oldEng); sh != 1 {
		t.Fatalf("retired engine must be reaped once idle, shutdowns=%d", sh)
	}
	gw.mu.Lock()
	n := len(gw.retired)
	gw.mu.Unlock()
	if n != 0 {
		t.Fatalf("retired list must be drained, got %d", n)
	}
}

func TestNonStructuralChangeHotAppliesWithoutRebuild(t *testing.T) {
	fe := newFakeEngine()
	cfg := DefaultGatewayConfig("uid-hot")
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-hot"
	cfg.Models[DefaultModelPreset] = m
	store, _ := newTestConfigStore(t, cfg)
	gw := New(Options{
		Store:         store,
		EngineFactory: func(string, EngineOptions) Engine { return fe },
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	updated := store.Snapshot()
	ag := updated.Agents.Items[DefaultAgentID]
	ag.Name = "Renamed"
	ag.Prompt = "New persona."
	updated.Agents.Items[DefaultAgentID] = ag
	if err := gw.ApplyGatewayConfig(context.Background(), updated); err != nil {
		t.Fatalf("ApplyGatewayConfig: %v", err)
	}
	if st, ap, sh := fakeStats(fe); st != 1 || ap != 1 || sh != 0 {
		t.Fatalf("display-name/prompt change must hot-apply without rebuild: start=%d apply=%d shutdowns=%d", st, ap, sh)
	}
}

func TestAddAgentReadsDiskPresetsAndMCPUpsertClearsFields(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newAdminToolGateway(t, adminToolConfig(), engines)

	// 磁盘新增 model preset 但尚未重载内存快照：gateway_add_agent 仍应直接读盘识别
	cfgPath := gw.store.Options().ConfigPath
	disk, err := LoadGatewayConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	disk.Models["fresh"] = config.Model{
		Model: "gpt-4o", BaseURL: "https://api.openai.com/v1", APIKey: "sk-fresh", APIType: config.APITypeOpenAI,
	}
	raw, _ := json.MarshalIndent(disk, "", "  ")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := callAdminTool(t, gw, "main", "gateway_add_agent",
		`{"id":"analyst","model":"fresh","skills_dir":"custom-skills"}`); err != nil {
		t.Fatalf("gateway_add_agent with freshly written preset: %v", err)
	}
	if engines["analyst"] == nil || len(engines["analyst"].startedCfgs) != 1 {
		t.Fatal("analyst must be started with disk preset")
	}

	// mcp_upsert 用 *string/*int 支持显式清空 description 与重置 timeout=0
	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"rea","description":"temp","timeout":120}`); err != nil {
		t.Fatal(err)
	}
	if _, err := callAdminTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"rea","description":"","timeout":0}`); err != nil {
		t.Fatal(err)
	}
	ag := gw.store.Snapshot().Agents.Items["ops"]
	if ag.HttpMcp[0].Description != "" || ag.HttpMcp[0].Timeout != 0 {
		t.Fatalf("explicit clear failed: %+v", ag.HttpMcp[0])
	}

	// 默认 EngineFactory 透传 EngineOptions
	defGw := New(Options{Store: gw.store})
	eng := defGw.newEngine(DefaultAgentID, true)
	if eng == nil {
		t.Fatal("default EngineFactory returned nil")
	}
	eng.Shutdown()
}
