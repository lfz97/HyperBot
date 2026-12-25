package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/layout"
)

func writeGatewayJSONForTest(t *testing.T, cfgPath string, cfg *GatewayConfig) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScanAgentsDirConventionAndWarnings(t *testing.T) {
	cfg := DefaultGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-scan"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents = nil

	dir := t.TempDir()
	cfgDir := filepath.Join(dir, layout.HomeFolder)
	cfgPath := filepath.Join(cfgDir, layout.GatewayConfigFile)
	writeGatewayJSONForTest(t, cfgPath, cfg)

	agentsRoot := filepath.Join(cfgDir, layout.AgentsFolder)
	if err := os.MkdirAll(agentsRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 普通非目录文件与没有 agent.json 的空目录必须静默跳过，不产生产物或告警
	if err := os.WriteFile(filepath.Join(agentsRoot, "README.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(agentsRoot, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 空 JSON `{}` 的合法目录：Model 默认 "default"，展示名回退目录 ID
	if err := os.MkdirAll(filepath.Join(agentsRoot, "helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsRoot, "helper", layout.AgentConfigFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 正常显式 main 包
	if err := writeAgentManifestAtomic(cfgDir, "main", AgentConfig{Name: "HyperBot", Model: DefaultModelPreset}); err != nil {
		t.Fatal(err)
	}

	// 各类无效目录：命名非法 / JSON 损坏 / 未知模型 / MCP 缺必填字段 -> 均记录告警并忽略，绝不阻断其余合法 Agent 启动
	for id, body := range map[string]string{
		"Bad Name": `{"model":"default"}`,
		"123bad":   `{"model":"default"}`,
		"badjson":  `{not-json`,
		"badmodel": `{"model":"ghost-preset"}`,
		"badmcp":   `{"model":"default","mcps":["unknown-mcp"]}`,
	} {
		p := filepath.Join(agentsRoot, id, layout.AgentConfigFile)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		HomeDir:    cfgDir,
		WorkDir:    filepath.Join(dir, "ws"),
		OutputDir:  filepath.Join(dir, "out"),
	})
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "helper": newFakeEngine()}
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			return engines[agentID]
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init must succeed despite invalid sibling agent dirs: %v", err)
	}

	ids := testAgentIDs(gw)
	if len(ids) != 2 || ids[0] != "helper" || ids[1] != "main" {
		t.Fatalf("AgentIDs = %v, want [helper main]", ids)
	}
	if len(engines["helper"].startedCfgs) != 0 || len(engines["main"].startedCfgs) != 0 {
		t.Fatalf("Init must defer Engine.Start until lazy use: helper=%d main=%d",
			len(engines["helper"].startedCfgs), len(engines["main"].startedCfgs))
	}
	mustEnsureAgent(t, gw, "helper")
	if len(engines["helper"].startedCfgs) != 1 ||
		engines["helper"].startedCfgs[0].AgentName != "helper" ||
		engines["helper"].startedCfgs[0].Model.APIKey != "sk-scan" {
		t.Fatalf("empty {} manifest should inherit default preset & folder id, got %+v", engines["helper"].startedCfgs)
	}

	warnings := store.Warnings()
	if len(warnings) != 5 {
		t.Fatalf("warnings count = %d, want 5: %v", len(warnings), warnings)
	}
	v := newTestView(gw, "sess-warn")
	if n := readNotice(t, v); n.Kind != engine.NoticeWarning || n.Code != "agent_ignored" || !strings.Contains(n.Params["err"], "badjson") {
		t.Fatalf("Init notice = %+v, want agent_ignored listing invalid folders", n)
	}

	// 纯空目录 notes（无 agent.json）本身不触发任何 warning
	for _, w := range warnings {
		if strings.Contains(w, "notes") || strings.Contains(w, "README.txt") {
			t.Fatalf("notes/README.txt must be silently skipped, got warning %q", w)
		}
	}

	// 损坏的 mcp.json 必须在 LoadOrInit / Reload 时显式报错，绝不静默忽略
	mcpPath := layout.NewHome(cfgDir).MCPConfig()
	if err := os.WriteFile(mcpPath, []byte(`{"servers":{"bad":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadOrInit(); err == nil {
		t.Fatal("LoadOrInit with corrupt mcp.json must fail")
	}
	if err := gw.Reload(""); err == nil {
		t.Fatal("Reload with corrupt mcp.json must fail")
	}
}

func TestBrokenAgentManifestNeverOverwrittenOnBootOrCreate(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, layout.HomeFolder)
	cfgPath := filepath.Join(cfgDir, layout.GatewayConfigFile)

	// 1. 模型已配全，但磁盘 agents/main/agent.json 存在且已损坏：Init 允许以 0 Agent Ready 进入并绝不覆盖损坏文件
	brokenBody := `{"model":"default","mcps":[`
	mainPath := layout.NewHome(cfgDir).Agent(testAgentID).Config()
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(brokenBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-valid"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents = nil
	writeGatewayJSONForTest(t, cfgPath, cfg)

	store := NewConfigStore(StoreOptions{ConfigPath: cfgPath, HomeDir: cfgDir, WorkDir: filepath.Join(dir, "ws")})
	gw := New(Options{Store: store, EngineFactory: func(string, EngineOptions) Engine { return newFakeEngine() }})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init with broken manifest must enter ready state with empty catalog: %v", err)
	}
	afterInit, _ := os.ReadFile(mainPath)
	if string(afterInit) != brokenBody {
		t.Fatalf("Init overwrote user's broken agent.json: %q", afterInit)
	}
	if _, err := gw.CreateAgent("main"); err == nil {
		t.Fatal("CreateAgent(\"main\") must fail rather than overwrite existing broken agents/main/agent.json")
	}
	afterCreateErr, _ := os.ReadFile(mainPath)
	if string(afterCreateErr) != brokenBody {
		t.Fatalf("CreateAgent overwrote user's broken agent.json: %q", afterCreateErr)
	}
	createdID, err := gw.CreateAgent("Ops Bot")
	if err != nil || createdID != "ops-bot" {
		t.Fatalf("CreateAgent(\"Ops Bot\") = (%q, %v), want ops-bot", createdID, err)
	}
	if afterValidCreate, _ := os.ReadFile(mainPath); string(afterValidCreate) != brokenBody {
		t.Fatalf("CreateAgent sibling touched broken main/agent.json: %q", afterValidCreate)
	}

	// 2. 占位模型场景下经 SaveModelPreset 补全密钥时，同样不能覆盖已存在的损坏 main/agent.json
	m.APIKey = PlaceholderAPIKey
	cfg.Models[DefaultModelPreset] = m
	writeGatewayJSONForTest(t, cfgPath, cfg)

	gw2 := New(Options{
		Store:         NewConfigStore(StoreOptions{ConfigPath: cfgPath, HomeDir: cfgDir, WorkDir: filepath.Join(dir, "ws")}),
		EngineFactory: func(string, EngineOptions) Engine { return newFakeEngine() },
	})
	defer gw2.Close()
	if err := gw2.Init(); err != nil {
		t.Fatalf("Init partial config: %v", err)
	}
	if err := gw2.SaveModelPreset("", DefaultModelPreset, map[string]string{
		"model": "gpt-4o", "baseurl": "https://api.openai.com/v1", "apikey": "sk-fill", "apitype": "openai",
	}, false); err != nil {
		t.Fatalf("SaveModelPreset with broken manifest must succeed with warning: %v", err)
	}
	afterUpdate, _ := os.ReadFile(mainPath)
	if string(afterUpdate) != brokenBody {
		t.Fatalf("SaveModelPreset overwrote user's broken agent.json: %q", afterUpdate)
	}
	if _, err := gw2.CreateAgent("Main"); err == nil {
		t.Fatal("CreateAgent(\"Main\") must fail rather than overwrite existing broken agents/main/agent.json")
	}
}

func TestAgentDirectoryHotReloadLifecycle(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-hotdir"
	cfg.Models[DefaultModelPreset] = m
	cfg.Models["alt"] = config.Model{
		Model: "alt-model", BaseURL: "https://alt.example", APIKey: "sk-alt", APIType: config.APITypeOpenAI,
	}
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: "alt"}
	store, cfgPath := newTestConfigStore(t, cfg)
	homeDir := store.homeDir()

	// 在 agents/ 下先放一个不含 agent.json 的空草稿目录
	draftDir := layout.NewHome(homeDir).Agent("draft").Dir()
	if err := os.MkdirAll(draftDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	engines := make(map[string]*fakeEngine)
	getOrCreateEng := func(id string) *fakeEngine {
		mu.Lock()
		defer mu.Unlock()
		if e, ok := engines[id]; ok {
			return e
		}
		e := newFakeEngine()
		engines[id] = e
		return e
	}

	gw := New(Options{
		Store: store,
		EngineFactory: func(id string, _ EngineOptions) Engine {
			return getOrCreateEng(id)
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	// 1. 磁盘新建 agents/fresh/agent.json：Submit 不应触发自动热加载，显式 Reload 后才登记 fresh 且暂不提前 Start
	if err := writeAgentManifestAtomic(homeDir, "fresh", AgentConfig{Name: "Fresh", Model: DefaultModelPreset}); err != nil {
		t.Fatal(err)
	}
	vMain := newTestView(gw, "s-hot")
	if !vMain.SubmitInput("no auto reload") {
		t.Fatal("Submit failed")
	}
	waitKeyIdle(t, gw, vMain.key)
	if containsString(testAgentIDs(gw), "fresh") {
		t.Fatalf("Submit must not auto-reload fresh directory, got %v", testAgentIDs(gw))
	}
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload after adding fresh: %v", err)
	}
	if !containsString(testAgentIDs(gw), "fresh") {
		t.Fatalf("expected fresh agent after Reload, got %v", testAgentIDs(gw))
	}
	if st, _ := fakeStats(getOrCreateEng("fresh")); st != 0 {
		t.Fatalf("fresh agent must stay lazily unstarted before first use, startCalls=%d", st)
	}

	// 2. 给先前跳过的空目录 draft/ 补入 agent.json：显式 Reload 后登记
	if err := writeAgentManifestAtomic(homeDir, "draft", AgentConfig{Name: "Draft", Model: DefaultModelPreset}); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload after adding draft: %v", err)
	}
	if !containsString(testAgentIDs(gw), "draft") {
		t.Fatalf("expected draft agent after Reload, got %v", testAgentIDs(gw))
	}

	// 3. 把空闲 ops 的 agent.json 改坏：先启动 ops，再破坏文件后 Reload，发出 agent_ignored 告警并淘汰损坏的 ops，其余有效 Agent 不受影响
	mustEnsureAgent(t, gw, "ops")
	opsManifest := layout.NewHome(homeDir).Agent("ops").Config()
	if err := os.WriteFile(opsManifest, []byte(`{"name":"Broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload with broken ops should skip broken agent with warning: %v", err)
	}
	vOps := testView{gw: gw, key: api.SessionKey{AgentID: "ops", UserID: "uid-hotdir", SessionID: "s-ops"}}
	if n := readNotice(t, vOps); n.Kind != engine.NoticeWarning || n.Code != "agent_ignored" || !strings.Contains(n.Params["err"], "ops") {
		t.Fatalf("expected agent_ignored warning for ops, got %+v", n)
	}
	if containsString(testAgentIDs(gw), "ops") {
		t.Fatalf("broken ops must be skipped on Reload, got %v", testAgentIDs(gw))
	}
	if _, shOps := fakeStats(getOrCreateEng("ops")); shOps != 1 {
		t.Fatalf("evicted broken ops engine must shut down, got %d", shOps)
	}

	// 修复 ops/agent.json 后显式 Reload 恢复注册，下次使用时按新名字惰性 Start
	if err := writeAgentManifestAtomic(homeDir, "ops", AgentConfig{Name: "FixedOps", Model: "alt"}); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload("ops"); err != nil {
		t.Fatalf("Reload(ops) after fix: %v", err)
	}
	if !containsString(testAgentIDs(gw), "ops") {
		t.Fatalf("ops must recover after fix and Reload(ops), got %v", testAgentIDs(gw))
	}
	if !vOps.SubmitInput("ops fixed") {
		t.Fatal("Submit after fixing ops failed")
	}
	waitKeyIdle(t, gw, vOps.key)
	opsEng := getOrCreateEng("ops")
	opsEng.mu.Lock()
	var lastStartedName string
	if len(opsEng.startedCfgs) > 0 {
		lastStartedName = opsEng.startedCfgs[len(opsEng.startedCfgs)-1].AgentName
	}
	opsEng.mu.Unlock()
	if lastStartedName != "FixedOps" {
		t.Fatalf("ops last started name = %q, want FixedOps", lastStartedName)
	}

	// 4. 若从 gateway.json 删掉了 ops 使用的模型预设 "alt"，Reload 后 ops 必须按失效淘汰
	diskCfg, _, err := loadDiskConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	delete(diskCfg.Models, "alt")
	writeGatewayJSONForTest(t, cfgPath, diskCfg)
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload after deleting alt preset: %v", err)
	}
	if containsString(testAgentIDs(gw), "ops") {
		t.Fatalf("ops referencing deleted model preset must be retired, got %v", testAgentIDs(gw))
	}

	// 5. 删掉在途运行的次级 Agent (fresh) 目录后 Reload：运行中均被 busy_reload 拒绝；待空闲再 Reload("") 立即淘汰关闭；并验证只剩最后一个 Agent 时删光全部目录拒绝并告警
	freshEng := getOrCreateEng("fresh")
	started := make(chan struct{})
	release := make(chan struct{})
	freshEng.mu.Lock()
	freshEng.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		close(started)
		select {
		case <-release:
			return engine.TurnOutcomeCompleted
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		}
	}
	freshEng.mu.Unlock()

	freshKey := api.SessionKey{AgentID: "fresh", UserID: "uid-hotdir", SessionID: "s-fresh"}
	if _, _, ok := gw.Submit(freshKey, "busy fresh"); !ok {
		t.Fatal("Submit fresh failed")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("fresh turn did not start")
	}
	if err := os.RemoveAll(layout.NewHome(homeDir).Agent("fresh").Dir()); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"", "fresh"} {
		if err := gw.Reload(target); err == nil {
			t.Fatalf("Reload(%q) while fresh busy must fail", target)
		}
		if n := readNotice(t, vMain); n.Kind != engine.NoticeWarning || n.Code != "busy_reload" || n.Params["agents"] != "fresh" {
			t.Fatalf("notice after busy Reload(%q) = %+v, want warning busy_reload(fresh)", target, n)
		}
	}
	if !containsString(testAgentIDs(gw), "fresh") {
		t.Fatalf("rejected Reload while fresh busy must retain fresh in catalog, got %v", testAgentIDs(gw))
	}
	if _, sh := fakeStats(freshEng); sh != 0 {
		t.Fatal("busy fresh engine must stay alive after rejected Reload")
	}

	close(release)
	waitKeyIdle(t, gw, freshKey)
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload(\"\") after fresh idle: %v", err)
	}
	if containsString(testAgentIDs(gw), "fresh") {
		t.Fatalf("deleted fresh directory must be removed after idle Reload, got %v", testAgentIDs(gw))
	}
	if _, sh := fakeStats(freshEng); sh != 1 {
		t.Fatalf("idle fresh engine shutdowns after Reload = %d, want 1", sh)
	}

	// 删光最后剩余的有效 Agent：Reload 返回错误、保留既有快照并发出 config_reload_failed 告警
	for _, id := range []string{"draft", "main"} {
		if err := os.RemoveAll(layout.NewHome(homeDir).Agent(id).Dir()); err != nil {
			t.Fatal(err)
		}
	}
	if err := gw.Reload(""); err == nil {
		t.Fatal("Reload after deleting all agents must fail")
	}
	if !containsString(testAgentIDs(gw), "main") {
		t.Fatalf("removing all agents must keep previous running agents, got %v", testAgentIDs(gw))
	}
	if n := readNotice(t, vMain); n.Kind != engine.NoticeWarning || n.Code != "config_reload_failed" {
		t.Fatalf("expected config_reload_failed when all agents removed, got %+v", n)
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
