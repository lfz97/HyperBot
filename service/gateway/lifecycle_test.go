package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestGatewayInitReadyAndStartupInfo(t *testing.T) {
	fe := newFakeEngine()
	fe.startNotices = []engine.Notice{{
		Kind:  engine.NoticeSuccess,
		Code:  "boot_skills_folder_created",
		SetAt: time.Now(),
	}}
	gw, _ := newSingleFakeGateway(t, fe, true, func(o *Options) {
		o.InitialNotices = []engine.Notice{{
			Kind:  engine.NoticeSuccess,
			Code:  "boot_config_folder_created",
			SetAt: time.Now(),
		}}
		o.OnObservability = func(config.Observability) []engine.Notice {
			return []engine.Notice{{
				Kind:  engine.NoticeSuccess,
				Code:  "obs_enabled",
				SetAt: time.Now(),
			}}
		}
	})

	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if fe.startCalls != 0 {
		t.Fatalf("Init must be lazy and not start engine, got %d calls", fe.startCalls)
	}
	v := openTestView(gw, "sess-boot")
	if state, fields := readConfigState(t, v); state != api.BootReady || fields["model"] != "test-model" {
		t.Fatalf("ConfigJSON = (%q, %+v), want ready/test-model", state, fields)
	}
	if n := readNotice(t, v); n.Code != "obs_enabled" {
		t.Fatalf("Init notice = %+v, want obs_enabled", n)
	}
	info, ok := waitStartupInfo(t, v)
	if !ok {
		t.Fatal("StartupInfo must become ready via lazy start")
	}
	if fe.startCalls != 1 {
		t.Fatalf("startCalls after StartupInfo = %d, want 1", fe.startCalls)
	}
	if info.Model != "test-model" || info.MCP != 2 || info.Session != shortID(v.key.SessionID) || info.Agent != testAgentID {
		t.Fatalf("StartupInfo = %+v", info)
	}
}

func TestGatewayInitFirstConfigAndRetryableApply(t *testing.T) {
	fe := newFakeEngine()
	gw, cfgPath := newSingleFakeGateway(t, fe, false, func(o *Options) {
		o.InitialNotices = []engine.Notice{{
			Kind:  engine.NoticeSuccess,
			Code:  "boot_config_folder_created",
			SetAt: time.Now(),
		}}
	})

	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	v := newTestView(gw, "sess-first")
	if fe.startCalls != 0 {
		t.Fatalf("Start must not be called when config missing, got %d calls", fe.startCalls)
	}
	state, fields := readConfigState(t, v)
	if state != api.BootConfigNeeded || fields["model"] == "" || fields["vision"] != "false" {
		t.Fatalf("first startup = (%q, %+v)", state, fields)
	}
	if _, ok := v.StartupInfo(); ok {
		t.Fatal("StartupInfo must be false before config applied")
	}

	// 1. UpdateConfig 校验失败：返回错误供界面重试，不写盘。
	if err := v.UpdateConfig(map[string]string{"model": ""}); err == nil {
		t.Fatal("expected save config error")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("failed UpdateConfig must not touch disk, stat err = %v", err)
	}
	if state, _ := readConfigState(t, v); state != api.BootConfigNeeded {
		t.Fatalf("state after failed save = %q, want config", state)
	}

	// 2. 占位 APIKey（仍不满足就绪条件）：停留在配置页，可直接覆盖修正重试。
	placeholderVals := map[string]string{
		"model":            "bad-model",
		"baseurl":          "https://api.example.com",
		"apikey":           "your-api-key",
		"apitype":          "openai",
		"contextwindow":    "64000",
		"reasoning_effort": "low",
		"vision":           "false",
	}
	if err := v.UpdateConfig(placeholderVals); err == nil {
		t.Fatal("expected placeholder apikey error")
	}
	if state, _ := readConfigState(t, v); state != api.BootConfigNeeded {
		t.Fatalf("state after placeholder apikey = %q, want config", state)
	}

	// 3. 修正后覆盖保存并重试成功（loadAgents 仅完成登记，不提前触发 Engine.Start）
	fe.startErr = nil
	fe.startInfo = engine.RuntimeInfo{Model: "fixed-model", ContextWindow: 128000}
	fe.startNotices = []engine.Notice{{Kind: engine.NoticeSuccess, Code: "boot_ready", SetAt: time.Now()}}
	fixedVals := map[string]string{
		"model":            "fixed-model",
		"baseurl":          "https://api.example.com",
		"apikey":           "sk-fixed",
		"apitype":          "openai",
		"contextwindow":    "128000",
		"reasoning_effort": "high",
		"vision":           "true",
	}
	if err := v.UpdateConfig(fixedVals); err != nil {
		t.Fatalf("retry UpdateConfig: %v", err)
	}
	if fe.startCalls != 0 {
		t.Fatalf("UpdateConfig must use lazy loadAgents without starting engine, got %d calls", fe.startCalls)
	}
	if state, fields := readConfigState(t, v); state != api.BootReady || fields["model"] != "fixed-model" {
		t.Fatalf("state after retry = (%q, %+v)", state, fields)
	}
	bs := gw.Bootstrap()
	if len(bs.Agents) != 0 {
		t.Fatalf("after first config save must wait for explicit agent creation, got %+v", bs)
	}
	if createdID, err := gw.CreateAgent("Main"); err != nil || createdID != testAgentID {
		t.Fatalf("CreateAgent(\"Main\") = (%q, %v), want %q", createdID, err, testAgentID)
	}
	if fe.startCalls != 0 {
		t.Fatalf("CreateAgent must register lazily without starting engine, got %d calls", fe.startCalls)
	}
	// 创建首个 Agent 后由客户端建立会话，首次轮询 StartupInfo 触发懒启动
	v = v.newSession("sess-first")
	if info, ok := waitStartupInfo(t, v); !ok || info.Model != "fixed-model" {
		t.Fatalf("StartupInfo = (%+v, %v)", info, ok)
	}
	if fe.startCalls != 1 {
		t.Fatalf("startCalls after StartupInfo = %d, want 1", fe.startCalls)
	}
}

func TestGatewayRuntimeUpdateConfigRejectedDirectingToModel(t *testing.T) {
	fe := newFakeEngine()
	entered := make(chan struct{})
	release := make(chan struct{})
	fe.runHandler = func(context.Context, engine.TurnRequest, engine.EngineSink) engine.TurnOutcome {
		close(entered)
		<-release
		return engine.TurnOutcomeCompleted
	}

	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-test"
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
	v := openTestView(gw, "sess-config")
	if !v.SubmitInput("hello") {
		t.Fatal("SubmitInput failed")
	}
	<-entered

	vals := map[string]string{
		"model":   "refreshed-model",
		"baseurl": "https://refreshed.example.com",
		"apikey":  "sk-new",
		"apitype": "anthropic",
	}
	// 运行期不再接受旧 UpdateConfig，必须明确拒绝并引导到 /model，且无论运行还是空闲都不改动磁盘配置。
	if err := v.UpdateConfig(vals); err == nil || !strings.Contains(err.Error(), "/model") {
		t.Fatalf("runtime UpdateConfig error = %v, want error directing to /model", err)
	}
	close(release)
	waitRoomIdle(t, gw, "sess-config")

	if err := v.UpdateConfig(vals); err == nil || !strings.Contains(err.Error(), "/model") {
		t.Fatalf("idle runtime UpdateConfig error = %v, want error directing to /model", err)
	}
	if _, sh := fakeStats(fe); sh != 0 {
		t.Fatalf("rejected UpdateConfig must not shut down engine, got %d", sh)
	}
	if state, fields := readConfigState(t, v); state != api.BootReady || fields["model"] == "refreshed-model" {
		t.Fatalf("rejected UpdateConfig must not mutate disk config: state=%q model=%q", state, fields["model"])
	}
}

func TestGatewayAndRealEngineIntegrationSmoke(t *testing.T) {
	eng := engine.New()
	defer eng.Shutdown()

	store, _ := newTestConfigStore(t, nil)
	gw := New(Options{
		Store:         store,
		EngineFactory: func(string, EngineOptions) Engine { return eng },
	})
	defer gw.Close()

	// 未初始化前 StartGoal 应把 ErrEngineNotReady 映射为 engine_not_ready 通知
	key := api.SessionKey{AgentID: testAgentID, UserID: "u-smoke", SessionID: "smoke-sid"}
	gw.mu.Lock()
	gw.rooms[key] = newSessionRoom(gw.nextVersion())
	gw.mu.Unlock()
	v := testView{gw: gw, key: key}

	if err := v.StartGoal("check"); !errors.Is(err, engine.ErrEngineNotReady) {
		t.Fatalf("StartGoal before Init = %v, want ErrEngineNotReady", err)
	}
	if n := readNotice(t, v); n.Code != "engine_not_ready" {
		t.Fatalf("notice = %+v, want engine_not_ready", n)
	}

	// 验证 RunTurn 在未 Start 时通过真实 EngineSink 回调将错误路由到 Gateway 房间
	eng.SetSink(gw.hub.agentSink(testAgentID))
	if outcome := eng.RunTurn(context.Background(), engine.TurnRequest{
		UserID:    "u-smoke",
		SessionID: "smoke-sid",
		RequestID: "smoke-req",
		Prompt:    "hi",
	}); outcome != engine.TurnOutcomeFailed {
		t.Fatalf("RunTurn without init = %q, want failed", outcome)
	}
	if recs := v.Records(); len(recs) == 0 || recs[0].Type != engine.RecError || !strings.Contains(recs[0].Text, "runner is not ready") {
		t.Fatalf("EngineSink did not route error record into Gateway room: %+v", recs)
	}

	if got := v.SkillItems(); len(got) != 0 {
		t.Fatalf("SkillItems before Init = %+v, want empty", got)
	}
	if err := v.UpdateConfig(map[string]string{}); err == nil {
		t.Fatal("UpdateConfig in api.BootBooting state must fail")
	}
}

func TestGatewayCloseIsIdempotentDetachesSinkAndCancelsAll(t *testing.T) {
	fe := newFakeEngine()
	started := make(chan string, 2)
	exited := make(chan string, 2)
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		started <- req.SessionID
		<-ctx.Done()
		exited <- req.SessionID
		return engine.TurnOutcomeCancelled
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	if fe.currentSink() != nil {
		t.Fatal("Init must stay lazy and not register sink before first use")
	}
	v := newTestView(gw, "s1")

	gw.Submit(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"}, "m1")
	gw.Submit(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s2"}, "m2")
	<-started
	<-started
	if fe.currentSink() == nil {
		t.Fatal("lazy start must register agent sink")
	}

	gw.Close()
	gw.Close()

	<-exited
	<-exited
	if fe.currentSink() != nil {
		t.Fatal("Close must detach sink with SetSink(nil)")
	}
	if fe.mu.Lock(); len(fe.cancelledIDs) != 2 || fe.shutdowns != 1 {
		c := len(fe.cancelledIDs)
		sh := fe.shutdowns
		fe.mu.Unlock()
		t.Fatalf("Close must cancel all in-flight runs and shutdown once: cancelled=%d shutdowns=%d", c, sh)
	} else {
		fe.mu.Unlock()
	}

	// Close 后拒绝新提交，忽略延迟到达的 sink 事件
	if v.SubmitInput("after close") {
		t.Fatal("SubmitInput after Close must fail")
	}
	verBefore := v.Version()
	gw.hub.agentSink(testAgentID).OnRecord(engine.EventScope{UserID: "uid-test", SessionID: "s1"}, engine.Record{Type: engine.RecUser, Text: "late"})
	if v.Version() != verBefore {
		t.Fatal("hub.OnRecord after Close must be ignored")
	}
}

func TestGatewayMultiAgentBootIsolationAndClientAgentSwitch(t *testing.T) {
	cfg := newTestGatewayConfig()
	dm := cfg.Models[DefaultModelPreset]
	dm.APIKey = "sk-main"
	cfg.Models[DefaultModelPreset] = dm
	cfg.Models["ops-model"] = config.Model{
		Model:         "claude-sonnet-4-6",
		BaseURL:       "https://api.anthropic.com",
		APIKey:        "sk-ops",
		APIType:       config.APITypeAnthropic,
		ContextWindow: 200000,
	}
	cfg.Agents["ops"] = AgentConfig{
		Name:  "OpsBot",
		Model: "ops-model",
	}
	store, _ := newTestConfigStore(t, cfg)
	opsSoulPath := filepath.Join(store.configDir(), DefaultAgentsFolder, "ops", PersonaSoulFile)
	if err := os.WriteFile(opsSoulPath, []byte("Be conservative with infra."), 0o600); err != nil {
		t.Fatal(err)
	}

	engines := map[string]*fakeEngine{
		"main": newFakeEngine(),
		"ops":  newFakeEngine(),
	}
	engines["main"].startInfo.Model = "deepseek-reasoner"
	engines["ops"].startInfo.Model = "claude-sonnet-4-6"

	bothEntered := make(chan string, 2)
	releaseBoth := make(chan struct{})
	for id, fe := range engines {
		agentID := id
		fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
			bothEntered <- agentID
			<-releaseBoth
			sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: agentID + ":" + req.UserID + ":" + req.Prompt},
			})
			return engine.TurnOutcomeCompleted
		}
	}

	optsByAgent := make(map[string]EngineOptions)
	var optsMu sync.Mutex
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			optsMu.Lock()
			optsByAgent[agentID] = opts
			optsMu.Unlock()
			return engines[agentID]
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ids := testAgentIDs(gw)
	if len(ids) != 2 || ids[0] != "main" || ids[1] != "ops" {
		t.Fatalf("AgentIDs = %v, want [main ops]", ids)
	}
	if engines["main"].startCalls != 0 || engines["ops"].startCalls != 0 {
		t.Fatalf("Init must be lazy and not start any agent, got main=%d ops=%d",
			engines["main"].startCalls, engines["ops"].startCalls)
	}

	keyMain := api.SessionKey{AgentID: "main", UserID: "alice", SessionID: "chat-1"}
	keyOps := api.SessionKey{AgentID: "ops", UserID: "bob", SessionID: "chat-1"}
	if _, _, ok := gw.Submit(keyMain, "hello main"); !ok {
		t.Fatal("Submit main failed")
	}
	if _, _, ok := gw.Submit(keyOps, "hello ops"); !ok {
		t.Fatal("Submit ops failed")
	}

	seen := map[string]bool{}
	seen[<-bothEntered] = true
	seen[<-bothEntered] = true
	if !seen["main"] || !seen["ops"] {
		t.Fatalf("expected concurrent execution on main and ops, got %+v", seen)
	}
	close(releaseBoth)
	waitKeyIdle(t, gw, keyMain)
	waitKeyIdle(t, gw, keyOps)

	if len(engines["main"].startedCfgs) != 1 || engines["main"].startedCfgs[0].AgentID != "main" ||
		len(engines["ops"].startedCfgs) != 1 || engines["ops"].startedCfgs[0].Workspace != store.Options().WorkDir ||
		!strings.Contains(engines["ops"].startedCfgs[0].AgentPrompt, "Be conservative with infra.") {
		t.Fatalf("injected configs mismatch: main=%+v ops=%+v", engines["main"].startedCfgs, engines["ops"].startedCfgs)
	}

	// 取消 admin 权限差异：所有主 Agent 均注入宿主管理工具与内置运维技能
	optsMu.Lock()
	mainOpts, opsOpts := optsByAgent["main"], optsByAgent["ops"]
	optsMu.Unlock()
	if len(mainOpts.HostTools) != 6 || mainOpts.BuiltinSkills == nil {
		t.Fatalf("main options = %+v, want 6 host tools and non-nil BuiltinSkills", mainOpts)
	}
	if len(opsOpts.HostTools) != 6 || opsOpts.BuiltinSkills == nil {
		t.Fatalf("ops options = %+v, want 6 host tools and non-nil BuiltinSkills", opsOpts)
	}

	recsMain := gw.room(keyMain).recordsSnapshot()
	recsOps := gw.room(keyOps).recordsSnapshot()
	if len(recsMain) != 2 || recsMain[1].Msg.Content != "main:alice:hello main" {
		t.Fatalf("main room records = %+v", recsMain)
	}
	if len(recsOps) != 2 || recsOps[1].Msg.Content != "ops:bob:hello ops" {
		t.Fatalf("ops room records = %+v", recsOps)
	}

	// 客户端换键即完成 Agent 切换：网关无焦点态，两个 Agent 的会话互不影响（不调 CheckoutSession 也能看清运行中或新房间）
	opsView := testView{gw: gw, key: api.SessionKey{AgentID: "ops", UserID: "bob", SessionID: "chat-ops"}}
	if info, ok := opsView.StartupInfo(); !ok || info.Model != "claude-sonnet-4-6" || info.Agent != "ops" {
		t.Fatalf("StartupInfo after agent switch = (%+v, %v)", info, ok)
	}
	if info, ok := (testView{gw: gw, key: keyMain}).StartupInfo(); !ok || info.Model != "deepseek-reasoner" {
		t.Fatalf("main banner must be unaffected by the client switching to ops: (%+v, %v)", info, ok)
	}
	if len(gw.room(keyMain).recordsSnapshot()) != 2 {
		t.Fatal("switching the client target must not disturb the main room")
	}
}

func TestBootstrapExposesDefaultsAndAgents(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-boot"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: DefaultModelPreset}
	store, _ := newTestConfigStore(t, cfg)
	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	engines["ops"].startInfo.CWD = "/ws/ops"
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			return engines[agentID]
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	bs := gw.Bootstrap()
	if bs.State != api.BootReady {
		t.Fatalf("bootstrap = %+v, want ready", bs)
	}
	if len(bs.Agents) != 2 || bs.Agents[0].ID != testAgentID || bs.Agents[0].Name != "HyperBot" || bs.Agents[0].Running ||
		bs.Agents[1].ID != "ops" || bs.Agents[1].Name != "OpsBot" || bs.Agents[1].Running {
		t.Fatalf("bootstrap agents = %+v, want main and ops idle in id order", bs.Agents)
	}
}

func TestBootstrapReportsAgentRunningState(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-boot-run"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: DefaultModelPreset}
	store, _ := newTestConfigStore(t, cfg)

	started := make(chan struct{})
	release := make(chan struct{})
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			fe := newFakeEngine()
			if agentID == "ops" {
				fe.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
					close(started)
					select {
					case <-release:
						return engine.TurnOutcomeCompleted
					case <-ctx.Done():
						return engine.TurnOutcomeCancelled
					}
				}
			}
			return fe
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	if _, _, ok := gw.Submit(api.SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "s-run"}, "long task"); !ok {
		t.Fatal("Submit ops failed")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ops turn to start")
	}

	bs := gw.Bootstrap()
	if len(bs.Agents) != 2 || bs.Agents[0].Running || !bs.Agents[1].Running {
		t.Fatalf("expected main idle and ops running during turn, got %+v", bs.Agents)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		after := gw.Bootstrap()
		if len(after.Agents) == 2 && !after.Agents[1].Running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ops still reported running after turn completion: %+v", gw.Bootstrap())
}

func TestGatewayInitPartialModelAndEmptyAgentsCreateFlow(t *testing.T) {
	// 1. 磁盘已有 gateway.json 但缺少 apikey：进 api.BootConfigNeeded 并预填已有字段（apikey 留空防误提交）
	dir1 := t.TempDir()
	cfgPath1 := filepath.Join(dir1, DefaultConfigFolder, DefaultConfigFile)
	if err := os.MkdirAll(filepath.Dir(cfgPath1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath1, []byte(`{"models":{"default":{"model":"gpt-4o","baseurl":"https://api.openai.com/v1","apitype":"openai"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gw1 := New(Options{
		Store:         NewConfigStore(StoreOptions{ConfigPath: cfgPath1, WorkDir: dir1}),
		EngineFactory: func(string, EngineOptions) Engine { return newFakeEngine() },
	})
	defer gw1.Close()
	if err := gw1.Init(); err != nil {
		t.Fatalf("Init partial: %v", err)
	}
	cs := gw1.ConfigState("")
	if cs.State != api.BootConfigNeeded || cs.Fields["model"] != "gpt-4o" || cs.Fields["apikey"] != "" {
		t.Fatalf("unexpected partial ConfigState: %+v", cs)
	}

	// 通过 UpdateConfig 补全 apikey 后以空 Agent 清单进入 api.BootReady，待客户端显式 CreateAgent
	if err := gw1.UpdateConfig("", map[string]string{
		"model":            "gpt-4o",
		"baseurl":          "https://api.openai.com/v1",
		"apikey":           "sk-filled",
		"apitype":          "openai",
		"contextwindow":    "128000",
		"reasoning_effort": "",
		"vision":           "true",
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	bs1 := gw1.Bootstrap()
	if bs1.State != api.BootReady || len(bs1.Agents) != 0 {
		t.Fatalf("after filling empty-agent config = %+v, want ready with 0 agents", bs1)
	}
	createdID, err := gw1.CreateAgent("Research Bot")
	if err != nil || createdID != "research-bot" {
		t.Fatalf("CreateAgent(\"Research Bot\") = (%q, %v), want research-bot", createdID, err)
	}
	bs1 = gw1.Bootstrap()
	if len(bs1.Agents) != 1 || bs1.Agents[0].ID != "research-bot" || bs1.Agents[0].Name != "Research Bot" {
		t.Fatalf("after CreateAgent bootstrap = %+v", bs1)
	}

	// 2. 磁盘模型已配全但 agents/ 目录为空：保持 0 Agent Ready（不写 main），随后用非 ASCII 名称创建兜底 ID 且保持惰性
	dir2 := t.TempDir()
	cfgPath2 := filepath.Join(dir2, DefaultConfigFolder, DefaultConfigFile)
	if err := os.MkdirAll(filepath.Dir(cfgPath2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath2, []byte(`{"models":{"default":{"model":"deepseek-chat","baseurl":"https://api.deepseek.com","apikey":"sk-direct","apitype":"openai"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fe2 := newFakeEngine()
	gw2 := New(Options{
		Store:         NewConfigStore(StoreOptions{ConfigPath: cfgPath2, WorkDir: dir2}),
		EngineFactory: func(string, EngineOptions) Engine { return fe2 },
	})
	defer gw2.Close()
	if err := gw2.Init(); err != nil {
		t.Fatalf("Init valid model with empty agents: %v", err)
	}
	bs2 := gw2.Bootstrap()
	if bs2.State != api.BootReady || len(bs2.Agents) != 0 {
		t.Fatalf("empty agents boot = %+v, want ready with empty agents", bs2)
	}
	if _, err := os.Stat(agentManifestPath(filepath.Dir(cfgPath2), testAgentID)); !os.IsNotExist(err) {
		t.Fatalf("agents/main/agent.json must NOT be auto-created on disk: stat err=%v", err)
	}
	id2, err := gw2.CreateAgent("研究助手")
	if err != nil || !agentIDPattern.MatchString(id2) || !strings.HasPrefix(id2, "agent-") {
		t.Fatalf("CreateAgent(\"研究助手\") = (%q, %v), want agent-<hex>", id2, err)
	}
	if fe2.startCalls != 0 {
		t.Fatalf("CreateAgent must register lazily without starting engine, got %d starts", fe2.startCalls)
	}
	if _, err := os.Stat(agentManifestPath(filepath.Dir(cfgPath2), id2)); err != nil {
		t.Fatalf("created agent manifest missing on disk: %v", err)
	}
	rawDisk, _ := os.ReadFile(cfgPath2)
	if strings.Contains(string(rawDisk), `"agents"`) {
		t.Fatalf("gateway.json must not contain agents block: %s", rawDisk)
	}
}

func TestGatewayLazyStartSingleflightAndFailureIsolation(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-lazy"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["main"] = AgentConfig{Name: "Main", Model: DefaultModelPreset}
	cfg.Agents["broken"] = AgentConfig{Name: "Broken", Model: DefaultModelPreset}
	cfg.Agents["ops"] = AgentConfig{Name: "Ops", Model: DefaultModelPreset}
	store, _ := newTestConfigStore(t, cfg)

	engines := map[string]*fakeEngine{
		"main":   newFakeEngine(),
		"broken": newFakeEngine(),
		"ops":    newFakeEngine(),
	}
	engines["main"].startInfo.Model = "main-model"
	engines["broken"].startInfo.Model = "broken-model"

	var hookMu sync.Mutex
	brokenStartCount := 0
	brokenShouldFail := true
	brokenDone := make(chan struct{}, 4)
	engines["broken"].startHook = func(_ context.Context, _ *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
		hookMu.Lock()
		brokenStartCount++
		shouldFail := brokenShouldFail
		hookMu.Unlock()
		defer func() { brokenDone <- struct{}{} }()
		if shouldFail {
			return engine.RuntimeInfo{}, nil, errors.New("mcp init timeout")
		}
		return engine.RuntimeInfo{Model: "broken-recovered"}, nil, nil
	}

	opsGate := make(chan struct{})
	opsStartEntered := make(chan struct{}, 4)
	opsStartCount := 0
	engines["ops"].startHook = func(ctx context.Context, _ *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
		hookMu.Lock()
		opsStartCount++
		hookMu.Unlock()
		opsStartEntered <- struct{}{}
		select {
		case <-opsGate:
			return engine.RuntimeInfo{Model: "ops-model"}, nil, nil
		case <-ctx.Done():
			return engine.RuntimeInfo{}, nil, ctx.Err()
		}
	}

	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			return engines[agentID]
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ids := testAgentIDs(gw)
	if len(ids) != 3 || ids[0] != "broken" || ids[1] != "main" || ids[2] != "ops" {
		t.Fatalf("AgentIDs = %v, want [broken main ops]", ids)
	}
	for id, fe := range engines {
		fe.mu.Lock()
		calls := fe.startCalls
		fe.mu.Unlock()
		if calls != 0 {
			t.Fatalf("Init must be lazy for %q, got startCalls=%d", id, calls)
		}
	}

	// 1. broken 首次 StartupInfo 触发异步启动失败：发出 agent_start_failed 通知，且后续轮询不重复启动
	brokenView := testView{gw: gw, key: api.SessionKey{AgentID: "broken", UserID: "u1", SessionID: "s-b1"}}
	if info, ok := brokenView.StartupInfo(); ok || info != (api.StartupInfo{}) {
		t.Fatalf("initial StartupInfo(broken) = (%+v, %v), want zero/false", info, ok)
	}
	select {
	case <-brokenDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for broken lazy start attempt")
	}

	deadline := time.Now().Add(2 * time.Second)
	var failNotice api.Notice
	for time.Now().Before(deadline) {
		n := readNotice(t, brokenView)
		if n.Code == "agent_start_failed" {
			failNotice = n
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if failNotice.Code != "agent_start_failed" || failNotice.Params["id"] != "broken" || !strings.Contains(failNotice.Params["err"], "mcp init timeout") {
		t.Fatalf("failNotice = %+v, want agent_start_failed for broken", failNotice)
	}

	// 再次轮询多次也不能重触发 broken 启动
	for i := 0; i < 5; i++ {
		if _, ok := brokenView.StartupInfo(); ok {
			t.Fatal("broken StartupInfo must stay false after failure")
		}
	}
	time.Sleep(20 * time.Millisecond)
	hookMu.Lock()
	gotBrokenCount := brokenStartCount
	hookMu.Unlock()
	if gotBrokenCount != 1 {
		t.Fatalf("broken StartupInfo polling must not spin-retry start, got %d", gotBrokenCount)
	}

	// 2. broken 失败完全不影响 main 正常启动使用
	mainView := testView{gw: gw, key: api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-m1"}}
	if info, ok := waitStartupInfo(t, mainView); !ok || info.Model != "main-model" {
		t.Fatalf("main StartupInfo = (%+v, %v), want main-model", info, ok)
	}

	// 3. 修复 broken 后显式 Submit 清除失败标记并恢复成功
	hookMu.Lock()
	brokenShouldFail = false
	hookMu.Unlock()
	brokenKey := api.SessionKey{AgentID: "broken", UserID: "u1", SessionID: "s-b2"}
	if _, _, ok := gw.Submit(brokenKey, "retry broken"); !ok {
		t.Fatal("Submit(broken) failed")
	}
	waitKeyIdle(t, gw, brokenKey)
	if info, ok := brokenView.StartupInfo(); !ok || info.Model != "broken-recovered" {
		t.Fatalf("broken StartupInfo after recovery = (%+v, %v)", info, ok)
	}

	// 4. 并发调用 Submit / ListSessionsFor / ensureAgent 只触发一次 ops Engine.Start（singleflight）
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 2; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := api.SessionKey{AgentID: "ops", UserID: "u1", SessionID: fmt.Sprintf("ops-s-%d", idx)}
			if _, _, ok := gw.Submit(key, "hi ops"); !ok {
				errs <- fmt.Errorf("Submit ops %d returned false", idx)
				return
			}
			waitKeyIdle(t, gw, key)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := gw.ListSessionsFor(context.Background(), "ops", "u1", ""); err != nil {
			errs <- fmt.Errorf("ListSessionsFor(ops): %w", err)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := gw.ensureAgent(context.Background(), "ops"); err != nil {
			errs <- fmt.Errorf("ensureAgent(ops): %w", err)
		}
	}()

	select {
	case <-opsStartEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ops singleflight start")
	}
	time.Sleep(20 * time.Millisecond)
	hookMu.Lock()
	inFlightCalls := opsStartCount
	hookMu.Unlock()
	if inFlightCalls != 1 {
		t.Fatalf("concurrent callers must coalesce into 1 start call, got %d", inFlightCalls)
	}
	close(opsGate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	hookMu.Lock()
	finalOpsCalls := opsStartCount
	hookMu.Unlock()
	if finalOpsCalls != 1 {
		t.Fatalf("ops final start count = %d, want 1", finalOpsCalls)
	}
}

func TestGatewayLazyStartCancelledDuringSlowStartAndClose(t *testing.T) {
	t.Run("InterruptDuringColdStart", func(t *testing.T) {
		fe := newFakeEngine()
		startEntered := make(chan struct{})
		releaseStart := make(chan struct{})
		var startOnce sync.Once
		var mu sync.Mutex
		startCount := 0
		fe.startHook = func(ctx context.Context, _ *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
			mu.Lock()
			startCount++
			mu.Unlock()
			startOnce.Do(func() { close(startEntered) })
			select {
			case <-releaseStart:
				return engine.RuntimeInfo{Model: "slow-model"}, nil, nil
			case <-ctx.Done():
				return engine.RuntimeInfo{}, nil, ctx.Err()
			}
		}
		runEntered := make(chan string, 2)
		fe.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
			runEntered <- req.SessionID
			return engine.TurnOutcomeCompleted
		}

		gw, _ := newSingleFakeGateway(t, fe, true)
		if err := gw.Init(); err != nil {
			t.Fatal(err)
		}

		key1 := api.SessionKey{AgentID: testAgentID, UserID: "u1", SessionID: "s-cancel"}
		key2 := api.SessionKey{AgentID: testAgentID, UserID: "u2", SessionID: "s-keep"}
		if _, _, ok := gw.Submit(key1, "cancel during cold start"); !ok {
			t.Fatal("Submit(key1) failed")
		}
		select {
		case <-startEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for cold start entry")
		}

		if _, ok := gw.InterruptAndDrainQueued(key1); !ok {
			t.Fatal("InterruptAndDrainQueued(key1) during cold start must return true")
		}
		// 仅中断 key1 等待轮次，必须立刻结束，而不必等待 Start 完成
		waitKeyIdle(t, gw, key1)
		if n := readNotice(t, testView{gw: gw, key: key1}); n.Kind != api.NoticeCancelled {
			t.Fatalf("cancelled cold start notice = %+v, want api.NoticeCancelled", n)
		}

		// 同时发起 key2 请求复用同一个 in-flight 启动，放行后 key2 正常完成
		if _, _, ok := gw.Submit(key2, "continue"); !ok {
			t.Fatal("Submit(key2) failed")
		}
		close(releaseStart)
		waitKeyIdle(t, gw, key2)

		select {
		case ran := <-runEntered:
			if ran != "s-keep" {
				t.Fatalf("RunTurn ran for %q, want s-keep", ran)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for key2 RunTurn")
		}
		select {
		case extra := <-runEntered:
			t.Fatalf("cancelled key1 must not enter RunTurn, got extra %q", extra)
		default:
		}
		mu.Lock()
		gotStarts := startCount
		mu.Unlock()
		if gotStarts != 1 {
			t.Fatalf("cold start count = %d, want 1", gotStarts)
		}
	})

	t.Run("CloseCancelsInFlightStart", func(t *testing.T) {
		fe := newFakeEngine()
		startEntered := make(chan struct{})
		startCancelled := make(chan struct{})
		fe.startHook = func(ctx context.Context, _ *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
			close(startEntered)
			<-ctx.Done()
			close(startCancelled)
			return engine.RuntimeInfo{}, nil, ctx.Err()
		}

		gw, _ := newSingleFakeGateway(t, fe, true)
		if err := gw.Init(); err != nil {
			t.Fatal(err)
		}

		v := testView{gw: gw, key: api.SessionKey{AgentID: testAgentID, UserID: "u1", SessionID: "s-close"}}
		v.StartupInfo()
		select {
		case <-startEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight Start")
		}

		closed := make(chan struct{})
		go func() {
			gw.Close()
			close(closed)
		}()

		select {
		case <-startCancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("gw.Close() did not cancel in-flight Start ctx")
		}
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("gw.Close() hung waiting on in-flight Start")
		}
	})
}
