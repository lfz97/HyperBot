package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// newHostToolGateway 建一个已加载配置、按 agentID 返回独立 fakeEngine 的网关。
func newHostToolGateway(t *testing.T, cfg *GatewayConfig, engines map[string]*fakeEngine) (*Gateway, map[string]EngineOptions) {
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

func callHostTool(t *testing.T, gw *Gateway, agentID, name, args string) (any, error) {
	t.Helper()
	for _, tl := range gw.hostTools(agentID) {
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
	t.Fatalf("host tool %q not found", name)
	return nil, nil
}

func hostToolConfig() *GatewayConfig {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-super-secret"
	cfg.Models[DefaultModelPreset] = m
	cfg.MCPs = map[string]config.MCPServer{
		"rea": {
			Enabled:  true,
			Type:     config.MCPTypeStreamableHTTP,
			Endpoint: "http://127.0.0.1:19999/mcp",
			Headers:  map[string]string{"Authorization": "Bearer super-secret"},
		},
	}
	cfg.Agents["ops"] = AgentConfig{
		Name:  "Reviewer",
		Model: DefaultModelPreset,
		MCPs:  []string{"rea"},
	}
	return cfg
}

func TestHostToolsNeverLeakCredentials(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)

	res, err := callHostTool(t, gw, "main", GatewayListAgentsToolName, `{}`)
	if err != nil {
		t.Fatalf("%s: %v", GatewayListAgentsToolName, err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "sk-super-secret") || strings.Contains(string(raw), "super-secret") || strings.Contains(string(raw), "baseurl") {
		t.Fatalf("%s leaked credentials or baseurl: %s", GatewayListAgentsToolName, raw)
	}
	for _, want := range []string{`"model_preset"`, `"api_type"`, `"context_window"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s JSON missing %s: %s", GatewayListAgentsToolName, want, raw)
		}
	}
	for _, forbid := range []string{`"apitype"`, `"contextwindow"`} {
		if strings.Contains(string(raw), forbid) {
			t.Fatalf("%s JSON leaked legacy flat key %s: %s", GatewayListAgentsToolName, forbid, raw)
		}
	}
	list, ok := res.(listAgentsResult)
	if !ok {
		t.Fatalf("unexpected result type %T", res)
	}
	if len(list.Agents) != 2 || len(list.Models) != 1 || list.Agents[0].ModelPreset != DefaultModelPreset {
		t.Fatalf("unexpected summary: %+v", list)
	}

	mcpRes, err := callHostTool(t, gw, "main", MCPListToolName, `{}`)
	if err != nil {
		t.Fatalf("%s: %v", MCPListToolName, err)
	}
	raw, _ = json.Marshal(mcpRes)
	if strings.Contains(string(raw), "super-secret") {
		t.Fatalf("%s leaked header values: %s", MCPListToolName, raw)
	}
	if !strings.Contains(string(raw), maskedSecret) {
		t.Fatalf("%s must mask header values: %s", MCPListToolName, raw)
	}
	parsed := mcpRes.(mcpListResult)
	if len(parsed.Servers) != 1 || parsed.Servers[0].ID != "rea" || !slices.Equal(parsed.Servers[0].UsedBy, []string{"ops"}) {
		t.Fatalf("unexpected %s result: %+v", MCPListToolName, parsed)
	}
}

func TestAddAgentGuardrails(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, seenOpts := newHostToolGateway(t, hostToolConfig(), engines)
	modelsBefore := gw.store.Snapshot().Models

	for _, args := range []string{
		`{"agent_id":"../escape","model_preset":"default"}`,
		`{"agent_id":"Bad ID","model_preset":"default"}`,
		`{"agent_id":"ops","model_preset":"default"}`,
		`{"agent_id":"reviewer","model_preset":"no-such-preset"}`,
		`{"agent_id":"reviewer"}`,
	} {
		if _, err := callHostTool(t, gw, "main", GatewayAddAgentToolName, args); err == nil {
			t.Errorf("%s(%s) must be rejected", GatewayAddAgentToolName, args)
		}
	}
	if _, err := os.Stat(filepath.Join(gw.store.Options().HomeDir, layout.AgentsFolder, "..", "escape")); !os.IsNotExist(err) {
		t.Errorf("invalid id must not create directories, stat err = %v", err)
	}

	res, err := callHostTool(t, gw, "main", GatewayAddAgentToolName,
		`{"agent_id":"reviewer","name":"Go Reviewer","model_preset":"default","mcps":["rea"],"soul":"Be strict.","rules":"Cite files.","worker":"Report findings cleanly."}`)
	if err != nil {
		t.Fatalf("%s: %v", GatewayAddAgentToolName, err)
	}
	out, ok := res.(addAgentResult)
	if !ok {
		t.Fatalf("unexpected add result type %T", res)
	}
	if out.Status != "registered" || out.AgentID != "reviewer" || out.Name != "Go Reviewer" || out.ModelPreset != "default" || !slices.Equal(out.MCPs, []string{"rea"}) {
		t.Fatalf("unexpected add result: %+v", out)
	}
	outJSON, _ := json.Marshal(out)
	for _, want := range []string{`"status":"registered"`, `"agent_id":"reviewer"`, `"model_preset":"default"`, `"mcps":["rea"]`, `"data_dir"`} {
		if !strings.Contains(string(outJSON), want) {
			t.Fatalf("%s JSON missing %s: %s", GatewayAddAgentToolName, want, outJSON)
		}
	}
	for _, forbid := range []string{`"admin"`, `"workspace"`, `"id":`, `"model":`} {
		if strings.Contains(string(outJSON), forbid) {
			t.Fatalf("%s JSON must not expose %s: %s", GatewayAddAgentToolName, forbid, outJSON)
		}
	}

	dataDir := layout.NewHome(gw.store.homeDir()).Agent("reviewer").Dir()
	if out.DataDir != dataDir {
		t.Fatalf("out.DataDir = %q, want %q", out.DataDir, dataDir)
	}
	reloaded, err := gw.store.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if rev, ok := reloaded.Agents["reviewer"]; !ok || !slices.Equal(rev.MCPs, []string{"rea"}) {
		t.Fatalf("new agent in gateway.db = (%+v, %v), want mcps=[rea]", rev, ok)
	}
	for name, want := range map[string]string{layout.SoulFile: "Be strict.", layout.AgentsRulesFile: "Cite files.", layout.WorkerRulesFile: "Report findings cleanly."} {
		raw, err := os.ReadFile(filepath.Join(dataDir, name))
		if err != nil || !strings.Contains(string(raw), want) {
			t.Errorf("%s = (%q, %v), want %q", name, raw, err, want)
		}
	}
	if gotModels, _ := json.Marshal(reloaded.Models); true {
		wantModels, _ := json.Marshal(modelsBefore)
		if !bytes.Equal(wantModels, gotModels) {
			t.Fatalf("%s must never modify model presets\nbefore: %s\nafter:  %s", GatewayAddAgentToolName, wantModels, gotModels)
		}
	}
	if !containsString(testAgentIDs(gw), "reviewer") {
		t.Fatalf("reviewer must appear in AgentIDs immediately, got %v", testAgentIDs(gw))
	}
	if engines["reviewer"] != nil {
		t.Fatal("newly registered agent must stay unstarted until first use")
	}
	mustEnsureAgent(t, gw, "reviewer")
	if st, _ := fakeStats(engines["reviewer"]); st != 1 {
		t.Fatalf("new agent start calls = %d, want 1", st)
	}
	if revOpts, ok := seenOpts["reviewer"]; !ok || len(revOpts.HostTools) != 7 || revOpts.BuiltinSkills == nil {
		t.Fatalf("new agent engine must receive host tools and builtin skills: %+v", revOpts)
	}
	revEng := engines["reviewer"]
	revEng.mu.Lock()
	var revMCPs []config.NamedMCP
	if len(revEng.startedCfgs) == 1 {
		revMCPs = revEng.startedCfgs[0].MCPs
	}
	revEng.mu.Unlock()
	if len(revMCPs) != 1 || revMCPs[0].ID != "rea" {
		t.Fatalf("new agent engine must start with rea MCP in config.Config.MCPs, got %+v", revMCPs)
	}

	// 验证 invalid addAgent (如引用不存在的 MCP ID) 先校验失败，绝不留下孤儿 SOUL.md 目录
	if _, err := callHostTool(t, gw, "main", GatewayAddAgentToolName,
		`{"agent_id":"broken","model_preset":"default","soul":"Should never persist.","mcps":["missing"]}`); err == nil {
		t.Fatal("add_agent with unknown mcp id must fail")
	}
	if _, err := os.Stat(layout.NewHome(gw.store.homeDir()).Agent("broken").Dir()); !os.IsNotExist(err) {
		t.Fatalf("failed add_agent must not leave orphan agent directory, stat err = %v", err)
	}
}

func TestMCPUpsertPreservesSecretsAndValidates(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)
	modelsBefore, _ := json.Marshal(gw.store.Snapshot().Models)
	mustEnsureAgent(t, gw, "main")
	mustEnsureAgent(t, gw, "ops")

	// 不带 headers 的更新必须保留已存密钥并写入 gateway.db，绝不驱逐运行中实例（等待用户显式 /reload 生效）
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"rea","timeout":600}`); err != nil {
		t.Fatalf("%s: %v", MCPUpsertToolName, err)
	}
	srv := gw.store.Snapshot().MCPs["rea"]
	if srv.Headers["Authorization"] != "Bearer super-secret" || srv.Timeout != 600 || srv.Type != config.MCPTypeStreamableHTTP {
		t.Fatalf("upsert lost stored headers, type, or timeout: %+v", srv)
	}
	if _, shOps := fakeStats(engines["ops"]); shOps != 0 {
		t.Fatalf("%s must not evict running ops before /reload, shutdowns = %d", MCPUpsertToolName, shOps)
	}
	if stMain, shMain := fakeStats(engines["main"]); stMain != 1 || shMain != 0 {
		t.Fatalf("MCP change must not touch running main: start=%d shutdown=%d", stMain, shMain)
	}

	// 脱敏占位符不得被当成真实密钥写回
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"rea","headers":{"Authorization":"***"}}`); err == nil {
		t.Fatal("masked placeholder must be rejected")
	}
	// 新建缺 type / http 缺 endpoint / 非法 type 均拒绝
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"notype","endpoint":"http://127.0.0.1/mcp"}`); err == nil {
		t.Fatal("new server without type must be rejected")
	}
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"newone","type":"streamable_http"}`); err == nil {
		t.Fatal("http server without endpoint must be rejected")
	}
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"badtype","type":"grpc","endpoint":"http://127.0.0.1/mcp"}`); err == nil {
		t.Fatal("invalid type must be rejected")
	}
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"noscheme","type":"streamable_http","endpoint":"127.0.0.1:8080/mcp"}`); err == nil {
		t.Fatal("scheme-less endpoint must be rejected")
	}
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"wsone","type":"streamable_http","endpoint":"ws://127.0.0.1/mcp"}`); err == nil {
		t.Fatal("non-http endpoint scheme must be rejected")
	}

	// 新增 stdin server 到 gateway.db
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"local","type":"stdin","command":"npx","args":["-y","server"]}`); err != nil {
		t.Fatalf("stdin upsert: %v", err)
	}
	// rea 仍被 ops 引用时拒绝删除
	if _, err := callHostTool(t, gw, "main", MCPRemoveToolName, `{"id":"rea"}`); err == nil {
		t.Fatal("removing an MCP still referenced by ops must fail")
	}
	// 通过 gateway_update_agent 把 ops 改为绑定 local（同时解绑 rea）后，rea 才允许删除
	if _, err := callHostTool(t, gw, "main", GatewayUpdateAgentToolName, `{"agent_id":"ops","mcps":["local"]}`); err != nil {
		t.Fatalf("%s mcps: %v", GatewayUpdateAgentToolName, err)
	}
	if _, err := callHostTool(t, gw, "main", MCPRemoveToolName, `{"id":"rea"}`); err != nil {
		t.Fatalf("%s after detach: %v", MCPRemoveToolName, err)
	}
	reloaded, err := gw.store.Reload()
	if err != nil || len(reloaded.MCPs) != 1 || reloaded.MCPs["local"].Command != "npx" {
		t.Fatalf("gateway.db mcps mismatch: (%+v, %v)", reloaded, err)
	}
	if ops := reloaded.Agents["ops"]; !slices.Equal(ops.MCPs, []string{"local"}) {
		t.Fatalf("ops mcps mismatch: %+v", ops)
	}
	if modelsAfter, _ := json.Marshal(reloaded.Models); !bytes.Equal(modelsBefore, modelsAfter) {
		t.Fatalf("%s/%s must never modify model presets", MCPUpsertToolName, MCPRemoveToolName)
	}

	if _, err := callHostTool(t, gw, "main", MCPRemoveToolName, `{"id":"rea"}`); err == nil {
		t.Fatal("removing a missing server must fail")
	}
	// 显式 /reload ops 后旧实例关闭，再次使用时按最新 MCP 配置惰性重启
	if err := gw.Reload("ops"); err != nil {
		t.Fatalf("Reload(ops): %v", err)
	}
	if _, shOps := fakeStats(engines["ops"]); shOps != 1 {
		t.Fatalf("Reload(ops) must shut down old ops engine once, shutdowns=%d", shOps)
	}
	mustEnsureAgent(t, gw, "ops")
	if stOps, _ := fakeStats(engines["ops"]); stOps != 2 {
		t.Fatalf("ops must lazily restart with updated MCP config after /reload, startCalls=%d", stOps)
	}
	if stMain, shMain := fakeStats(engines["main"]); stMain != 1 || shMain != 0 {
		t.Fatalf("Reload(ops) must not disturb running main: start=%d shutdown=%d", stMain, shMain)
	}
}

// fakeStats 在 fakeEngine 自己的锁内读取计数，避免与 Submit 协程的收尾写入竞争。
func fakeStats(f *fakeEngine) (startCalls, shutdowns int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls, f.shutdowns
}

func TestHostToolMCPChangePersistsForReloadWhileBusyReloadRejects(t *testing.T) {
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

	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-rebuild"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents[testAgentID] = AgentConfig{Name: "HyperBot", Model: DefaultModelPreset}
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

	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-rebuild", SessionID: "chat-rebuild"}
	if _, _, ok := gw.Submit(key, "long task"); !ok {
		t.Fatal("Submit failed")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start")
	}

	// 1. 运行中显式 Reload("") / Reload(agentID) 直接拒绝，保持 oldEng 活跃
	store.opts.WorkDir = "/ws-b"
	for _, target := range []string{"", testAgentID} {
		if err := gw.Reload(target); err == nil {
			t.Fatalf("mid-turn Reload(%q) must be rejected", target)
		}
		if n := readNotice(t, newTestView(gw, key.SessionID)); n.Kind != engine.NoticeWarning || n.Code != "busy_reload" {
			t.Fatalf("notice after mid-turn Reload(%q) = %+v, want busy_reload", target, n)
		}
	}
	gw.mu.Lock()
	activeBefore := gw.activeEngineLocked(testAgentID)
	gw.mu.Unlock()
	if activeBefore != oldEng {
		t.Fatalf("rejected mid-turn Reload must leave active=oldEng, got %v", activeBefore == oldEng)
	}

	// 2. turn 内宿主工具（mcp_upsert + gateway_update_agent）原子写盘并登记目录、提示 /reload 生效，绝不中途驱逐或关闭 oldEng
	res, err := gw.newHostToolset().upsertMCP(mcpUpsertRequest{
		ID:       "docs",
		Type:     string(config.MCPTypeStreamableHTTP),
		Endpoint: "https://mcp.example.com",
	})
	if err != nil {
		t.Fatalf("toolUpsertMCP mid-turn: %v", err)
	}
	if res["status"] != "saved" || !strings.Contains(res["note"], "/reload") {
		t.Fatalf("unexpected %s result = %+v", MCPUpsertToolName, res)
	}
	mcps := []string{"docs"}
	if _, err := gw.newHostToolset().updateAgent(testAgentID, updateAgentRequest{MCPs: &mcps}); err != nil {
		t.Fatalf("updateAgent attach mcp mid-turn: %v", err)
	}
	if _, sh := fakeStats(oldEng); sh != 0 {
		t.Fatalf("mid-turn %s must not shut down running oldEng", MCPUpsertToolName)
	}
	if st, _ := fakeStats(newEng); st != 0 {
		t.Fatalf("new engine must not start before /reload, got %d", st)
	}
	gw.mu.Lock()
	activeMid := gw.activeEngineLocked(testAgentID)
	gw.mu.Unlock()
	if activeMid != oldEng {
		t.Fatalf("mid-turn %s must keep oldEng active", MCPUpsertToolName)
	}

	// 3. 轮次结束空闲后执行 /reload：立即关闭 oldEng，下次使用按最新 MCP 配置启动 newEng
	close(release)
	waitKeyIdle(t, gw, key)

	if err := gw.Reload(testAgentID); err != nil {
		t.Fatalf("idle Reload(%s): %v", testAgentID, err)
	}
	if _, sh := fakeStats(oldEng); sh != 1 {
		t.Fatalf("idle Reload must shut down oldEng once, shutdowns=%d", sh)
	}
	mustEnsureAgent(t, gw, testAgentID)
	newEng.mu.Lock()
	var newMCPs []config.NamedMCP
	if len(newEng.startedCfgs) == 1 {
		newMCPs = newEng.startedCfgs[0].MCPs
	}
	newEng.mu.Unlock()
	if st, _ := fakeStats(newEng); st != 1 || len(newMCPs) != 1 || newMCPs[0].ID != "docs" {
		t.Fatalf("newEng must lazily start with docs MCP in config.Config.MCPs, startCalls=%d mcps=%+v", st, newMCPs)
	}
}

func TestReloadTargetAgentIsolatesPeers(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)
	mustEnsureAgent(t, gw, "main")
	mustEnsureAgent(t, gw, "ops")

	if err := gw.Reload("ops"); err != nil {
		t.Fatalf("Reload(ops): %v", err)
	}
	if stOps, shOps := fakeStats(engines["ops"]); stOps != 1 || shOps != 1 {
		t.Fatalf("targeted reload must evict idle ops engine: start=%d shutdown=%d", stOps, shOps)
	}
	if stMain, shMain := fakeStats(engines["main"]); stMain != 1 || shMain != 0 {
		t.Fatalf("targeted reload on ops must leave main running untouched: start=%d shutdown=%d", stMain, shMain)
	}
	if n := readNotice(t, newTestView(gw, "s-iso")); n.Kind != engine.NoticeSuccess || n.Code != "agent_reloaded" || n.Params[api.NoticeParamAgentID] != "ops" {
		t.Fatalf("notice after Reload(ops) = %+v, want success agent_reloaded(ops)", n)
	}
}

func TestAddAgentReadsDiskPresetsAndMCPUpsertClearsFields(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)
	mustEnsureAgent(t, gw, "ops")

	// 外部写入新增 model preset 但尚未重载内存快照：gateway_add_agent 仍应直接读库识别
	extStore := NewConfigStore(StoreOptions{DBPath: gw.store.DBPath(), HomeDir: gw.store.homeDir()})
	defer func() { _ = extStore.Close() }()
	if _, err := extStore.SaveModel("fresh", config.Model{
		Model: "gpt-4o", BaseURL: "https://api.openai.com/v1", APIKey: "sk-fresh", APIType: config.APITypeOpenAI,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := callHostTool(t, gw, "main", GatewayAddAgentToolName,
		`{"agent_id":"analyst","model_preset":"fresh"}`); err != nil {
		t.Fatalf("%s with freshly written preset: %v", GatewayAddAgentToolName, err)
	}
	if !containsString(testAgentIDs(gw), "analyst") || engines["analyst"] != nil {
		t.Fatalf("analyst must be registered lazily before first use: ids=%v started=%v", testAgentIDs(gw), engines["analyst"] != nil)
	}
	mustEnsureAgent(t, gw, "analyst")
	if engines["analyst"] == nil || len(engines["analyst"].startedCfgs) != 1 || engines["analyst"].startedCfgs[0].Model.Model != "gpt-4o" {
		t.Fatalf("analyst must start lazily with disk preset gpt-4o, got %+v", engines["analyst"])
	}

	// mcp_upsert 用 *string/*int 支持显式清空 description 与重置 timeout=0
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"rea","description":"temp","timeout":120}`); err != nil {
		t.Fatal(err)
	}
	if _, err := callHostTool(t, gw, "main", MCPUpsertToolName,
		`{"id":"rea","description":"","timeout":0}`); err != nil {
		t.Fatal(err)
	}
	srv := gw.store.Snapshot().MCPs["rea"]
	if srv.Description != "" || srv.Timeout != 0 {
		t.Fatalf("explicit clear failed: %+v", srv)
	}

	// 默认 EngineFactory 透传 EngineOptions
	defGw := New(Options{Store: gw.store})
	eng := defGw.newEngine(testAgentID, toolsets.AgentTools{})
	if eng == nil {
		t.Fatal("default EngineFactory returned nil")
	}
	eng.Shutdown()
}

func TestHostToolUpdateAgentAndGuardrails(t *testing.T) {
	cfg := hostToolConfig()
	cfg.Models["fast"] = config.Model{
		Model: "gpt-4o-mini", BaseURL: "https://api.openai.com/v1", APIKey: "sk-fast", APIType: config.APITypeOpenAI,
	}
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, cfg, engines)

	beforeModels, _ := json.Marshal(gw.store.Snapshot().Models)

	// 空更新与非法参数均应被拒绝。
	if _, err := callHostTool(t, gw, "main", GatewayUpdateAgentToolName, `{}`); err == nil {
		t.Fatal("expected error when none of name, model_preset, or mcps is provided")
	}
	if _, err := callHostTool(t, gw, "main", GatewayUpdateAgentToolName, `{"model_preset":"   "}`); err == nil {
		t.Fatal("expected error when model_preset is empty")
	}
	if _, err := callHostTool(t, gw, "main", GatewayUpdateAgentToolName, `{"model_preset":"nonexistent"}`); err == nil {
		t.Fatal("expected error for unknown model preset")
	}
	if _, err := callHostTool(t, gw, "main", GatewayUpdateAgentToolName, `{"mcps":["nonexistent"]}`); err == nil {
		t.Fatal("expected error for unknown mcp id")
	}
	if _, err := callHostTool(t, gw, "main", GatewayUpdateAgentToolName, `{"agent_id":"ghost","name":"Ghost"}`); err == nil {
		t.Fatal("expected error for unknown agent")
	}

	// 省略 mcps 时必须保留现有 MCP 引用，且不修改模型预设。
	resAny, err := callHostTool(t, gw, "main", GatewayUpdateAgentToolName, `{"agent_id":"ops","name":"SRE Bot","model_preset":"fast"}`)
	if err != nil {
		t.Fatalf("%s: %v", GatewayUpdateAgentToolName, err)
	}
	res, ok := resAny.(updateAgentResult)
	if !ok || res.Status != "updated" || res.AgentID != "ops" || res.Name != "SRE Bot" || res.ModelPreset != "fast" || !slices.Equal(res.MCPs, []string{"rea"}) {
		t.Fatalf("unexpected update result: %+v", resAny)
	}
	if !strings.Contains(res.Note, "/reload") {
		t.Fatalf("expected /reload guidance in note: %+v", res)
	}
	resJSON, _ := json.Marshal(res)
	for _, want := range []string{`"status":"updated"`, `"agent_id":"ops"`, `"model_preset":"fast"`, `"mcps":["rea"]`} {
		if !strings.Contains(string(resJSON), want) {
			t.Fatalf("%s JSON missing %s: %s", GatewayUpdateAgentToolName, want, resJSON)
		}
	}
	for _, forbid := range []string{`"agent":`, `"model":`} {
		if strings.Contains(string(resJSON), forbid) {
			t.Fatalf("%s JSON leaked legacy key %s: %s", GatewayUpdateAgentToolName, forbid, resJSON)
		}
	}

	ag := gw.store.Snapshot().Agents["ops"]
	if ag.Name != "SRE Bot" || ag.Model != "fast" || !slices.Equal(ag.MCPs, []string{"rea"}) {
		t.Fatalf("agent mismatch after update: %+v", ag)
	}

	// 传空串 name 重置为默认 agent ID，传 mcps: [] 解绑全部 MCP。
	resResetAny, err := callHostTool(t, gw, "ops", GatewayUpdateAgentToolName, `{"name":"","mcps":[]}`)
	if err != nil {
		t.Fatalf("%s reset name and mcps: %v", GatewayUpdateAgentToolName, err)
	}
	resReset := resResetAny.(updateAgentResult)
	if resReset.AgentID != "ops" || resReset.Name != "ops" || resReset.ModelPreset != "fast" || len(resReset.MCPs) != 0 {
		t.Fatalf("unexpected reset result: %+v", resReset)
	}
	if ag = gw.store.Snapshot().Agents["ops"]; len(ag.MCPs) != 0 {
		t.Fatalf("expected mcps=[] to detach all MCPs, got %+v", ag.MCPs)
	}

	afterModels, _ := json.Marshal(gw.store.Snapshot().Models)
	if !bytes.Equal(beforeModels, afterModels) {
		t.Fatalf("%s must never modify model presets", GatewayUpdateAgentToolName)
	}
}

func TestHostToolListIMChannelsReadOnly(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)

	// 未注入 IMChannelLister 时，不应注册 gateway_list_im_channels 工具。
	for _, tl := range gw.hostTools("main") {
		if tl.Declaration().Name == GatewayListIMChannelsToolName {
			t.Fatalf("%s should not be registered when IMChannelLister is nil", GatewayListIMChannelsToolName)
		}
	}

	// 注入只读 IM 列表后，按调用方/目标 Agent 正确标注 BoundToThisAgent 且使用纯 snake_case DTO 不含敏感凭据。
	gw.SetIMChannelLister(func(agentID string) []api.IMChannelSummary {
		return []api.IMChannelSummary{
			{
				Name:            "team-qq",
				Type:            api.IMPlatformQQ,
				Enabled:         true,
				Account:         "102098412",
				AllowUsersCount: 2,
				BoundAgent:      "main",
				Current:         agentID == "main",
			},
			{
				Name:            "ops-tg",
				Type:            api.IMPlatformTelegram,
				Enabled:         false,
				Account:         "88990011",
				AllowUsersCount: 1,
				AllowAll:        true,
				BoundAgent:      "ops",
				Current:         agentID == "ops",
			},
		}
	})

	resAny, err := callHostTool(t, gw, "main", GatewayListIMChannelsToolName, `{}`)
	if err != nil {
		t.Fatalf("%s(default): %v", GatewayListIMChannelsToolName, err)
	}
	res, ok := resAny.(listIMChannelsResult)
	if !ok || res.AgentID != "main" || len(res.Channels) != 2 {
		t.Fatalf("unexpected result: %+v", resAny)
	}
	if !res.Channels[0].BoundToThisAgent || res.Channels[1].BoundToThisAgent ||
		res.Channels[0].AccountID != "102098412" || res.Channels[0].BoundAgentID != "main" || !res.Channels[1].AllowAll {
		t.Fatalf("unexpected channel flags for main: %+v", res.Channels)
	}
	resJSON, _ := json.Marshal(res)
	for _, want := range []string{`"account_id"`, `"allow_users_count"`, `"allow_all"`, `"bound_agent_id"`, `"bound_to_this_agent"`} {
		if !strings.Contains(string(resJSON), want) {
			t.Fatalf("%s JSON missing %s: %s", GatewayListIMChannelsToolName, want, resJSON)
		}
	}
	for _, forbid := range []string{`"allowUsersCount"`, `"allowAll"`, `"boundAgent"`, `"current"`, `"account":`, `"route_count"`} {
		if strings.Contains(string(resJSON), forbid) {
			t.Fatalf("%s JSON leaked camelCase key %s: %s", GatewayListIMChannelsToolName, forbid, resJSON)
		}
	}

	resOpsAny, err := callHostTool(t, gw, "main", GatewayListIMChannelsToolName, `{"agent_id":"ops"}`)
	if err != nil {
		t.Fatalf("%s(ops): %v", GatewayListIMChannelsToolName, err)
	}
	resOps := resOpsAny.(listIMChannelsResult)
	if resOps.AgentID != "ops" || resOps.Channels[0].BoundToThisAgent || !resOps.Channels[1].BoundToThisAgent {
		t.Fatalf("unexpected BoundToThisAgent flags for ops: %+v", resOps)
	}

	if _, err := callHostTool(t, gw, "main", GatewayListIMChannelsToolName, `{"agent_id":"missing"}`); err == nil {
		t.Fatal("expected error for unknown agent_id")
	}
}
