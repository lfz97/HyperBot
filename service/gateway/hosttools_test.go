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

	res, err := callHostTool(t, gw, "main", "gateway_list_agents", `{}`)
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

	mcpRes, err := callHostTool(t, gw, "main", "mcp_list", `{}`)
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
	parsed := mcpRes.(mcpListResult)
	if len(parsed.Servers) != 1 || parsed.Servers[0].ID != "rea" || !slices.Equal(parsed.Servers[0].UsedBy, []string{"ops"}) {
		t.Fatalf("unexpected mcp_list result: %+v", parsed)
	}
}

func TestAddAgentGuardrails(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, seenOpts := newHostToolGateway(t, hostToolConfig(), engines)
	cfgPath := gw.store.Options().ConfigPath
	gwBytesBefore, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range []string{
		`{"id":"../escape","model":"default"}`,
		`{"id":"Bad ID","model":"default"}`,
		`{"id":"ops","model":"default"}`,
		`{"id":"reviewer","model":"no-such-preset"}`,
		`{"id":"reviewer"}`,
	} {
		if _, err := callHostTool(t, gw, "main", "gateway_add_agent", args); err == nil {
			t.Errorf("gateway_add_agent(%s) must be rejected", args)
		}
	}
	if _, err := os.Stat(filepath.Join(gw.store.Options().ConfigDir, DefaultAgentsFolder, "..", "escape")); !os.IsNotExist(err) {
		t.Errorf("invalid id must not create directories, stat err = %v", err)
	}

	res, err := callHostTool(t, gw, "main", "gateway_add_agent",
		`{"id":"reviewer","name":"Go Reviewer","model":"default","mcps":["rea"],"soul":"Be strict.","rules":"Cite files.","worker":"Report findings cleanly."}`)
	if err != nil {
		t.Fatalf("gateway_add_agent: %v", err)
	}
	out := res.(map[string]string)
	if out["status"] != "registered" || out["id"] != "reviewer" {
		t.Fatalf("unexpected add result: %+v", out)
	}
	if _, hasAdmin := out["admin"]; hasAdmin {
		t.Fatalf("add result must not expose admin field: %+v", out)
	}
	if _, hasWS := out["workspace"]; hasWS {
		t.Fatalf("add result must not expose workspace field: %+v", out)
	}

	dataDir := agentDir(gw.store.configDir(), "reviewer")
	manifest, err := loadAgentManifest(agentManifestPath(gw.store.configDir(), "reviewer"))
	if err != nil || !slices.Equal(manifest.MCPs, []string{"rea"}) {
		t.Fatalf("new agent manifest = (%+v, %v), want mcps=[rea]", manifest, err)
	}
	for name, want := range map[string]string{PersonaSoulFile: "Be strict.", PersonaAgentsFile: "Cite files.", PersonaWorkerFile: "Report findings cleanly."} {
		raw, err := os.ReadFile(filepath.Join(dataDir, name))
		if err != nil || !strings.Contains(string(raw), want) {
			t.Errorf("%s = (%q, %v), want %q", name, raw, err, want)
		}
	}
	gwBytesAfter, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gwBytesBefore, gwBytesAfter) {
		t.Fatalf("gateway_add_agent must never modify gateway.json\nbefore: %s\nafter:  %s", gwBytesBefore, gwBytesAfter)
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
	if revOpts, ok := seenOpts["reviewer"]; !ok || len(revOpts.HostTools) != 7 || revOpts.BuiltinSkills == nil || len(revOpts.BorrowedTools.MCPs) != 1 {
		t.Fatalf("new agent engine must receive host tools, builtin skills, and borrowed MCP: %+v", revOpts)
	}

	// 验证 invalid addAgent (如引用不存在的 MCP ID) 先校验失败，绝不留下孤儿 SOUL.md 目录
	if _, err := callHostTool(t, gw, "main", "gateway_add_agent",
		`{"id":"broken","model":"default","soul":"Should never persist.","mcps":["missing"]}`); err == nil {
		t.Fatal("add_agent with unknown mcp id must fail")
	}
	if _, err := os.Stat(agentDir(gw.store.configDir(), "broken")); !os.IsNotExist(err) {
		t.Fatalf("failed add_agent must not leave orphan agent directory, stat err = %v", err)
	}
}

func TestMCPUpsertPreservesSecretsAndValidates(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)
	cfgPath := gw.store.Options().ConfigPath
	gwBytesBefore, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, "main")
	mustEnsureAgent(t, gw, "ops")

	// 不带 headers 的更新必须保留已存密钥并写入 mcp.json，绝不驱逐运行中实例（等待用户显式 /reload 生效）
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"id":"rea","timeout":600}`); err != nil {
		t.Fatalf("mcp_upsert: %v", err)
	}
	srv := gw.store.Snapshot().MCPs["rea"]
	if srv.Headers["Authorization"] != "Bearer super-secret" || srv.Timeout != 600 || srv.Type != config.MCPTypeStreamableHTTP {
		t.Fatalf("upsert lost stored headers, type, or timeout: %+v", srv)
	}
	if _, shOps := fakeStats(engines["ops"]); shOps != 0 {
		t.Fatalf("mcp_upsert must not evict running ops before /reload, shutdowns = %d", shOps)
	}
	if stMain, shMain := fakeStats(engines["main"]); stMain != 1 || shMain != 0 {
		t.Fatalf("MCP change must not touch running main: start=%d shutdown=%d", stMain, shMain)
	}

	// 脱敏占位符不得被当成真实密钥写回
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"id":"rea","headers":{"Authorization":"***"}}`); err == nil {
		t.Fatal("masked placeholder must be rejected")
	}
	// 新建缺 type / http 缺 endpoint / 非法 type 均拒绝
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"id":"notype","endpoint":"http://127.0.0.1/mcp"}`); err == nil {
		t.Fatal("new server without type must be rejected")
	}
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"id":"newone","type":"streamable_http"}`); err == nil {
		t.Fatal("http server without endpoint must be rejected")
	}
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"id":"badtype","type":"grpc","endpoint":"http://127.0.0.1/mcp"}`); err == nil {
		t.Fatal("invalid type must be rejected")
	}

	// 新增 stdin server 到 mcp.json
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"id":"local","type":"stdin","command":"npx","args":["-y","server"]}`); err != nil {
		t.Fatalf("stdin upsert: %v", err)
	}
	// rea 仍被 ops 引用时拒绝删除
	if _, err := callHostTool(t, gw, "main", "mcp_remove", `{"id":"rea"}`); err == nil {
		t.Fatal("removing an MCP still referenced by ops must fail")
	}
	// 通过 gateway_update_agent 把 ops 改为绑定 local（同时解绑 rea）后，rea 才允许删除
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"agent_id":"ops","mcps":["local"]}`); err != nil {
		t.Fatalf("gateway_update_agent mcps: %v", err)
	}
	if _, err := callHostTool(t, gw, "main", "mcp_remove", `{"id":"rea"}`); err != nil {
		t.Fatalf("mcp_remove after detach: %v", err)
	}
	diskMCPs, err := loadMCPFile(gw.store.configDir())
	if err != nil || len(diskMCPs) != 1 || diskMCPs["local"].Command != "npx" {
		t.Fatalf("mcp.json mismatch: (%+v, %v)", diskMCPs, err)
	}
	diskOps, err := loadAgentManifest(agentManifestPath(gw.store.configDir(), "ops"))
	if err != nil || !slices.Equal(diskOps.MCPs, []string{"local"}) {
		t.Fatalf("ops/agent.json mismatch: (%+v, %v)", diskOps, err)
	}
	gwBytesAfter, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gwBytesBefore, gwBytesAfter) {
		t.Fatalf("mcp_upsert/mcp_remove must never modify gateway.json")
	}

	if _, err := callHostTool(t, gw, "main", "mcp_remove", `{"id":"rea"}`); err == nil {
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
	var newBorrowed toolsets.AgentTools
	gw := New(Options{
		Store: store,
		EngineFactory: func(_ string, eo EngineOptions) Engine {
			factoryCalls++
			if factoryCalls == 1 {
				return oldEng
			}
			newBorrowed = eo.BorrowedTools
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
		t.Fatalf("unexpected mcp_upsert result = %+v", res)
	}
	mcps := []string{"docs"}
	if _, err := gw.newHostToolset().updateAgent(testAgentID, updateAgentRequest{MCPs: &mcps}); err != nil {
		t.Fatalf("updateAgent attach mcp mid-turn: %v", err)
	}
	if _, sh := fakeStats(oldEng); sh != 0 {
		t.Fatal("mid-turn mcp_upsert must not shut down running oldEng")
	}
	if st, _ := fakeStats(newEng); st != 0 {
		t.Fatalf("new engine must not start before /reload, got %d", st)
	}
	gw.mu.Lock()
	activeMid := gw.activeEngineLocked(testAgentID)
	gw.mu.Unlock()
	if activeMid != oldEng {
		t.Fatal("mid-turn mcp_upsert must keep oldEng active")
	}

	// 3. 轮次结束空闲后执行 /reload：立即关闭 oldEng，下次使用按最新 MCP 配置借用工具启动 newEng
	close(release)
	waitKeyIdle(t, gw, key)

	if err := gw.Reload(testAgentID); err != nil {
		t.Fatalf("idle Reload(%s): %v", testAgentID, err)
	}
	if _, sh := fakeStats(oldEng); sh != 1 {
		t.Fatalf("idle Reload must shut down oldEng once, shutdowns=%d", sh)
	}
	mustEnsureAgent(t, gw, testAgentID)
	if st, _ := fakeStats(newEng); st != 1 || len(newBorrowed.MCPs) != 1 || newBorrowed.MCPs[0].Name() != "docs" {
		t.Fatalf("newEng must lazily start with borrowed docs MCP, startCalls=%d mcps=%+v", st, newBorrowed.MCPs)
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
	if n := readNotice(t, newTestView(gw, "s-iso")); n.Kind != engine.NoticeSuccess || n.Code != "agent_reloaded" || n.Params["id"] != "ops" {
		t.Fatalf("notice after Reload(ops) = %+v, want success agent_reloaded(ops)", n)
	}
}

func TestAddAgentReadsDiskPresetsAndMCPUpsertClearsFields(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)
	mustEnsureAgent(t, gw, "ops")

	// 磁盘新增 model preset 但尚未重载内存快照：gateway_add_agent 仍应直接读盘识别
	cfgPath := gw.store.Options().ConfigPath
	disk, _, err := loadDiskConfig(cfgPath)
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

	if _, err := callHostTool(t, gw, "main", "gateway_add_agent",
		`{"id":"analyst","model":"fresh"}`); err != nil {
		t.Fatalf("gateway_add_agent with freshly written preset: %v", err)
	}
	if !containsString(testAgentIDs(gw), "analyst") || engines["analyst"] != nil {
		t.Fatalf("analyst must be registered lazily before first use: ids=%v started=%v", testAgentIDs(gw), engines["analyst"] != nil)
	}
	mustEnsureAgent(t, gw, "analyst")
	if engines["analyst"] == nil || len(engines["analyst"].startedCfgs) != 1 || engines["analyst"].startedCfgs[0].Model.Model != "gpt-4o" {
		t.Fatalf("analyst must start lazily with disk preset gpt-4o, got %+v", engines["analyst"])
	}

	// mcp_upsert 用 *string/*int 支持显式清空 description 与重置 timeout=0
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"id":"rea","description":"temp","timeout":120}`); err != nil {
		t.Fatal(err)
	}
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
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

	cfgPath := gw.store.Options().ConfigPath
	beforeGatewayJSON, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 空更新与非法参数均应被拒绝。
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{}`); err == nil {
		t.Fatal("expected error when none of name, model, or mcps is provided")
	}
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"model":"   "}`); err == nil {
		t.Fatal("expected error when model is empty")
	}
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"model":"nonexistent"}`); err == nil {
		t.Fatal("expected error for unknown model preset")
	}
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"mcps":["nonexistent"]}`); err == nil {
		t.Fatal("expected error for unknown mcp id")
	}
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"agent_id":"ghost","name":"Ghost"}`); err == nil {
		t.Fatal("expected error for unknown agent")
	}

	// 省略 mcps 时必须保留现有 MCP 引用，且不碰 gateway.json。
	resAny, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"agent_id":"ops","name":"SRE Bot","model":"fast"}`)
	if err != nil {
		t.Fatalf("gateway_update_agent: %v", err)
	}
	res, ok := resAny.(map[string]string)
	if !ok || res["status"] != "updated" || res["agent"] != "ops" || res["name"] != "SRE Bot" || res["model"] != "fast" {
		t.Fatalf("unexpected update result: %+v", resAny)
	}
	if !strings.Contains(res["note"], "/reload") {
		t.Fatalf("expected /reload guidance in note: %+v", res)
	}

	ag := gw.store.Snapshot().Agents["ops"]
	if ag.Name != "SRE Bot" || ag.Model != "fast" || !slices.Equal(ag.MCPs, []string{"rea"}) {
		t.Fatalf("agent manifest mismatch after update: %+v", ag)
	}

	// 传空串 name 重置为默认 agent ID，传 mcps: [] 解绑全部 MCP。
	resResetAny, err := callHostTool(t, gw, "ops", "gateway_update_agent", `{"name":"","mcps":[]}`)
	if err != nil {
		t.Fatalf("gateway_update_agent reset name and mcps: %v", err)
	}
	resReset := resResetAny.(map[string]string)
	if resReset["name"] != "ops" || resReset["model"] != "fast" || resReset["mcps"] != "" {
		t.Fatalf("unexpected reset result: %+v", resReset)
	}
	if ag = gw.store.Snapshot().Agents["ops"]; len(ag.MCPs) != 0 {
		t.Fatalf("expected mcps=[] to detach all MCPs, got %+v", ag.MCPs)
	}

	afterGatewayJSON, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterGatewayJSON) != string(beforeGatewayJSON) {
		t.Fatal("gateway_update_agent must never modify gateway.json")
	}
}

func TestHostToolListIMChannelsReadOnly(t *testing.T) {
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, _ := newHostToolGateway(t, hostToolConfig(), engines)

	// 未注入 IMChannelLister 时，不应注册 gateway_list_im_channels 工具。
	for _, tl := range gw.hostTools("main") {
		if tl.Declaration().Name == "gateway_list_im_channels" {
			t.Fatal("gateway_list_im_channels should not be registered when IMChannelLister is nil")
		}
	}

	// 注入只读 IM 列表后，按调用方/目标 Agent 正确标注 Current 且不含敏感凭据。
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
				BoundAgent:      "ops",
				Current:         agentID == "ops",
			},
		}
	})

	resAny, err := callHostTool(t, gw, "main", "gateway_list_im_channels", `{}`)
	if err != nil {
		t.Fatalf("gateway_list_im_channels(default): %v", err)
	}
	res, ok := resAny.(listIMChannelsResult)
	if !ok || res.AgentID != "main" || len(res.Channels) != 2 {
		t.Fatalf("unexpected result: %+v", resAny)
	}
	if !res.Channels[0].Current || res.Channels[1].Current {
		t.Fatalf("unexpected Current flags for main: %+v", res.Channels)
	}

	resOpsAny, err := callHostTool(t, gw, "main", "gateway_list_im_channels", `{"agent_id":"ops"}`)
	if err != nil {
		t.Fatalf("gateway_list_im_channels(ops): %v", err)
	}
	resOps := resOpsAny.(listIMChannelsResult)
	if resOps.AgentID != "ops" || resOps.Channels[0].Current || !resOps.Channels[1].Current {
		t.Fatalf("unexpected Current flags for ops: %+v", resOps)
	}

	if _, err := callHostTool(t, gw, "main", "gateway_list_im_channels", `{"agent_id":"missing"}`); err == nil {
		t.Fatal("expected error for unknown agent_id")
	}
}
