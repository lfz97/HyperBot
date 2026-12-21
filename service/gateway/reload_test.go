package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
)

func TestGatewayExplicitReloadUpdatesAndRejectsInvalidDiskJSON(t *testing.T) {
	fe1 := newFakeEngine()
	fe2 := newFakeEngine()
	ops1 := newFakeEngine()
	ops2 := newFakeEngine()

	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: DefaultModelPreset}
	store, cfgPath := newTestConfigStore(t, cfg)

	mainIdx, opsIdx := 0, 0
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			if agentID == "ops" {
				list := []*fakeEngine{ops1, ops2}
				fe := list[min(opsIdx, len(list)-1)]
				opsIdx++
				return fe
			}
			list := []*fakeEngine{fe1, fe2}
			fe := list[min(mainIdx, len(list)-1)]
			mainIdx++
			return fe
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	mustEnsureAgent(t, gw, "ops")
	v := openTestView(gw, "sess-reload")

	// 手动修改磁盘 gateway.json，Submit 不得自动重载，需显式调用 Reload("")
	disk, _, err := loadDiskConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	dm := disk.Models[DefaultModelPreset]
	dm.Model = "disk-edited-model"
	disk.Models[DefaultModelPreset] = dm
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	if !v.SubmitInput("before reload") {
		t.Fatal("SubmitInput failed")
	}
	waitRoomIdle(t, gw, v.key.SessionID)
	if _, sh1 := fakeStats(fe1); sh1 != 0 {
		t.Fatalf("Submit must not auto-reload fe1, shutdowns=%d", sh1)
	}
	if st2, _ := fakeStats(fe2); st2 != 0 {
		t.Fatalf("fe2 must stay unstarted before Reload, startCalls=%d", st2)
	}

	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if _, sh1 := fakeStats(fe1); sh1 != 1 {
		t.Fatalf("Reload must shut down idle fe1, shutdowns=%d", sh1)
	}
	if _, shOps := fakeStats(ops1); shOps != 1 {
		t.Fatalf("Reload must shut down idle ops1, shutdowns=%d", shOps)
	}
	if n := readNotice(t, v); n.Code != "config_reloaded" || n.Kind != engine.NoticeSuccess {
		t.Fatalf("expected config_reloaded notice, got %+v", n)
	}

	if !v.SubmitInput("after reload") {
		t.Fatal("SubmitInput after Reload failed")
	}
	waitRoomIdle(t, gw, v.key.SessionID)
	if st2, _ := fakeStats(fe2); st2 != 1 || len(fe2.startedCfgs) != 1 || fe2.startedCfgs[0].Model.Model != "disk-edited-model" {
		t.Fatalf("Reload did not rebuild main with disk model: startCalls=%d cfgs=%+v", st2, fe2.startedCfgs)
	}

	// 磁盘写入非法 JSON 时 Reload 返回错误、发出 config_reload_failed 告警并保留在跑实例
	if err := os.WriteFile(cfgPath, []byte(`{invalid`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload(""); err == nil {
		t.Fatal("Reload with invalid json must fail")
	}
	if _, sh2 := fakeStats(fe2); sh2 != 0 {
		t.Fatalf("invalid Reload must not shut down fe2, shutdowns=%d", sh2)
	}
	if n := readNotice(t, v); n.Code != "config_reload_failed" || n.Kind != engine.NoticeWarning {
		t.Fatalf("expected config_reload_failed warning notice, got %+v", n)
	}
	if !v.SubmitInput("continue after bad reload") {
		t.Fatal("SubmitInput after failed Reload failed")
	}
	waitRoomIdle(t, gw, v.key.SessionID)

	// 恢复合法磁盘文件并启动 ops2，验证不存在的目标 Agent 重载不改快照、不驱逐已有实例
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, "ops")
	if err := gw.Reload("nonexistent"); err == nil {
		t.Fatal("Reload(nonexistent) must return error")
	}
	if n := readNotice(t, v); n.Code != "agent_unknown" || n.Params["id"] != "nonexistent" {
		t.Fatalf("expected agent_unknown(nonexistent), got %+v", n)
	}
	if _, sh2 := fakeStats(fe2); sh2 != 0 {
		t.Fatal("unknown agent reload must not shut down fe2")
	}
	if _, shOps2 := fakeStats(ops2); shOps2 != 0 {
		t.Fatal("unknown agent reload must not shut down ops2")
	}
	if snap := store.Snapshot(); snap == nil || snap.Models[DefaultModelPreset].Model != "disk-edited-model" {
		t.Fatalf("unknown agent reload must preserve store snapshot, got %+v", snap)
	}
}

func TestReloadRejectedWhileTargetAgentBusy(t *testing.T) {
	// 场景 1：显式 Reload 后，下一轮 Submit 惰性拉起并运行在 newEng 上
	oldEng := newFakeEngine()
	newEng := newFakeEngine()
	oldRuns, newRuns := 0, 0
	oldEng.runHandler = func(context.Context, engine.TurnRequest, engine.EngineSink) engine.TurnOutcome {
		oldRuns++
		return engine.TurnOutcomeCompleted
	}
	newEntered := make(chan struct{})
	newRelease := make(chan struct{})
	newEng.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		newRuns++
		close(newEntered)
		select {
		case <-newRelease:
			return engine.TurnOutcomeCompleted
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		}
	}
	thirdEng := newFakeEngine()

	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-sr"
	cfg.Models[DefaultModelPreset] = m
	store, _ := newTestConfigStore(t, cfg)

	idx := 0
	list := []*fakeEngine{oldEng, newEng, thirdEng}
	gw := New(Options{
		Store: store,
		EngineFactory: func(string, EngineOptions) Engine {
			fe := list[idx]
			idx++
			return fe
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)

	store.opts.WorkDir = "/ws-2"
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if _, shOld := fakeStats(oldEng); shOld != 1 {
		t.Fatalf("idle oldEng must shut down on Reload, shutdowns=%d", shOld)
	}

	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-sr", SessionID: "s-reload"}
	reqID, _, ok := gw.Submit(key, "hi")
	if !ok {
		t.Fatal("Submit failed")
	}
	<-newEntered
	if oldRuns != 0 || newRuns != 1 {
		t.Fatalf("expected run on rebuilt engine, got oldRuns=%d newRuns=%d", oldRuns, newRuns)
	}

	// 场景 2：在途运行期间显式 Reload(agent) 与 Reload("") 均被拒绝并保留 activeEngine；中断空闲后可正常 Reload
	store.opts.WorkDir = "/ws-3"
	for _, target := range []string{testAgentID, ""} {
		if err := gw.Reload(target); err == nil {
			t.Fatalf("mid-turn Reload(%q) must return busy error", target)
		}
		if n := readNotice(t, openTestView(gw, key.SessionID)); n.Kind != engine.NoticeWarning || n.Code != "busy_reload" || n.Params["agents"] != testAgentID {
			t.Fatalf("notice after busy Reload(%q) = %+v, want warning busy_reload(%s)", target, n, testAgentID)
		}
	}
	if _, shNew := fakeStats(newEng); shNew != 0 {
		t.Fatalf("busy newEng must not shut down on rejected Reload, got %d", shNew)
	}
	gw.mu.Lock()
	active := gw.activeEngineLocked(testAgentID)
	gw.mu.Unlock()
	if active != newEng {
		t.Fatalf("rejected mid-turn Reload must leave active=newEng, got active=%v", active == newEng)
	}

	if _, ok := gw.InterruptAndDrainQueued(key); !ok {
		t.Fatal("InterruptAndDrainQueued must succeed on running engine")
	}
	waitKeyIdle(t, gw, key)

	newEng.mu.Lock()
	cancelled := append([]string(nil), newEng.cancelledIDs...)
	newEng.mu.Unlock()
	if len(cancelled) != 1 || cancelled[0] != reqID {
		t.Fatalf("InterruptKey must cancel active engine (%q), got newEng=%v thirdEng=%v",
			reqID, cancelled, thirdEng.cancelledIDs)
	}

	if err := gw.Reload(testAgentID); err != nil {
		t.Fatalf("idle Reload(%s) after interrupt: %v", testAgentID, err)
	}
	if _, shNew := fakeStats(newEng); shNew != 1 {
		t.Fatalf("idle newEng must shut down after Reload, got %d", shNew)
	}
}

func TestGatewayAgentSlotPrunedOnDeleteAfterReloadAndFlight(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-prune"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ephemeral"] = AgentConfig{Name: "Ephemeral", Model: DefaultModelPreset}
	store, _ := newTestConfigStore(t, cfg)

	mainEng := newFakeEngine()
	ephEng := newFakeEngine()
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	ephEng.startHook = func(_ context.Context, _ *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
		close(startEntered)
		<-releaseStart
		return engine.RuntimeInfo{Model: "eph-model"}, nil, nil
	}

	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			if agentID == "ephemeral" {
				return ephEng
			}
			return mainEng
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	// 1. ephemeral 在途 Start 期间删档并发 Reload("")，完成后槽位不得残留空壳。
	errCh := make(chan error, 1)
	go func() {
		_, err := gw.ensureAgent(context.Background(), "ephemeral")
		errCh <- err
	}()
	select {
	case <-startEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ephemeral start")
	}

	if err := os.RemoveAll(agentDir(store.configDir(), "ephemeral")); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload after removing ephemeral: %v", err)
	}
	// Reload 时 starting 尚在途，允许暂留槽位防止并发竞态；放行 Start 后必须清理干净。
	close(releaseStart)
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected removed ephemeral start to fail")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ephemeral ensureAgent exit")
	}

	gw.mu.Lock()
	_, ephExists := gw.agents["ephemeral"]
	gw.mu.Unlock()
	if ephExists {
		t.Fatal("removed agent slot must be pruned once in-flight Start finishes")
	}

	// 2. 已运行过的空闲 Agent 被删档并 Reload("")，应立刻淘汰且不留空槽，同时主 Agent 仍正常。
	mustEnsureAgent(t, gw, testAgentID)
	gw.mu.Lock()
	_, mainExists := gw.agents[testAgentID]
	gw.mu.Unlock()
	if !mainExists {
		t.Fatal("expected main slot to exist while active")
	}

	cfgDir := store.configDir()
	// 增加第二个临时 Agent 后删除 main，确保目录扫描仍有有效 Agent 可通过 Reload。
	if _, err := gw.CreateAgent("Backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(agentDir(cfgDir, testAgentID)); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload after removing main: %v", err)
	}

	gw.mu.Lock()
	_, mainStillExists := gw.agents[testAgentID]
	gw.mu.Unlock()
	if mainStillExists {
		t.Fatal("idle removed agent slot must be pruned immediately on Reload")
	}
}

func TestReloadAndModelPresetBusyScopeIsolation(t *testing.T) {
	mainEng := newFakeEngine()
	opsEng := newFakeEngine()
	peerEng := newFakeEngine()
	entered := make(chan struct{})
	release := make(chan struct{})
	mainEng.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		close(entered)
		select {
		case <-release:
			return engine.TurnOutcomeCompleted
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		}
	}

	cfg := &GatewayConfig{
		Models: map[string]config.Model{
			DefaultModelPreset: {
				Model:         "gpt-a",
				BaseURL:       "https://a.example.com",
				APIKey:        "sk-a",
				APIType:       config.APITypeOpenAI,
				ContextWindow: 128000,
			},
			"fast": {
				Model:         "gpt-b",
				BaseURL:       "https://b.example.com",
				APIKey:        "sk-b",
				APIType:       config.APITypeOpenAI,
				ContextWindow: 64000,
			},
		},
		Agents: map[string]AgentConfig{
			"main": {Name: "Main", Model: DefaultModelPreset},
			"peer": {Name: "Peer", Model: DefaultModelPreset},
			"ops":  {Name: "Ops", Model: "fast"},
		},
	}
	store, _ := newTestConfigStore(t, cfg)
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			switch agentID {
			case "main":
				return mainEng
			case "ops":
				return opsEng
			default:
				return peerEng
			}
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	mustEnsureAgent(t, gw, "ops")

	mainKey := api.SessionKey{AgentID: "main", UserID: "uid-iso", SessionID: "s-main"}
	if _, _, ok := gw.Submit(mainKey, "hold main"); !ok {
		t.Fatal("Submit on main failed")
	}
	<-entered

	// 1. 同级空闲 Agent ops 可在 main 运行期间独立 /reload 与编辑其独享预设 "fast"。
	if err := gw.Reload("ops"); err != nil {
		t.Fatalf("Reload(ops) while main busy: %v", err)
	}
	if _, shOps := fakeStats(opsEng); shOps != 1 {
		t.Fatalf("idle opsEng shutdowns after Reload(ops) = %d, want 1", shOps)
	}
	if _, shMain := fakeStats(mainEng); shMain != 0 {
		t.Fatalf("Reload(ops) must not touch busy mainEng: sh=%d", shMain)
	}

	// 2. /reload all 在任意 Agent 运行中均被拒绝并报告运行中 Agent 名。
	if err := gw.Reload(""); err == nil {
		t.Fatal("Reload(\"\") while main busy must fail")
	}
	if n := readNotice(t, openTestView(gw, mainKey.SessionID)); n.Kind != engine.NoticeWarning || n.Code != "busy_reload" || n.Params["agents"] != "main" {
		t.Fatalf("notice after busy Reload(\"\") = %+v, want warning busy_reload(main)", n)
	}

	if err := gw.SaveModelPreset("ops", "fast", map[string]string{
		"model":   "gpt-b-v2",
		"baseurl": "https://b.example.com",
		"apikey":  "sk-b2",
		"apitype": config.APITypeOpenAI,
	}, false); err != nil {
		t.Fatalf("SaveModelPreset(ops, fast) while main busy: %v", err)
	}
	if got := store.Snapshot().Models["fast"].Model; got != "gpt-b-v2" {
		t.Fatalf("fast preset after SaveModelPreset(ops, fast) = %q, want gpt-b-v2", got)
	}

	// 3. peer 与运行中的 main 共享 "default" 预设：即使 peer 自身空闲，编辑 "default" 也必须被拒绝且不改磁盘。
	if err := gw.SaveModelPreset("peer", DefaultModelPreset, map[string]string{
		"model":   "gpt-a-mutated",
		"baseurl": "https://a.example.com",
		"apikey":  "sk-a2",
		"apitype": config.APITypeOpenAI,
	}, false); err == nil {
		t.Fatal("SaveModelPreset(default) sharing preset with running main must fail")
	}
	if n := readNotice(t, openTestView(gw, mainKey.SessionID)); n.Kind != engine.NoticeWarning || n.Code != "busy_model" || n.Params["agents"] != "main" {
		t.Fatalf("notice after shared-preset busy SaveModelPreset(default) = %+v, want warning busy_model(main)", n)
	}
	if got := store.Snapshot().Models[DefaultModelPreset].Model; got != "gpt-a" {
		t.Fatalf("rejected SaveModelPreset(default) must leave disk preset intact, got %q", got)
	}

	// 4. main 结束后再次更新共享预设并执行 /reload all，应全部成功。
	close(release)
	waitKeyIdle(t, gw, mainKey)

	if err := gw.SaveModelPreset("peer", DefaultModelPreset, map[string]string{
		"model":   "gpt-a-v2",
		"baseurl": "https://a.example.com",
		"apikey":  "sk-a2",
		"apitype": config.APITypeOpenAI,
	}, false); err != nil {
		t.Fatalf("SaveModelPreset(peer, default) after main idle: %v", err)
	}
	if got := store.Snapshot().Models[DefaultModelPreset].Model; got != "gpt-a-v2" {
		t.Fatalf("default preset after idle SaveModelPreset = %q, want gpt-a-v2", got)
	}
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload(\"\") after main idle: %v", err)
	}
}

func TestGatewayModelsSwitchAddEditHotSwap(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, DefaultConfigFile)
	cfg := &GatewayConfig{
		Models: map[string]config.Model{
			DefaultModelPreset: {
				Model:         "deepseek-reasoner",
				BaseURL:       "https://api.deepseek.com",
				APIKey:        "sk-ds",
				APIType:       config.APITypeOpenAI,
				ContextWindow: 1000000,
			},
			"claude": {
				Model:         "claude-sonnet-4-6",
				BaseURL:       "https://api.anthropic.com",
				APIKey:        "sk-ant",
				APIType:       config.APITypeAnthropic,
				AuthHeader:    "X-Custom-Auth",
				ContextWindow: 200000,
				Vision:        true,
			},
		},
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(dir, "main", AgentConfig{Name: "Main", Model: DefaultModelPreset}); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(dir, "ops", AgentConfig{Name: "Ops", Model: "claude"}); err != nil {
		t.Fatal(err)
	}

	engines := map[string]*fakeEngine{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	store := NewConfigStore(StoreOptions{ConfigPath: cfgPath, WorkDir: dir, OutputDir: filepath.Join(dir, "out")})
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			fe := newFakeEngine()
			fe.startInfo.Model = ""
			if agentID == "main" {
				fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
					close(entered)
					<-release
					return engine.TurnOutcomeCompleted
				}
			}
			mu.Lock()
			engines[agentID] = fe
			mu.Unlock()
			return fe
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// 1. Models 按预设名排序、正确标注 current、且不泄漏 apikey/baseurl/auth_header。
	items := gw.Models("main")
	if len(items) != 2 || items[0].Preset != "claude" || items[0].Model != "claude-sonnet-4-6" || items[0].APIType != config.APITypeAnthropic || items[0].ContextWindow != 200000 || !items[0].Vision || items[0].Current ||
		items[1].Preset != "default" || !items[1].Current {
		t.Fatalf("unexpected Models items: %+v", items)
	}

	// 2. ModelPresetFields 精准返回指定预设的 7 字段。
	fields, ok := gw.ModelPresetFields("claude")
	if !ok || fields["model"] != "claude-sonnet-4-6" || fields["vision"] != "true" {
		t.Fatalf("unexpected ModelPresetFields: %+v (ok=%v)", fields, ok)
	}

	// 启动 main 与 ops 两个 Engine，以便验证热换不断旧 Engine。
	vMain := openTestView(gw, "s-main")
	if _, ok := waitStartupInfo(t, vMain); !ok {
		t.Fatal("main failed to warm up")
	}
	vOps := testView{gw: gw, key: api.SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "s-ops"}}
	if _, ok := waitStartupInfo(t, vOps); !ok {
		t.Fatal("ops failed to warm up")
	}

	// 3. SwitchModel(main -> claude)：写回 agents/main/agent.json，并原地热换 main Engine（不 Shutdown）。
	if err := gw.SwitchModel("main", "claude"); err != nil {
		t.Fatalf("SwitchModel(main, claude): %v", err)
	}
	agMain, err := loadAgentManifest(agentManifestPath(dir, "main"))
	if err != nil || agMain.Model != "claude" {
		t.Fatalf("agent.json after SwitchModel = %+v (err=%v), want model=claude", agMain, err)
	}
	mu.Lock()
	mainEng := engines["main"]
	opsEng := engines["ops"]
	mu.Unlock()
	if _, sh := fakeStats(mainEng); sh != 0 {
		t.Fatalf("SwitchModel must hot-swap without shutdown, got shutdowns=%d", sh)
	}
	mainEng.mu.Lock()
	gotUpdates := append([]config.Model(nil), mainEng.updatedModels...)
	mainEng.mu.Unlock()
	if len(gotUpdates) != 1 || gotUpdates[0].Model != "claude-sonnet-4-6" {
		t.Fatalf("mainEng updatedModels = %+v, want claude-sonnet-4-6", gotUpdates)
	}
	if info, ok := gw.StartupInfo("main", "s-main"); !ok || info.Model != "claude-sonnet-4-6" {
		t.Fatalf("StartupInfo after SwitchModel = (%+v, %v)", info, ok)
	}

	// 未知预设必须报错并推 model_unknown 警告。
	if err := gw.SwitchModel("main", "missing"); err == nil {
		t.Fatal("SwitchModel with unknown preset must fail")
	}
	if n := readNotice(t, vMain); n.Kind != engine.NoticeWarning || n.Code != "model_unknown" {
		t.Fatalf("notice after unknown preset = %+v", n)
	}

	// 4. 编辑共享预设 claude（同时被 main 和 ops 使用）：两个已启动 Engine 均原地热换且保留 auth_header。
	if err := gw.SaveModelPreset("main", "claude", map[string]string{
		"model":            "claude-opus-4-6",
		"baseurl":          "https://api.anthropic.com",
		"apikey":           "sk-ant-2",
		"apitype":          config.APITypeAnthropic,
		"contextwindow":    "200000",
		"reasoning_effort": "max",
		"vision":           "true",
	}, false); err != nil {
		t.Fatalf("SaveModelPreset(edit claude): %v", err)
	}
	if got := store.Snapshot().Models["claude"].AuthHeader; got != "X-Custom-Auth" {
		t.Fatalf("edit preset must preserve auth_header, got %q", got)
	}
	if _, shM := fakeStats(mainEng); shM != 0 {
		t.Fatalf("edit preset must not shutdown mainEng, got %d", shM)
	}
	if _, shO := fakeStats(opsEng); shO != 0 {
		t.Fatalf("edit preset must not shutdown opsEng, got %d", shO)
	}
	opsEng.mu.Lock()
	opsUpdates := append([]config.Model(nil), opsEng.updatedModels...)
	opsEng.mu.Unlock()
	if len(opsUpdates) != 1 || opsUpdates[0].Model != "claude-opus-4-6" {
		t.Fatalf("opsEng updatedModels after shared edit = %+v, want claude-opus-4-6", opsUpdates)
	}

	// 5. 新增预设（禁止重名，合法名落盘 gateway.json + 自动切换当前 Agent main + 热换）。
	if err := gw.SaveModelPreset("main", "claude", map[string]string{
		"model":   "dup",
		"baseurl": "https://x.example.com",
		"apikey":  "sk-x",
		"apitype": config.APITypeOpenAI,
	}, true); err == nil {
		t.Fatal("SaveModelPreset(isNew=true) with duplicate preset must fail")
	}
	if err := gw.SaveModelPreset("main", "gpt4o", map[string]string{
		"model":         "gpt-4o",
		"baseurl":       "https://api.openai.com/v1",
		"apikey":        "sk-oai",
		"apitype":       config.APITypeOpenAI,
		"contextwindow": "128000",
		"vision":        "true",
	}, true); err != nil {
		t.Fatalf("SaveModelPreset(add gpt4o): %v", err)
	}
	agMain, err = loadAgentManifest(agentManifestPath(dir, "main"))
	if err != nil || agMain.Model != "gpt4o" {
		t.Fatalf("agent.json after add+auto-switch = %+v (err=%v), want model=gpt4o", agMain, err)
	}
	if info, ok := gw.StartupInfo("main", "s-main"); !ok || info.Model != "gpt-4o" {
		t.Fatalf("StartupInfo after add+auto-switch = (%+v, %v)", info, ok)
	}

	// 6. main 运行中拒绝 SwitchModel 与 SaveModelPreset(isNew=true / edit gpt4o)，不污染磁盘。
	if !vMain.SubmitInput("busy turn") {
		t.Fatal("SubmitInput failed")
	}
	<-entered
	if err := gw.SwitchModel("main", "default"); err == nil {
		t.Fatal("SwitchModel while running must be rejected")
	}
	if n := readNotice(t, vMain); n.Kind != engine.NoticeWarning || n.Code != "busy_model" {
		t.Fatalf("notice after busy SwitchModel = %+v", n)
	}
	if err := gw.SaveModelPreset("main", "new-while-busy", map[string]string{
		"model":   "x",
		"baseurl": "https://x.example.com",
		"apikey":  "sk-x",
		"apitype": config.APITypeOpenAI,
	}, true); err == nil {
		t.Fatal("SaveModelPreset(add) while target agent running must be rejected")
	}
	if _, exists := store.Snapshot().Models["new-while-busy"]; exists {
		t.Fatal("rejected add must not persist new preset to disk")
	}
	close(release)
	waitRoomIdle(t, gw, "s-main")
}
