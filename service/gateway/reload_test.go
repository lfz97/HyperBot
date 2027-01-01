package gateway

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/tool"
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

	// 外部写入模型变更，Submit 不得自动重载，需显式调用 Reload("")
	extStore := NewConfigStore(StoreOptions{DBPath: cfgPath, HomeDir: store.homeDir()})
	defer func() { _ = extStore.Close() }()
	dm := store.Snapshot().Models[DefaultModelPreset]
	dm.Model = "disk-edited-model"
	if _, err := extStore.SaveModel(DefaultModelPreset, dm); err != nil {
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

	// observability.json 写入非法 JSON 时 Reload 返回错误、发出 config_reload_failed 告警并保留在跑实例
	obsPath := layout.NewHome(store.homeDir()).ObservabilityConfig()
	if err := os.MkdirAll(filepath.Dir(obsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(obsPath, []byte(`{invalid`), 0o600); err != nil {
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

	// 恢复合法配置并启动 ops2，验证不存在的目标 Agent 重载不改快照、不驱逐已有实例
	if err := os.Remove(obsPath); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, "ops")
	if err := gw.Reload("nonexistent"); err == nil {
		t.Fatal("Reload(nonexistent) must return error")
	}
	if n := readNotice(t, v); n.Code != "agent_unknown" || n.Params[api.NoticeParamAgentID] != "nonexistent" {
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

	extStore := NewConfigStore(StoreOptions{DBPath: store.DBPath(), HomeDir: store.homeDir()})
	defer func() { _ = extStore.Close() }()
	if _, err := extStore.DeleteAgent("ephemeral"); err != nil {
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

	// 2. 已运行过的空闲 Agent 被删除并 Reload("")，应立刻淘汰且不留空槽，同时主 Agent 仍正常。
	mustEnsureAgent(t, gw, testAgentID)
	gw.mu.Lock()
	_, mainExists := gw.agents[testAgentID]
	gw.mu.Unlock()
	if !mainExists {
		t.Fatal("expected main slot to exist while active")
	}

	// 增加第二个临时 Agent 后删除 main，确保 DB 中仍有有效 Agent 可通过 Reload。
	if _, err := gw.CreateAgent("Backup"); err != nil {
		t.Fatal(err)
	}
	if _, err := extStore.DeleteAgent(testAgentID); err != nil {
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

type trackedToolSet struct {
	name   string
	kind   string
	mu     sync.Mutex
	closes int
}

func (s *trackedToolSet) Name() string                      { return s.name }
func (s *trackedToolSet) Tools(context.Context) []tool.Tool { return nil }
func (s *trackedToolSet) Close() error {
	s.mu.Lock()
	s.closes++
	s.mu.Unlock()
	return nil
}
func (s *trackedToolSet) closeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

func unwrapTracked(ts tool.ToolSet) *trackedToolSet {
	if u, ok := ts.(interface{ Unwrap() tool.ToolSet }); ok {
		ts = u.Unwrap()
	}
	if t, ok := ts.(*trackedToolSet); ok {
		return t
	}
	return nil
}

type trackedBrokerBuild struct {
	servers []string
	tools   []tool.Tool
}

type poolTracker struct {
	mu      sync.Mutex
	pool    *toolsets.ToolPool
	execs   []*trackedToolSet
	brokers []trackedBrokerBuild
}

func newPoolTracker() *poolTracker {
	pt := &poolTracker{}
	pt.pool = toolsets.NewPoolWithOptions(toolsets.PoolOptions{
		NewLocalExec: func(_, _ string) tool.ToolSet {
			ts := &trackedToolSet{name: "localexec", kind: "localexec"}
			pt.mu.Lock()
			pt.execs = append(pt.execs, ts)
			pt.mu.Unlock()
			return ts
		},
		NewMCPBroker: func(mcps []toolsets.NamedMCP) []tool.Tool {
			tools := toolsets.MCPBrokerTools(mcps)
			ids := make([]string, len(mcps))
			for i, m := range mcps {
				ids[i] = m.ID
			}
			pt.mu.Lock()
			pt.brokers = append(pt.brokers, trackedBrokerBuild{servers: ids, tools: tools})
			pt.mu.Unlock()
			return tools
		},
	})
	return pt
}

func (pt *poolTracker) brokerCount() int {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	return len(pt.brokers)
}

func (pt *poolTracker) totalCloses(list []*trackedToolSet) int {
	total := 0
	for _, ts := range list {
		total += ts.closeCount()
	}
	return total
}

func TestGatewayModelsSwitchAddEditHotSwap(t *testing.T) {
	dir := t.TempDir()
	home := layout.DefaultHome(dir)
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
		MCPs: map[string]config.MCPServer{
			"docs": {Type: config.MCPTypeStreamableHTTP, Endpoint: "https://mcp.example.com", Enabled: true},
			"fs":   {Type: config.MCPTypeStdin, Command: "mcp-fs", Enabled: true},
		},
		Agents: map[string]AgentConfig{
			"main": {Name: "Main", Model: DefaultModelPreset, MCPs: []string{"docs"}},
			"ops":  {Name: "Ops", Model: "claude", MCPs: []string{"fs"}},
		},
	}

	tracker := newPoolTracker()
	engines := map[string]*fakeEngine{}
	borrowed := map[string]toolsets.AgentTools{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	store := NewConfigStore(StoreOptions{DBPath: home.GatewayDB(), HomeDir: home.Dir(), WorkDir: dir, OutputDir: filepath.Join(dir, "out")})
	t.Cleanup(func() { _ = store.Close() })
	seedGatewayStore(t, store, cfg)
	gw := New(Options{
		Store:    store,
		ToolPool: tracker.pool,
		EngineFactory: func(agentID string, eo EngineOptions) Engine {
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
			borrowed[agentID] = eo.BorrowedTools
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

	// 启动 main 与 ops 两个 Engine，记录其借用的底层有状态工具指针。
	vMain := openTestView(gw, "s-main")
	if _, ok := waitStartupInfo(t, vMain); !ok {
		t.Fatal("main failed to warm up")
	}
	vOps := testView{gw: gw, key: api.SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "s-ops"}}
	if _, ok := waitStartupInfo(t, vOps); !ok {
		t.Fatal("ops failed to warm up")
	}
	mu.Lock()
	mainEng1 := engines["main"]
	opsEng1 := engines["ops"]
	mainBt1 := borrowed["main"]
	opsBt1 := borrowed["ops"]
	mu.Unlock()
	if len(mainBt1.MCPTools) != 4 || !slices.Equal(mainBt1.MCPServers, []string{"docs"}) ||
		len(opsBt1.MCPTools) != 4 || !slices.Equal(opsBt1.MCPServers, []string{"fs"}) {
		t.Fatalf("expected borrowed MCP broker tools, got main=%+v ops=%+v", mainBt1, opsBt1)
	}
	mainExec1 := unwrapTracked(mainBt1.MainLocalExec)
	mainWorker1 := unwrapTracked(mainBt1.WorkerLocalExec)
	opsExec1 := unwrapTracked(opsBt1.MainLocalExec)
	opsWorker1 := unwrapTracked(opsBt1.WorkerLocalExec)
	brokersBeforeHotSwap := tracker.brokerCount()

	// 3. SwitchModel(main -> claude)：写回 gateway.db，驱逐旧轻壳并在重建时复用同一组池化工具（0 close，0 broker 重建）。
	if err := gw.SwitchModel("main", "claude"); err != nil {
		t.Fatalf("SwitchModel(main, claude): %v", err)
	}
	agMain, okMain := store.Snapshot().Agents["main"]
	if !okMain || agMain.Model != "claude" {
		t.Fatalf("agent main after SwitchModel = %+v (ok=%v), want model=claude", agMain, okMain)
	}
	if _, sh := fakeStats(mainEng1); sh != 1 {
		t.Fatalf("SwitchModel must evict old engine shell, got shutdowns=%d", sh)
	}
	if info, ok := waitStartupInfo(t, vMain); !ok || info.Model != "claude-sonnet-4-6" {
		t.Fatalf("StartupInfo after SwitchModel = (%+v, %v)", info, ok)
	}
	mu.Lock()
	mainEng2 := engines["main"]
	mainBt2 := borrowed["main"]
	mu.Unlock()
	if mainEng2 == mainEng1 {
		t.Fatal("SwitchModel must rebuild a new Engine shell")
	}
	if unwrapTracked(mainBt2.MainLocalExec) != mainExec1 || unwrapTracked(mainBt2.WorkerLocalExec) != mainWorker1 ||
		!slices.Equal(mainBt2.MCPTools, mainBt1.MCPTools) || !slices.Equal(mainBt2.MCPServers, mainBt1.MCPServers) {
		t.Fatal("SwitchModel must reuse pooled localexec and MCP broker tools")
	}
	if mainExec1.closeCount() != 0 || mainWorker1.closeCount() != 0 || tracker.brokerCount() != brokersBeforeHotSwap {
		t.Fatalf("SwitchModel must not close localexec or rebuild broker: main=%d worker=%d brokers=%d->%d",
			mainExec1.closeCount(), mainWorker1.closeCount(), brokersBeforeHotSwap, tracker.brokerCount())
	}

	// 未知预设必须报错并推 model_unknown 警告。
	if err := gw.SwitchModel("main", "missing"); err == nil {
		t.Fatal("SwitchModel with unknown preset must fail")
	}
	if n := readNotice(t, vMain); n.Kind != engine.NoticeWarning || n.Code != "model_unknown" {
		t.Fatalf("notice after unknown preset = %+v", n)
	}

	// 4. 编辑共享预设 claude（同时被 main 和 ops 使用）：两个轻壳均驱逐重建，保留 auth_header 与全部池化工具。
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
	if _, shM := fakeStats(mainEng2); shM != 1 {
		t.Fatalf("edit preset must evict mainEng2, got %d", shM)
	}
	if _, shO := fakeStats(opsEng1); shO != 1 {
		t.Fatalf("edit preset must evict opsEng1, got %d", shO)
	}
	if info, ok := waitStartupInfo(t, vMain); !ok || info.Model != "claude-opus-4-6" {
		t.Fatalf("main StartupInfo after shared edit = (%+v, %v)", info, ok)
	}
	if info, ok := waitStartupInfo(t, vOps); !ok || info.Model != "claude-opus-4-6" {
		t.Fatalf("ops StartupInfo after shared edit = (%+v, %v)", info, ok)
	}
	mu.Lock()
	mainEng3 := engines["main"]
	opsBt2 := borrowed["ops"]
	mu.Unlock()
	if unwrapTracked(opsBt2.MainLocalExec) != opsExec1 || unwrapTracked(opsBt2.WorkerLocalExec) != opsWorker1 ||
		!slices.Equal(opsBt2.MCPTools, opsBt1.MCPTools) || !slices.Equal(opsBt2.MCPServers, opsBt1.MCPServers) {
		t.Fatal("shared preset edit must reuse ops pooled localexec and MCP broker tools")
	}
	if tracker.totalCloses(tracker.execs) != 0 || tracker.brokerCount() != brokersBeforeHotSwap {
		t.Fatalf("shared preset edit must close 0 localexec and rebuild 0 brokers, got exec=%d brokers=%d->%d",
			tracker.totalCloses(tracker.execs), brokersBeforeHotSwap, tracker.brokerCount())
	}

	// 5. 新增预设（禁止重名，合法名落盘 gateway.db + 自动切换当前 Agent main + 重建轻壳并复用工具）。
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
	agMain, okMain = store.Snapshot().Agents["main"]
	if !okMain || agMain.Model != "gpt4o" {
		t.Fatalf("agent main after add+auto-switch = %+v (ok=%v), want model=gpt4o", agMain, okMain)
	}
	if _, shM := fakeStats(mainEng3); shM != 1 {
		t.Fatalf("add+auto-switch must evict mainEng3, got %d", shM)
	}
	if info, ok := waitStartupInfo(t, vMain); !ok || info.Model != "gpt-4o" {
		t.Fatalf("StartupInfo after add+auto-switch = (%+v, %v)", info, ok)
	}
	mu.Lock()
	mainBt4 := borrowed["main"]
	mu.Unlock()
	if unwrapTracked(mainBt4.MainLocalExec) != mainExec1 || unwrapTracked(mainBt4.WorkerLocalExec) != mainWorker1 ||
		!slices.Equal(mainBt4.MCPTools, mainBt1.MCPTools) || !slices.Equal(mainBt4.MCPServers, mainBt1.MCPServers) {
		t.Fatal("add+auto-switch must reuse main pooled tools")
	}
	if tracker.totalCloses(tracker.execs) != 0 || tracker.brokerCount() != brokersBeforeHotSwap {
		t.Fatalf("add+auto-switch must close 0 localexec and rebuild 0 brokers, got exec=%d brokers=%d->%d",
			tracker.totalCloses(tracker.execs), brokersBeforeHotSwap, tracker.brokerCount())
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

func TestGatewayToolPoolLifecycleAcrossReloadAndDelete(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-pool"
	cfg.Models[DefaultModelPreset] = m
	cfg.MCPs = map[string]config.MCPServer{
		"keep-http":  {Type: config.MCPTypeStreamableHTTP, Endpoint: "https://keep.example.com", Enabled: true},
		"drop-http":  {Type: config.MCPTypeStreamableHTTP, Endpoint: "https://drop.example.com", Enabled: true},
		"edit-stdin": {Type: config.MCPTypeStdin, Command: "mcp-a", Args: []string{"--v1"}, Enabled: true},
		"temp-http":  {Type: config.MCPTypeStreamableHTTP, Endpoint: "https://temp.example.com", Enabled: true},
	}
	cfg.Agents["main"] = AgentConfig{
		Name:  "Main",
		Model: DefaultModelPreset,
		MCPs:  []string{"keep-http", "drop-http", "edit-stdin"},
	}
	cfg.Agents["temp"] = AgentConfig{
		Name:  "Temp",
		Model: DefaultModelPreset,
		MCPs:  []string{"keep-http", "temp-http"},
	}
	store, _ := newTestConfigStore(t, cfg)
	homeDir := store.homeDir()

	tracker := newPoolTracker()
	var mu sync.Mutex
	borrowed := map[string]toolsets.AgentTools{}
	tempEntered := make(chan struct{})
	tempRelease := make(chan struct{})

	gw := New(Options{
		Store:    store,
		ToolPool: tracker.pool,
		EngineFactory: func(agentID string, eo EngineOptions) Engine {
			fe := newFakeEngine()
			if agentID == "temp" {
				fe.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
					close(tempEntered)
					<-tempRelease
					return engine.TurnOutcomeCompleted
				}
			}
			mu.Lock()
			borrowed[agentID] = eo.BorrowedTools
			mu.Unlock()
			return fe
		},
	})
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	mustEnsureAgent(t, gw, "main")
	mustEnsureAgent(t, gw, "temp")

	mu.Lock()
	mainBt1 := borrowed["main"]
	tempBt1 := borrowed["temp"]
	mu.Unlock()
	mainExec1 := unwrapTracked(mainBt1.MainLocalExec)
	mainWorker1 := unwrapTracked(mainBt1.WorkerLocalExec)
	tempExec1 := unwrapTracked(tempBt1.MainLocalExec)
	tempWorker1 := unwrapTracked(tempBt1.WorkerLocalExec)

	// 0. 两个 Agent 引用同一个 mcp_servers ID "keep-http"，各自拥有完全独立的池（localexec + MCP broker）。
	if mainExec1 == tempExec1 || mainWorker1 == tempWorker1 ||
		len(mainBt1.MCPTools) != 4 || len(tempBt1.MCPTools) != 4 || mainBt1.MCPTools[0] == tempBt1.MCPTools[0] {
		t.Fatal("distinct agents referencing the same MCP ID must have isolated pool instances")
	}
	if !slices.Equal(mainBt1.MCPServers, []string{"keep-http", "drop-http", "edit-stdin"}) ||
		!slices.Equal(tempBt1.MCPServers, []string{"keep-http", "temp-http"}) {
		t.Fatalf("unexpected initial MCPServers: main=%v temp=%v", mainBt1.MCPServers, tempBt1.MCPServers)
	}

	extStore := NewConfigStore(StoreOptions{DBPath: store.DBPath(), HomeDir: homeDir})
	t.Cleanup(func() { _ = extStore.Close() })

	// 1. 仅改显示名并在 mcp_servers 新增 1 个 MCP 挂到 main：Reload 复用 localexec 且不提前重建 broker，直到再次启动。
	if _, err := extStore.UpsertMCPServer("added-http", func(_ *config.MCPServer, _ bool) (config.MCPServer, error) {
		return config.MCPServer{Type: config.MCPTypeStreamableHTTP, Endpoint: "https://added.example.com", Enabled: true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := extStore.PatchAgent("main", func(ag *AgentConfig) error {
		ag.Name = "Main Renamed"
		ag.MCPs = append(slices.Clone(ag.MCPs), "added-http")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	beforeReload1Brokers := tracker.brokerCount()
	if err := gw.Reload("main"); err != nil {
		t.Fatalf("Reload(main add mcp): %v", err)
	}
	if mainExec1.closeCount() != 0 || mainWorker1.closeCount() != 0 || tracker.brokerCount() != beforeReload1Brokers {
		t.Fatal("Reload adding MCP must keep localexec alive and not eagerly rebuild MCP broker")
	}

	mustEnsureAgent(t, gw, "main")
	mu.Lock()
	mainBt2 := borrowed["main"]
	mu.Unlock()
	if unwrapTracked(mainBt2.MainLocalExec) != mainExec1 || unwrapTracked(mainBt2.WorkerLocalExec) != mainWorker1 ||
		len(mainBt2.MCPTools) != 4 || mainBt2.MCPTools[0] == mainBt1.MCPTools[0] ||
		!slices.Equal(mainBt2.MCPServers, []string{"keep-http", "drop-http", "edit-stdin", "added-http"}) {
		t.Fatalf("Reload adding MCP must reuse localexec and rebuild broker with added server: %+v", mainBt2)
	}

	// 2. 在 mcp_servers 改 1 个 MCP 参数、禁用 1 个 MCP 并修改 keep-http：Reload("main") 仅失效 main 缓存，temp 不受影响。
	if _, err := extStore.UpsertMCPServer("drop-http", func(cur *config.MCPServer, _ bool) (config.MCPServer, error) {
		next := *cur
		next.Enabled = false
		return next, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := extStore.UpsertMCPServer("edit-stdin", func(cur *config.MCPServer, _ bool) (config.MCPServer, error) {
		next := *cur
		next.Args = []string{"--v2"}
		return next, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := extStore.UpsertMCPServer("keep-http", func(cur *config.MCPServer, _ bool) (config.MCPServer, error) {
		next := *cur
		next.Description = "updated for reload"
		return next, nil
	}); err != nil {
		t.Fatal(err)
	}
	beforeReload2Brokers := tracker.brokerCount()
	if err := gw.Reload("main"); err != nil {
		t.Fatalf("Reload(main modify/disable mcp): %v", err)
	}
	if tracker.brokerCount() != beforeReload2Brokers {
		t.Fatalf("Reload(main) SyncExisting must invalidate without eager rebuild: %d -> %d",
			beforeReload2Brokers, tracker.brokerCount())
	}
	if mainExec1.closeCount() != 0 || mainWorker1.closeCount() != 0 ||
		tempExec1.closeCount() != 0 || tempWorker1.closeCount() != 0 {
		t.Fatal("Reload(main) must keep localexec alive for main and temp")
	}

	mustEnsureAgent(t, gw, "main")
	mu.Lock()
	mainBt3 := borrowed["main"]
	mu.Unlock()
	if len(mainBt3.MCPTools) != 4 || mainBt3.MCPTools[0] == mainBt2.MCPTools[0] ||
		!slices.Equal(mainBt3.MCPServers, []string{"keep-http", "edit-stdin", "added-http"}) {
		t.Fatalf("unexpected MCP broker after rebuild: %+v", mainBt3)
	}

	// 3. 外部删除正在运行中的 temp 并执行 Reload：必须拒绝、不关 temp 池化工具、且 store.Snapshot() 不发生漂移。
	tempKey := api.SessionKey{AgentID: "temp", UserID: "uid-pool", SessionID: "s-temp"}
	if _, _, ok := gw.Submit(tempKey, "hold temp"); !ok {
		t.Fatal("Submit on temp failed")
	}
	<-tempEntered
	if _, err := extStore.DeleteAgent("temp"); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload("main"); err == nil {
		t.Fatal("Reload while deleted temp agent is busy must fail")
	}
	if _, stillInStore := store.Snapshot().Agents["temp"]; !stillInStore {
		t.Fatal("rejected Reload must not mutate store.Snapshot()")
	}
	if tempExec1.closeCount() != 0 || tempWorker1.closeCount() != 0 {
		t.Fatal("rejected Reload must not close busy deleted agent's pooled tools")
	}

	// 4. temp 空闲后执行 Reload("")，验证已删除 Agent 立即释放全部池化资源并提交新快照。
	close(tempRelease)
	waitKeyIdle(t, gw, tempKey)

	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload(\"\") after temp idle: %v", err)
	}
	if tempExec1.closeCount() != 1 || tempWorker1.closeCount() != 1 {
		t.Fatalf("deleted temp pooled tools must close immediately on Reload: exec=%d worker=%d",
			tempExec1.closeCount(), tempWorker1.closeCount())
	}
	if _, exists := store.Snapshot().Agents["temp"]; exists {
		t.Fatal("successful Reload must commit removal of temp into store.Snapshot()")
	}

	// 4b. 验证“已从 g.agents 驱逐、仅残留在 ToolPool 中”的 Agent 被外部删除后 Reload 同样会被释放。
	if _, err := extStore.UpsertMCPServer("ghost-http", func(_ *config.MCPServer, _ bool) (config.MCPServer, error) {
		return config.MCPServer{Type: config.MCPTypeStreamableHTTP, Endpoint: "https://ghost.example.com", Enabled: true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.CreateAgent("Ghost"); err != nil {
		t.Fatal(err)
	}
	if _, err := extStore.PatchAgent("ghost", func(ag *AgentConfig) error {
		ag.Name = "Ghost"
		ag.Model = DefaultModelPreset
		ag.MCPs = []string{"ghost-http"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload("ghost"); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, "ghost")
	mu.Lock()
	ghostBt := borrowed["ghost"]
	mu.Unlock()
	ghostExec := unwrapTracked(ghostBt.MainLocalExec)
	ghostWorker := unwrapTracked(ghostBt.WorkerLocalExec)
	beforeGhostBrokers := tracker.brokerCount()
	if err := gw.Reload("ghost"); err != nil {
		t.Fatal(err)
	}
	if ghostExec.closeCount() != 0 || ghostWorker.closeCount() != 0 {
		t.Fatal("unchanged Reload(ghost) must keep pooled tools alive even after slot eviction")
	}
	mustEnsureAgent(t, gw, "ghost")
	mu.Lock()
	ghostBt2 := borrowed["ghost"]
	mu.Unlock()
	if tracker.brokerCount() != beforeGhostBrokers || !slices.Equal(ghostBt2.MCPTools, ghostBt.MCPTools) {
		t.Fatal("unchanged Reload(ghost) must reuse cached MCP broker tools")
	}
	if _, err := extStore.DeleteAgent("ghost"); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload(""); err != nil {
		t.Fatalf("Reload(\"\") after removing evicted ghost: %v", err)
	}
	if ghostExec.closeCount() != 1 || ghostWorker.closeCount() != 1 {
		t.Fatalf("evicted deleted ghost pooled tools must close on Reload: exec=%d worker=%d",
			ghostExec.closeCount(), ghostWorker.closeCount())
	}

	// 5. Gateway.Close() 关闭所有剩余池化 localexec 实例。
	gw.Close()
	if mainExec1.closeCount() != 1 || mainWorker1.closeCount() != 1 {
		t.Fatalf("Gateway.Close must close all remaining pooled localexec tools: exec=%d worker=%d",
			mainExec1.closeCount(), mainWorker1.closeCount())
	}
}

func TestDeleteAgentMutationGateBlocksConcurrentTurns(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: DefaultModelPreset}
	store, _ := newTestConfigStore(t, cfg)

	entered := make(chan struct{}, 2)
	allowProceed := make(chan struct{})
	var hookErrMu sync.Mutex
	var hookErr error

	gw := New(Options{
		Store: store,
		EngineFactory: func(_ string, _ EngineOptions) Engine {
			return newFakeEngine()
		},
		BeforeAgentDelete: func(agentID string) error {
			if agentID != "ops" {
				return nil
			}
			entered <- struct{}{}
			<-allowProceed
			hookErrMu.Lock()
			defer hookErrMu.Unlock()
			return hookErr
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("gw.Init: %v", err)
	}

	mainKey := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-main"}
	opsKey := api.SessionKey{AgentID: "ops", UserID: "u1", SessionID: "s-ops"}

	// 1. Hook 返回错误：暂停期间 ops 拒绝并发 Submit/SubmitDeferred/StartGoal，main 不受影响；失败后 gate 释放。
	hookErr = os.ErrPermission
	errCh := make(chan error, 1)
	go func() { errCh <- gw.DeleteAgent("ops") }()
	<-entered

	if _, _, ok := gw.Submit(opsKey, "blocked"); ok {
		t.Fatal("Submit(ops) must be rejected while DeleteAgent holds mutation gate")
	}
	if _, _, ok := gw.SubmitDeferred(opsKey, "blocked"); ok {
		t.Fatal("SubmitDeferred(ops) must be rejected while DeleteAgent holds mutation gate")
	}
	if err := gw.StartGoal(opsKey, "blocked"); err == nil {
		t.Fatal("StartGoal(ops) must fail while DeleteAgent holds mutation gate")
	}
	if _, _, ok := gw.Submit(mainKey, "allowed"); !ok {
		t.Fatal("Submit(main) must not be blocked by ops DeleteAgent mutation gate")
	}
	waitKeyIdle(t, gw, mainKey)

	close(allowProceed)
	if err := <-errCh; err == nil {
		t.Fatal("expected DeleteAgent(ops) error from hook")
	}
	if _, _, ok := gw.Submit(opsKey, "after-release"); !ok {
		t.Fatal("Submit(ops) must succeed after failed DeleteAgent releases mutation gate")
	}
	waitKeyIdle(t, gw, opsKey)

	// 2. Hook 成功：完成后 DB 与内存目录同步移除 ops，不发生分裂。
	hookErrMu.Lock()
	hookErr = nil
	hookErrMu.Unlock()
	allowProceed = make(chan struct{})
	go func() { errCh <- gw.DeleteAgent("ops") }()
	<-entered
	if _, _, ok := gw.Submit(opsKey, "blocked-again"); ok {
		t.Fatal("Submit(ops) must be rejected during successful DeleteAgent window")
	}
	close(allowProceed)
	if err := <-errCh; err != nil {
		t.Fatalf("DeleteAgent(ops) failed: %v", err)
	}
	if gw.HasAgent("ops") {
		t.Fatal("ops must be removed from gateway catalog after DeleteAgent")
	}
	if _, exists := store.Snapshot().Agents["ops"]; exists {
		t.Fatal("ops must be removed from gateway.db after DeleteAgent")
	}
}
