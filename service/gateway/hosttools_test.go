package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
	cfg.Agents["ops"] = AgentConfig{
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

	mcpRes, err := callHostTool(t, gw, "main", "mcp_list", `{"agent_id":"ops"}`)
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
		`{"id":"reviewer","name":"Go Reviewer","model":"default","soul":"Be strict.","rules":"Cite files.","worker":"Report findings cleanly."}`)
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
	if _, err := os.Stat(agentManifestPath(gw.store.configDir(), "reviewer")); err != nil {
		t.Fatalf("new agent must write agents/reviewer/agent.json: %v", err)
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
	if revOpts, ok := seenOpts["reviewer"]; !ok || len(revOpts.HostTools) != 7 || revOpts.BuiltinSkills == nil {
		t.Fatalf("new agent engine must also receive host tools and builtin skills: %+v", revOpts)
	}

	// 验证 invalid addAgent (如非法 MCP) 先校验失败，绝不留下孤儿 SOUL.md 目录
	if _, err := callHostTool(t, gw, "main", "gateway_add_agent",
		`{"id":"broken","model":"default","soul":"Should never persist.","http_mcp":[{"enabled":true,"name":"bad"}]}`); err == nil {
		t.Fatal("add_agent with invalid http_mcp must fail")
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

	// 不带 headers 的更新必须保留已存密钥并写盘，绝不驱逐运行中实例（等待用户显式 /reload 生效）
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"rea","timeout":600}`); err != nil {
		t.Fatalf("mcp_upsert: %v", err)
	}
	ag := gw.store.Snapshot().Agents["ops"]
	if len(ag.HttpMcp) != 1 || ag.HttpMcp[0].Headers["Authorization"] != "Bearer super-secret" || ag.HttpMcp[0].Timeout != 600 {
		t.Fatalf("upsert lost stored headers or timeout: %+v", ag.HttpMcp)
	}
	if _, shOps := fakeStats(engines["ops"]); shOps != 0 {
		t.Fatalf("mcp_upsert must not evict running ops before /reload, shutdowns = %d", shOps)
	}
	if stMain, shMain := fakeStats(engines["main"]); stMain != 1 || shMain != 0 {
		t.Fatalf("MCP change on ops must not touch running main: start=%d shutdown=%d", stMain, shMain)
	}

	// 脱敏占位符不得被当成真实密钥写回
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"rea","headers":{"Authorization":"***"}}`); err == nil {
		t.Fatal("masked placeholder must be rejected")
	}
	// 跨 transport 撞名拒绝
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"stdin","name":"rea","command":"echo"}`); err == nil {
		t.Fatal("cross-kind name collision must be rejected")
	}
	// 新建 http 缺 endpoint 拒绝
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"newone"}`); err == nil {
		t.Fatal("http server without endpoint must be rejected")
	}
	// 非法 kind 拒绝
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"grpc","name":"x"}`); err == nil {
		t.Fatal("invalid kind must be rejected")
	}

	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"stdin","name":"local","command":"npx","args":["-y","server"]}`); err != nil {
		t.Fatalf("stdin upsert: %v", err)
	}
	if _, err := callHostTool(t, gw, "main", "mcp_remove",
		`{"agent_id":"ops","kind":"http","name":"rea"}`); err != nil {
		t.Fatalf("mcp_remove: %v", err)
	}
	ag = gw.store.Snapshot().Agents["ops"]
	if len(ag.HttpMcp) != 0 || len(ag.StdinMcp) != 1 || ag.StdinMcp[0].Name != "local" {
		t.Fatalf("unexpected MCP state after remove: %+v", ag)
	}
	// 确认变更写入 agents/ops/agent.json，且从未碰 gateway.json
	diskOps, err := loadAgentManifest(agentManifestPath(gw.store.configDir(), "ops"))
	if err != nil || len(diskOps.HttpMcp) != 0 || len(diskOps.StdinMcp) != 1 || diskOps.StdinMcp[0].Name != "local" {
		t.Fatalf("ops/agent.json mismatch: (%+v, %v)", diskOps, err)
	}
	gwBytesAfter, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gwBytesBefore, gwBytesAfter) {
		t.Fatalf("mcp_upsert/mcp_remove must never modify gateway.json")
	}

	if _, err := callHostTool(t, gw, "main", "mcp_remove",
		`{"agent_id":"ops","kind":"http","name":"rea"}`); err == nil {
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

	// 2. turn 内宿主工具（mcp_upsert）原子写盘并登记目录、提示 /reload 生效，绝不中途驱逐或关闭 oldEng
	res, err := gw.newHostToolset().upsertMCP(testAgentID, mcpUpsertRequest{
		Kind:     "http",
		Name:     "docs",
		Endpoint: "https://mcp.example.com",
	})
	if err != nil {
		t.Fatalf("toolUpsertMCP mid-turn: %v", err)
	}
	if res["status"] != "saved" || !strings.Contains(res["note"], "/reload") {
		t.Fatalf("unexpected mcp_upsert result = %+v", res)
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

	// 3. 轮次结束空闲后执行 /reload：立即关闭 oldEng，下次使用按最新 MCP 配置惰性启动 newEng
	close(release)
	waitKeyIdle(t, gw, key)

	if err := gw.Reload(testAgentID); err != nil {
		t.Fatalf("idle Reload(%s): %v", testAgentID, err)
	}
	if _, sh := fakeStats(oldEng); sh != 1 {
		t.Fatalf("idle Reload must shut down oldEng once, shutdowns=%d", sh)
	}
	mustEnsureAgent(t, gw, testAgentID)
	if st, _ := fakeStats(newEng); st != 1 || len(newEng.startedCfgs) != 1 || len(newEng.startedCfgs[0].HttpMcp) != 1 {
		t.Fatalf("newEng must lazily start with updated MCP config, startCalls=%d cfgs=%+v", st, newEng.startedCfgs)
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
		`{"agent_id":"ops","kind":"http","name":"rea","description":"temp","timeout":120}`); err != nil {
		t.Fatal(err)
	}
	if _, err := callHostTool(t, gw, "main", "mcp_upsert",
		`{"agent_id":"ops","kind":"http","name":"rea","description":"","timeout":0}`); err != nil {
		t.Fatal(err)
	}
	ag := gw.store.Snapshot().Agents["ops"]
	if ag.HttpMcp[0].Description != "" || ag.HttpMcp[0].Timeout != 0 {
		t.Fatalf("explicit clear failed: %+v", ag.HttpMcp[0])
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
		t.Fatal("expected error when neither name nor model is provided")
	}
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"model":"   "}`); err == nil {
		t.Fatal("expected error when model is empty")
	}
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"model":"nonexistent"}`); err == nil {
		t.Fatal("expected error for unknown model preset")
	}
	if _, err := callHostTool(t, gw, "main", "gateway_update_agent", `{"agent_id":"ghost","name":"Ghost"}`); err == nil {
		t.Fatal("expected error for unknown agent")
	}

	// 先更新 ops 的展示名与模型预设，确认保留其现有 MCP 配置且不碰 gateway.json。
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
	if ag.Name != "SRE Bot" || ag.Model != "fast" || len(ag.HttpMcp) != 1 || ag.HttpMcp[0].Name != "rea" {
		t.Fatalf("agent manifest mismatch after update: %+v", ag)
	}

	// 传空串 name 重置为默认 agent ID，省略 model 保留原预设。
	resResetAny, err := callHostTool(t, gw, "ops", "gateway_update_agent", `{"name":""}`)
	if err != nil {
		t.Fatalf("gateway_update_agent reset name: %v", err)
	}
	resReset := resResetAny.(map[string]string)
	if resReset["name"] != "ops" || resReset["model"] != "fast" {
		t.Fatalf("unexpected reset result: %+v", resReset)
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
