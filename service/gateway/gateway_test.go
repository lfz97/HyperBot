package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

type fakeEngine struct {
	mu           sync.Mutex
	sink         engine.EngineSink
	startInfo    engine.RuntimeInfo
	startNotices []engine.Notice
	startHook    func(ctx context.Context, cfg *config.Config) (engine.RuntimeInfo, []engine.Notice, error)
	startErr     error
	startCalls     int
	startedCfgs    []*config.Config
	updatedModels  []config.Model
	updateModelErr error
	skills         []engine.SkillItem
	sessions     []engine.SessionMeta
	listErr      error
	snapshots    map[string]*engine.SessionSnapshot
	loadErr      error
	loadHook     func(ctx context.Context, userID, id string) (*engine.SessionSnapshot, error)
	goalErr      error
	goals        map[string]string
	runHandler   func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome
	cancelledIDs []string
	shutdowns    int
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		snapshots: make(map[string]*engine.SessionSnapshot),
		goals:     make(map[string]string),
		startInfo: engine.RuntimeInfo{
			Model:         "test-model",
			ContextWindow: 64000,
			Endpoint:      "api.example.com",
			CWD:           "/tmp/ws",
			Tools:         5,
			Skills:        1,
			MCP:           2,
		},
	}
}

func (f *fakeEngine) SetSink(s engine.EngineSink) {
	f.mu.Lock()
	f.sink = s
	f.mu.Unlock()
}

func (f *fakeEngine) currentSink() engine.EngineSink {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sink
}

func (f *fakeEngine) Start(ctx context.Context, cfg *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
	f.mu.Lock()
	f.startCalls++
	f.startedCfgs = append(f.startedCfgs, cfg.Clone())
	hook := f.startHook
	startErr := f.startErr
	info := f.startInfo
	notices := append([]engine.Notice(nil), f.startNotices...)
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, cfg)
	}
	if startErr != nil {
		return engine.RuntimeInfo{}, notices, startErr
	}
	if info.Model == "" && cfg != nil {
		info.Model = cfg.Model.Model
	}
	return info, notices, nil
}

func (f *fakeEngine) UpdateModel(m config.Model) (engine.RuntimeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updateModelErr != nil {
		return engine.RuntimeInfo{}, f.updateModelErr
	}
	f.updatedModels = append(f.updatedModels, m)
	info := f.startInfo
	info.Model = m.Model
	info.ContextWindow = m.ContextWindow
	f.startInfo = info
	return info, nil
}

func (f *fakeEngine) RunTurn(ctx context.Context, req engine.TurnRequest) engine.TurnOutcome {
	f.mu.Lock()
	handler := f.runHandler
	sink := f.sink
	f.mu.Unlock()
	if handler != nil {
		return handler(ctx, req, sink)
	}
	return engine.TurnOutcomeCompleted
}

func (f *fakeEngine) Cancel(requestID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelledIDs = append(f.cancelledIDs, requestID)
	return true
}

func (f *fakeEngine) StartGoal(_ context.Context, userID, sessionID, objective string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.goalErr != nil {
		return f.goalErr
	}
	f.goals[userID+"|"+sessionID] = objective
	return nil
}

func (f *fakeEngine) ListSessions(_ context.Context, _ string) ([]engine.SessionMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]engine.SessionMeta(nil), f.sessions...), nil
}

func (f *fakeEngine) LoadSession(ctx context.Context, userID, id string) (*engine.SessionSnapshot, error) {
	f.mu.Lock()
	hook := f.loadHook
	loadErr := f.loadErr
	snap := f.snapshots[id]
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, userID, id)
	}
	if loadErr != nil {
		return nil, loadErr
	}
	if snap == nil {
		return nil, fmt.Errorf("%w: %s", engine.ErrSessionNotFound, id)
	}
	return snap, nil
}

func (f *fakeEngine) SkillItems() []engine.SkillItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]engine.SkillItem(nil), f.skills...)
}

func (f *fakeEngine) Shutdown() {
	f.mu.Lock()
	f.shutdowns++
	f.mu.Unlock()
}

func newTestConfigStore(t *testing.T, cfg *GatewayConfig) (*ConfigStore, string) {
	t.Helper()
	root := t.TempDir()
	cfgDir := filepath.Join(root, DefaultConfigFolder)
	cfgPath := filepath.Join(cfgDir, DefaultConfigFile)
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if cfg != nil {
		cfg.Normalize()
		if err := cfg.Validate(); err != nil {
			t.Fatalf("invalid test GatewayConfig: %v", err)
		}
		for _, id := range sortedAgentIDs(cfg.Agents) {
			if err := writeAgentManifestAtomic(cfgDir, id, cfg.Agents[id]); err != nil {
				t.Fatal(err)
			}
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		ConfigDir:  cfgDir,
		WorkDir:    filepath.Join(root, "ws"),
		OutputDir:  filepath.Join(root, "output"),
	})
	return store, cfgPath
}

const testAgentID = "main"

func newTestGatewayConfig() *GatewayConfig {
	cfg := DefaultGatewayConfig()
	cfg.Agents = map[string]AgentConfig{
		testAgentID: {Name: "HyperBot", Model: DefaultModelPreset},
	}
	return cfg
}

func newSingleFakeGateway(t *testing.T, fe *fakeEngine, withConfig bool, opts ...func(*Options)) (*Gateway, string) {
	t.Helper()
	var diskCfg *GatewayConfig
	if withConfig {
		diskCfg = newTestGatewayConfig()
		m := diskCfg.Models[DefaultModelPreset]
		m.Model = "test-model"
		m.APIKey = "sk-test"
		diskCfg.Models[DefaultModelPreset] = m
	}
	store, cfgPath := newTestConfigStore(t, diskCfg)
	gwOpts := Options{
		Store:         store,
		EngineFactory: func(string, EngineOptions) Engine { return fe },
	}
	for _, fn := range opts {
		fn(&gwOpts)
	}
	gw := New(gwOpts)
	t.Cleanup(gw.Close)
	return gw, cfgPath
}

// testView 模拟持有寻址三元组的客户端（真实场景里是 TUI）。
// Gateway 自身无焦点态，所有视图方法都必须显式带键。
type testView struct {
	gw  *Gateway
	key SessionKey
}

func newTestView(gw *Gateway, sessionID string) testView {
	return testView{gw: gw, key: SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: sessionID}}
}

func (v testView) NoticeJSON() string {
	return v.gw.NoticeJSON(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) RunStateJSON() string {
	return v.gw.RunStateJSON(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) Records() []string {
	return v.gw.Records(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) Version() uint64 {
	return v.gw.Version(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) TodoJSON() string {
	return v.gw.TodoJSON(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) QueuedJSON() string {
	return v.gw.QueuedJSON(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) ConfigJSON() string     { return v.gw.ConfigJSON(v.key.AgentID) }
func (v testView) SkillItemsJSON() string { return v.gw.SkillItemsJSON(v.key.AgentID) }
func (v testView) StartupInfoJSON() (string, bool) {
	return v.gw.StartupInfoJSON(v.key.AgentID, v.key.SessionID)
}
func (v testView) ListResumeItems() string {
	return v.gw.ListResumeItems(v.key.AgentID, v.key.UserID, v.key.SessionID, false)
}
func (v testView) SubmitInput(line string) bool {
	return v.gw.SubmitInput(v.key.AgentID, v.key.UserID, v.key.SessionID, line)
}
func (v testView) Interrupt() bool {
	return v.gw.Interrupt(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) PopLastQueued() (string, bool) {
	return v.gw.PopLastQueued(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) DrainQueued() []string {
	return v.gw.DrainQueued(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) InterruptAndDrainQueued() ([]string, bool) {
	return v.gw.InterruptAndDrainQueued(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) ClearRecords() bool {
	return v.gw.ClearRecords(v.key.AgentID, v.key.UserID, v.key.SessionID)
}
func (v testView) StartGoal(objective string) error {
	return v.gw.StartGoal(v.key.AgentID, v.key.UserID, v.key.SessionID, objective)
}
func (v testView) UpdateConfig(vals map[string]string) error {
	return v.gw.UpdateConfig(v.key.AgentID, vals)
}
func (v testView) CheckoutSession(id string) error {
	return v.gw.CheckoutSession(v.key.AgentID, v.key.UserID, id)
}

// newSession 由客户端生成会话 ID 并让网关建房间，返回切换后的视图。
func (v testView) newSession(id string) testView {
	v.gw.NewSession(v.key.AgentID, v.key.UserID, id)
	v.key.SessionID = id
	return v
}

// openTestView 建立客户端首个会话视图。与 TUI 启动路径一致：只本地持键，
// 房间由首次提交或首个 sink 事件懒创建，因此启动通知仍从全局槽位可见。
func openTestView(gw *Gateway, sessionID string) testView {
	return newTestView(gw, sessionID)
}

func readNotice(t *testing.T, v testView) engine.Notice {
	t.Helper()
	var n engine.Notice
	if err := json.Unmarshal([]byte(v.NoticeJSON()), &n); err != nil {
		t.Fatalf("NoticeJSON unmarshal: %v", err)
	}
	return n
}

func readRunState(t *testing.T, v testView) RunState {
	t.Helper()
	var rs RunState
	if err := json.Unmarshal([]byte(v.RunStateJSON()), &rs); err != nil {
		t.Fatalf("RunStateJSON unmarshal: %v", err)
	}
	return rs
}

func readConfigState(t *testing.T, v testView) (string, map[string]string) {
	t.Helper()
	var cs struct {
		State  string            `json:"state"`
		Fields map[string]string `json:"fields"`
	}
	if err := json.Unmarshal([]byte(v.ConfigJSON()), &cs); err != nil {
		t.Fatalf("ConfigJSON unmarshal: %v", err)
	}
	return cs.State, cs.Fields
}

func waitKeyIdle(t *testing.T, gw *Gateway, key SessionKey) {
	t.Helper()
	key = gw.normalizeKey(key)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gw.mu.Lock()
		room := gw.rooms[key]
		gw.mu.Unlock()
		if room == nil || !room.isRunning() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("session %+v still running after 2s", key)
}

func waitRoomIdle(t *testing.T, gw *Gateway, sessionID string) {
	t.Helper()
	waitKeyIdle(t, gw, SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: sessionID})
}

func mustEnsureAgent(t *testing.T, gw *Gateway, agentID string) Engine {
	t.Helper()
	eng, err := gw.ensureAgent(context.Background(), agentID)
	if err != nil {
		t.Fatalf("ensureAgent(%q): %v", agentID, err)
	}
	return eng
}

func testAgentIDs(gw *Gateway) []string {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.catalog == nil {
		return nil
	}
	return sortedAgentIDs(gw.catalog.Agents)
}

func waitStartupInfo(t *testing.T, v testView) (string, bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if raw, ok := v.StartupInfoJSON(); ok {
			return raw, true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return v.StartupInfoJSON()
}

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
	if state, fields := readConfigState(t, v); state != BootReady || fields["model"] != "test-model" {
		t.Fatalf("ConfigJSON = (%q, %+v), want ready/test-model", state, fields)
	}
	if n := readNotice(t, v); n.Code != "obs_enabled" {
		t.Fatalf("Init notice = %+v, want obs_enabled", n)
	}
	raw, ok := waitStartupInfo(t, v)
	if !ok {
		t.Fatal("StartupInfoJSON must become ready via lazy start")
	}
	if fe.startCalls != 1 {
		t.Fatalf("startCalls after StartupInfoJSON = %d, want 1", fe.startCalls)
	}
	var info StartupInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatalf("StartupInfoJSON unmarshal: %v", err)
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
	if state != BootConfigNeeded || fields["model"] == "" || fields["vision"] != "false" {
		t.Fatalf("first startup = (%q, %+v)", state, fields)
	}
	if _, ok := v.StartupInfoJSON(); ok {
		t.Fatal("StartupInfoJSON must be false before config applied")
	}

	// 1. SaveModelFields 校验失败：返回错误供界面重试，不写盘、绝不置 fatal。
	if err := v.UpdateConfig(map[string]string{"model": ""}); err == nil {
		t.Fatal("expected save config error")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("failed UpdateConfig must not touch disk, stat err = %v", err)
	}
	if rs := readRunState(t, v); rs.Fatal != nil {
		t.Fatalf("config error must not set fatal, got %+v", rs.Fatal)
	}
	if state, _ := readConfigState(t, v); state != BootConfigNeeded {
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
	if rs := readRunState(t, v); rs.Fatal != nil {
		t.Fatalf("config validation error during first startup must not set fatal, got %+v", rs.Fatal)
	}
	if state, _ := readConfigState(t, v); state != BootConfigNeeded {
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
	if state, fields := readConfigState(t, v); state != BootReady || fields["model"] != "fixed-model" {
		t.Fatalf("state after retry = (%q, %+v)", state, fields)
	}
	var bs BootstrapState
	if err := json.Unmarshal([]byte(gw.BootstrapJSON()), &bs); err != nil {
		t.Fatalf("BootstrapJSON unmarshal: %v", err)
	}
	if len(bs.Agents) != 0 {
		t.Fatalf("after first config save must wait for explicit agent creation, got %+v", bs)
	}
	if createdID, err := gw.CreateAgent("Main"); err != nil || createdID != testAgentID {
		t.Fatalf("CreateAgent(\"Main\") = (%q, %v), want %q", createdID, err, testAgentID)
	}
	if fe.startCalls != 0 {
		t.Fatalf("CreateAgent must register lazily without starting engine, got %d calls", fe.startCalls)
	}
	// 创建首个 Agent 后由客户端建立会话，首次轮询 StartupInfoJSON 触发懒启动
	v = v.newSession("sess-first")
	if raw, ok := waitStartupInfo(t, v); !ok || !strings.Contains(raw, "fixed-model") {
		t.Fatalf("StartupInfoJSON = (%q, %v)", raw, ok)
	}
	if fe.startCalls != 1 {
		t.Fatalf("startCalls after StartupInfoJSON = %d, want 1", fe.startCalls)
	}
}

func TestGatewayRuntimeConfigUpdateRejectsBusyAndAppliesIdle(t *testing.T) {
	fe1 := newFakeEngine()
	fe2 := newFakeEngine()
	fe2.startInfo = engine.RuntimeInfo{
		Model:         "refreshed-model",
		ContextWindow: 128000,
		Endpoint:      "refreshed.example.com",
		CWD:           "/tmp/ws",
		Tools:         5,
		Skills:        1,
		MCP:           2,
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	fe1.runHandler = func(context.Context, engine.TurnRequest, engine.EngineSink) engine.TurnOutcome {
		close(entered)
		<-release
		return engine.TurnOutcomeCompleted
	}

	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	store, _ := newTestConfigStore(t, cfg)
	var idx int
	engines := []*fakeEngine{fe1, fe2}
	gw := New(Options{
		Store: store,
		EngineFactory: func(string, EngineOptions) Engine {
			fe := engines[min(idx, len(engines)-1)]
			idx++
			return fe
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	v := openTestView(gw, "sess-config")
	sidBefore := v.key.SessionID

	if !v.SubmitInput("hello") {
		t.Fatal("SubmitInput failed")
	}
	<-entered

	// 运行期 /config 若当前或共享同一预设的 Agent 在跑，直接拒绝并不写盘；空闲后再提交才会重建实例
	updated := map[string]string{
		"model":            "refreshed-model",
		"baseurl":          "https://refreshed.example.com",
		"apikey":           "sk-new",
		"apitype":          "anthropic",
		"contextwindow":    "128000",
		"reasoning_effort": "high",
		"vision":           "true",
	}
	if err := v.UpdateConfig(updated); err == nil {
		t.Fatal("runtime UpdateConfig while agent is running must be rejected")
	}
	if n := readNotice(t, v); n.Kind != engine.NoticeWarning || n.Code != "busy_config" || n.Params["agents"] != testAgentID {
		t.Fatalf("notice after busy UpdateConfig = %+v, want warning busy_config(%s)", n, testAgentID)
	}
	if _, sh1 := fakeStats(fe1); sh1 != 0 {
		t.Fatalf("busy fe1 must not shut down on rejected UpdateConfig, got shutdowns=%d", sh1)
	}
	if state, fields := readConfigState(t, v); state != BootReady || fields["model"] == "refreshed-model" {
		t.Fatalf("rejected UpdateConfig must not mutate disk config: state=%q model=%q", state, fields["model"])
	}

	close(release)
	waitRoomIdle(t, gw, sidBefore)

	if err := v.UpdateConfig(updated); err != nil {
		t.Fatalf("idle runtime UpdateConfig: %v", err)
	}
	// 运行期模型变更走进程内热换：不关闭旧 Engine、不触发 fe2 重建，直接向 fe1 推送新模型。
	if _, sh1 := fakeStats(fe1); sh1 != 0 {
		t.Fatalf("idle fe1 must hot-swap without shutdown after UpdateConfig, got shutdowns=%d", sh1)
	}
	if st2, _ := fakeStats(fe2); st2 != 0 {
		t.Fatalf("fe2 must not be started when fe1 hot-swaps in place, got %d", st2)
	}
	fe1.mu.Lock()
	hotCount := len(fe1.updatedModels)
	var hotModel string
	if hotCount > 0 {
		hotModel = fe1.updatedModels[hotCount-1].Model
	}
	fe1.mu.Unlock()
	if hotCount != 1 || hotModel != "refreshed-model" {
		t.Fatalf("fe1 updatedModels = (%d, %q), want (1, refreshed-model)", hotCount, hotModel)
	}
	if v.key.SessionID != sidBefore || len(v.Records()) != 1 {
		t.Fatalf("runtime UpdateConfig must preserve session & records: sid=%s recs=%d", v.key.SessionID, len(v.Records()))
	}
	if state, fields := readConfigState(t, v); state != BootReady || fields["model"] != "refreshed-model" || fields["vision"] != "true" {
		t.Fatalf("ConfigJSON after runtime update = (%q, %+v)", state, fields)
	}
	if n := readNotice(t, v); n.Code != "config_updated" || n.Kind != engine.NoticeSuccess {
		t.Fatalf("notice after UpdateConfig = %+v, want success config_updated", n)
	}

	if raw, ok := waitStartupInfo(t, v); !ok || !strings.Contains(raw, "refreshed-model") || !strings.Contains(raw, shortID(sidBefore)) {
		t.Fatalf("StartupInfoJSON after hot-swap = (%q, %v)", raw, ok)
	}
}

func TestGatewaySubmitInputAndInterruptLifecycle(t *testing.T) {
	fe := newFakeEngine()
	started := make(chan string, 2)
	release := make(chan struct{})
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		started <- req.RequestID
		select {
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		case <-release:
			sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "done"},
			})
			return engine.TurnOutcomeCompleted
		}
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	v := openTestView(gw, "sess-life")
	sid := v.key.SessionID

	if v.SubmitInput("") || v.SubmitInput("   ") {
		t.Fatal("empty input must be rejected")
	}
	if v.Interrupt() {
		t.Fatal("idle Interrupt must return false")
	}

	if !v.SubmitInput("hello") {
		t.Fatal("idle SubmitInput must succeed")
	}
	<-started
	if !readRunState(t, v).Running {
		t.Fatal("RunState must be Running while turn is active")
	}
	// 运行中允许排队最多 maxQueuedInputs 条，超限返回 false 并提示 queue_full
	for i := 1; i <= maxQueuedInputs; i++ {
		if !v.SubmitInput(fmt.Sprintf("queued-%d", i)) {
			t.Fatalf("busy SubmitInput #%d must queue", i)
		}
	}
	if v.SubmitInput("overflow") {
		t.Fatal("busy SubmitInput past maxQueuedInputs must be rejected")
	}
	if n := readNotice(t, v); n.Kind != engine.NoticeWarning || n.Code != "queue_full" {
		t.Fatalf("notice after queue overflow = %+v, want queue_full warning", n)
	}
	if drained := v.DrainQueued(); len(drained) != maxQueuedInputs {
		t.Fatalf("DrainQueued = %v, want %d items", drained, maxQueuedInputs)
	}
	if got := v.QueuedJSON(); got != "[]" {
		t.Fatalf("QueuedJSON after drain = %s, want []", got)
	}

	close(release)
	waitRoomIdle(t, gw, sid)

	if readRunState(t, v).Running {
		t.Fatal("RunState must be idle after turn finishes")
	}
	if recs := v.Records(); len(recs) != 2 {
		t.Fatalf("records = %d, want 2 (user + assistant)", len(recs))
	}

	// 新一轮运行测试 Interrupt
	block := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		started <- req.RequestID
		<-ctx.Done()
		close(block)
		return engine.TurnOutcomeCancelled
	}
	fe.mu.Unlock()

	if !v.SubmitInput("cancel me") {
		t.Fatal("second SubmitInput must succeed")
	}
	reqID := <-started
	if !v.Interrupt() {
		t.Fatal("running Interrupt must return true")
	}
	<-block
	waitRoomIdle(t, gw, sid)

	if n := readNotice(t, v); n.Kind != NoticeCancelled {
		t.Fatalf("notice after interrupt = %+v, want cancelled", n)
	}
	fe.mu.Lock()
	cancelled := append([]string(nil), fe.cancelledIDs...)
	fe.mu.Unlock()
	if len(cancelled) != 1 || cancelled[0] != reqID {
		t.Fatalf("Engine.Cancel received %v, want [%s]", cancelled, reqID)
	}
}

func TestGatewayImmediateInterruptDoesNotDropCancel(t *testing.T) {
	fe := newFakeEngine()
	sawCancelledCtx := make(chan bool, 1)
	fe.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		select {
		case <-ctx.Done():
			sawCancelledCtx <- true
			return engine.TurnOutcomeCancelled
		case <-time.After(500 * time.Millisecond):
			sawCancelledCtx <- false
			return engine.TurnOutcomeCompleted
		}
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-fastcancel")

	if !v.SubmitInput("fast cancel") {
		t.Fatal("SubmitInput failed")
	}
	if !v.Interrupt() {
		t.Fatal("immediate Interrupt must return true")
	}
	if !<-sawCancelledCtx {
		t.Fatal("RunTurn did not observe cancelled ctx")
	}
	waitRoomIdle(t, gw, v.key.SessionID)
	if n := readNotice(t, v); n.Kind != NoticeCancelled {
		t.Fatalf("notice = %+v, want cancelled", n)
	}
}

func TestGatewayNewClearGoalResumeAndMonotonicVersion(t *testing.T) {
	fe := newFakeEngine()
	tsOld := time.Date(2026, 12, 10, 8, 30, 0, 0, time.Local)
	longTitle := strings.Repeat("字", 45) + "\nnext line"
	fe.sessions = []engine.SessionMeta{
		{ID: "sess-1234567890", FirstText: longTitle, UpdatedAt: tsOld},
		{ID: "sess-empty", FirstText: "", UpdatedAt: tsOld.Add(-time.Hour)},
	}
	fe.snapshots["sess-1234567890"] = &engine.SessionSnapshot{
		ID: "sess-1234567890",
		Records: []engine.Record{
			{Type: engine.RecUser, Text: "old prompt"},
			{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "old reply"}},
		},
		Todos: []todo.Item{{Content: "resumed task", Status: todo.StatusInProgress}},
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-orig")

	// /new 由客户端生成新会话 ID：新房间只留 /new 记录，旧房间不受影响（切换不阻塞）
	fe.currentSink().OnRecord(engine.EventScope{UserID: "uid-test", SessionID: "sess-orig"}, engine.Record{Type: engine.RecUser, Text: "old"})
	vBeforeNew := v.Version()
	oldRecs := len(v.Records())
	v = v.newSession("sess-new")
	if v.Version() <= vBeforeNew {
		t.Fatalf("new session version = %d, want > %d", v.Version(), vBeforeNew)
	}
	if recs := v.Records(); len(recs) != 1 || !strings.Contains(recs[0], `"cmd":"new"`) {
		t.Fatalf("records after /new = %v", recs)
	}
	if n := readNotice(t, v); n.Kind != NoticeNewConversation {
		t.Fatalf("notice = %+v, want new_conversation", n)
	}
	if got := len(newTestView(gw, "sess-orig").Records()); got != oldRecs {
		t.Fatalf("switching away must not touch the old room: %d records, want %d", got, oldRecs)
	}

	// 验证 ClearRecords
	vBeforeClear := v.Version()
	if !v.ClearRecords() {
		t.Fatal("ClearRecords must succeed")
	}
	if len(v.Records()) != 0 || v.Version() <= vBeforeClear {
		t.Fatalf("ClearRecords did not clear/bump version")
	}
	if n := readNotice(t, v); n.Kind != NoticeClear {
		t.Fatalf("notice = %+v, want cleared", n)
	}

	// 验证 StartGoal
	if err := v.StartGoal("   "); err == nil {
		t.Fatal("empty goal must fail")
	}
	if n := readNotice(t, v); n.Code != "goal_usage" {
		t.Fatalf("empty goal notice = %+v, want goal_usage", n)
	}
	if err := v.StartGoal("  finish refactor "); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	if got := fe.goals["uid-test|"+v.key.SessionID]; got != "finish refactor" {
		t.Fatalf("goal objective = %q, want finish refactor", got)
	}
	if n := readNotice(t, v); n.Code != "goal_started" {
		t.Fatalf("goal notice = %+v, want goal_started", n)
	}

	// 验证 ListResumeItems 格式化（40 runes 截断、空文本占位、本地时间）
	var items []ResumeItem
	if err := json.Unmarshal([]byte(v.ListResumeItems()), &items); err != nil {
		t.Fatalf("ListResumeItems unmarshal: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("resume items = %d, want 2", len(items))
	}
	if items[0].Title != strings.Repeat("字", 40)+"…" || items[0].UpdatedAt != "12-10 08:30" || items[0].Current {
		t.Fatalf("item[0] = %+v", items[0])
	}
	if items[1].Title != "(no text message)" {
		t.Fatalf("item[1] = %+v, want empty title placeholder", items[1])
	}

	// 验证 CheckoutSession 跨会话切换：版本号只增不减、水合记录与 todo、更新 StartupInfo
	vBeforeCheckout := v.Version()
	if err := v.CheckoutSession("sess-1234567890"); err != nil {
		t.Fatalf("CheckoutSession: %v", err)
	}
	// 网关无焦点态：客户端自己换键后才读到目标会话
	v = newTestView(gw, "sess-1234567890")
	if v.Version() <= vBeforeCheckout {
		t.Fatalf("version must strictly increase across session checkout: before=%d after=%d", vBeforeCheckout, v.Version())
	}
	if len(v.Records()) != 2 {
		t.Fatalf("replayed records = %d, want 2", len(v.Records()))
	}
	if !strings.Contains(v.TodoJSON(), "resumed task") {
		t.Fatalf("TodoJSON after resume = %s", v.TodoJSON())
	}
	if n := readNotice(t, v); n.Code != "resumed" || n.Params["id"] != "sess-123" {
		t.Fatalf("resumed notice = %+v", n)
	}
	if raw, ok := v.StartupInfoJSON(); !ok || !strings.Contains(raw, `"session":"sess-123"`) {
		t.Fatalf("StartupInfoJSON after resume = (%q, %v)", raw, ok)
	}

	// 验证 ListResumeItems 空列表与错误分支
	fe.mu.Lock()
	fe.sessions = nil
	fe.mu.Unlock()
	if got := v.ListResumeItems(); got != "[]" {
		t.Fatalf("empty ListResumeItems = %s, want []", got)
	}
	if n := readNotice(t, v); n.Code != "resume_empty" {
		t.Fatalf("empty resume notice = %+v, want resume_empty", n)
	}

	fe.mu.Lock()
	fe.listErr = errors.New("db down")
	fe.mu.Unlock()
	if got := v.ListResumeItems(); got != "[]" {
		t.Fatalf("error ListResumeItems = %s, want []", got)
	}
	if n := readNotice(t, v); n.Code != "resume_failed" || n.Params["err"] != "db down" {
		t.Fatalf("ListResumeItems error notice = %+v, want resume_failed", n)
	}

	// 验证 goal_failed 与 SkillItemsJSON
	fe.mu.Lock()
	fe.goalErr = errors.New("goal storage broken")
	fe.skills = []engine.SkillItem{{Cmd: "lint", Desc: "run linter"}}
	fe.mu.Unlock()
	if err := v.StartGoal("failing"); err == nil {
		t.Fatal("StartGoal error must propagate")
	}
	if n := readNotice(t, v); n.Code != "goal_failed" || n.Params["err"] != "goal storage broken" {
		t.Fatalf("goal_failed notice = %+v", n)
	}
	if sk := v.SkillItemsJSON(); !strings.Contains(sk, `"cmd":"lint"`) {
		t.Fatalf("SkillItemsJSON = %s, want lint skill", sk)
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
	key := SessionKey{AgentID: testAgentID, UserID: "u-smoke", SessionID: "smoke-sid"}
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
	if recs := v.Records(); len(recs) == 0 || !strings.Contains(recs[0], "runner is not ready") {
		t.Fatalf("EngineSink did not route error record into Gateway room: %v", recs)
	}

	if got := v.SkillItemsJSON(); got != "[]" {
		t.Fatalf("SkillItemsJSON before Init = %s, want []", got)
	}
	if err := v.UpdateConfig(map[string]string{}); err == nil {
		t.Fatal("UpdateConfig in BootBooting state must fail")
	}
}

func TestGatewaySessionOpMutualExclusion(t *testing.T) {
	fe := newFakeEngine()
	enteredLoad := make(chan struct{})
	releaseLoad := make(chan struct{})
	fe.loadHook = func(context.Context, string, string) (*engine.SessionSnapshot, error) {
		close(enteredLoad)
		<-releaseLoad
		return &engine.SessionSnapshot{ID: "target"}, nil
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	v := newTestView(gw, "target")

	checkoutDone := make(chan error, 1)
	go func() {
		checkoutDone <- v.CheckoutSession("target")
	}()
	<-enteredLoad

	if v.SubmitInput("blocked") {
		t.Fatal("SubmitInput must be rejected while CheckoutSession holds the room slot")
	}
	if v.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while slot held")
	}
	if err := v.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while slot held")
	}
	if err := v.CheckoutSession("target"); err == nil {
		t.Fatal("concurrent CheckoutSession on the same room must be rejected")
	}
	// 换到别的房间不受阻：切换不再被其它会话的在途操作绑架
	if !gw.NewSession(v.key.AgentID, v.key.UserID, "sess-elsewhere") {
		t.Fatal("opening a different room must not be blocked by this room's slot")
	}

	close(releaseLoad)
	if err := <-checkoutDone; err != nil {
		t.Fatalf("CheckoutSession failed: %v", err)
	}
	if !v.ClearRecords() {
		t.Fatal("slot must be released after CheckoutSession")
	}

	// 运行中 turn 独占本会话槽位，阻止本会话的变更
	turnStarted := make(chan struct{})
	turnRelease := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(context.Context, engine.TurnRequest, engine.EngineSink) engine.TurnOutcome {
		close(turnStarted)
		<-turnRelease
		return engine.TurnOutcomeCompleted
	}
	fe.mu.Unlock()

	if !v.SubmitInput("running") {
		t.Fatal("SubmitInput failed")
	}
	<-turnStarted

	if v.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while running")
	}
	if err := v.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while running")
	}
	if err := v.CheckoutSession("target"); err == nil {
		t.Fatal("CheckoutSession must be rejected while running")
	}
	if !gw.NewSession(v.key.AgentID, v.key.UserID, "sess-while-running") {
		t.Fatal("switching to a new room must stay possible while another turn runs")
	}

	close(turnRelease)
	waitRoomIdle(t, gw, v.key.SessionID)

	// CheckoutSession 失败必须释放槽位
	fe.mu.Lock()
	fe.loadHook = nil
	fe.loadErr = errors.New("missing")
	fe.mu.Unlock()
	if err := v.CheckoutSession("missing"); err == nil {
		t.Fatal("missing session must fail")
	}
	if !v.ClearRecords() {
		t.Fatal("failed CheckoutSession must release slot")
	}
}

func TestGatewayTodoDismissOnSubmitAndReappear(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-todo")
	sid := v.key.SessionID

	completed := []todo.Item{{Content: "task a", Status: todo.StatusCompleted}}
	fe.currentSink().OnTodoSnapshot(engine.EventScope{UserID: "uid-test", SessionID: sid}, completed)

	var got []todo.Item
	if err := json.Unmarshal([]byte(v.TodoJSON()), &got); err != nil {
		t.Fatalf("TodoJSON: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("completed todo must stay visible before next submit, got %+v", got)
	}

	if !v.SubmitInput("next turn") {
		t.Fatal("SubmitInput failed")
	}
	waitRoomIdle(t, gw, sid)
	if js := v.TodoJSON(); js != "[]" {
		t.Fatalf("completed todo must hide after next submit, got %s", js)
	}

	// 新一轮 todo_write（哪怕内容一致）重新可见
	fe.currentSink().OnTodoSnapshot(engine.EventScope{UserID: "uid-test", SessionID: sid}, completed)
	if js := v.TodoJSON(); js == "[]" {
		t.Fatal("new OnTodoSnapshot must clear dismissed state")
	}
}

func TestGatewayDiscardDeltasAndScopedNoticeCleanup(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-deltas")
	sid := v.key.SessionID
	sink := fe.currentSink()
	scope := engine.EventScope{UserID: "uid-test", SessionID: sid}

	sink.OnRecord(scope, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "prior"}})
	sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "d1"}})
	sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "d2"}})
	sink.OnDiscardDeltas(scope)

	recs := v.Records()
	if len(recs) != 1 || !strings.Contains(recs[0], "prior") {
		t.Fatalf("trailing deltas must be discarded cleanly, got %v", recs)
	}

	// taskrun_guard 设置并按 Source 清除
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeWarning, Source: engine.NoticeSourceTaskRun, Code: "taskrun_waiting"})
	if n := readNotice(t, v); n.Code != "taskrun_waiting" {
		t.Fatalf("waiting notice = %+v", n)
	}
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeNone, Source: engine.NoticeSourceTaskRun})
	if n := readNotice(t, v); n.Kind != engine.NoticeNone {
		t.Fatalf("notice after scoped clear = %+v, want none", n)
	}

	// 不同 Source 的通知不被误清
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeWarning, Code: "other_warning"})
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeNone, Source: engine.NoticeSourceTaskRun})
	if n := readNotice(t, v); n.Kind != engine.NoticeWarning || n.Code != "other_warning" {
		t.Fatalf("other source notice was clobbered: %+v", n)
	}
}

func TestGatewayMultiSessionConcurrencyAndIsolation(t *testing.T) {
	fe := newFakeEngine()
	s1Entered := make(chan struct{})
	s2Entered := make(chan struct{})
	var s1Once, s2Once sync.Once
	releaseBoth := make(chan struct{})
	var mu sync.Mutex
	var s1Prompts []string

	fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		switch req.SessionID {
		case "s1":
			mu.Lock()
			s1Prompts = append(s1Prompts, req.Prompt)
			mu.Unlock()
			s1Once.Do(func() { close(s1Entered) })
		case "s2":
			s2Once.Do(func() { close(s2Entered) })
		}
		<-releaseBoth
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "reply:" + req.SessionID},
		})
		sink.OnTodoSnapshot(scope, []todo.Item{{Content: "todo:" + req.SessionID, Status: todo.StatusInProgress}})
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	if _, ok := gw.Submit(SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"}, "hi s1"); !ok {
		t.Fatal("Submit s1 failed")
	}
	if _, ok := gw.Submit(SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s2"}, "hi s2"); !ok {
		t.Fatal("Submit s2 failed")
	}
	<-s1Entered
	<-s2Entered

	// 同会话运行中提交进入 s1 队列（不并发起第二轮、也不串入 s2）
	if _, ok := gw.Submit(SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"}, "queued s1"); !ok {
		t.Fatal("concurrent submit on s1 must queue")
	}
	if q1 := gw.QueuedJSON(testAgentID, "uid-test", "s1"); q1 != `["queued s1"]` {
		t.Fatalf("s1 QueuedJSON = %s, want [\"queued s1\"]", q1)
	}
	if q2 := gw.QueuedJSON(testAgentID, "uid-test", "s2"); q2 != "[]" {
		t.Fatalf("s2 QueuedJSON = %s, want []", q2)
	}
	mu.Lock()
	if len(s1Prompts) != 1 {
		t.Fatalf("s1 must not launch concurrent RunTurn while active: prompts=%v", s1Prompts)
	}
	mu.Unlock()

	close(releaseBoth)
	waitRoomIdle(t, gw, "s1")
	waitRoomIdle(t, gw, "s2")

	mu.Lock()
	if len(s1Prompts) != 2 || s1Prompts[0] != "hi s1" || s1Prompts[1] != "queued s1" {
		t.Fatalf("s1 sequential prompts = %v, want [hi s1, queued s1]", s1Prompts)
	}
	mu.Unlock()

	r1 := gw.getOrCreateRoom(SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"})
	r2 := gw.getOrCreateRoom(SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s2"})
	if recs := r1.recordsSnapshot(); len(recs) != 4 || recs[1].Msg.Content != "reply:s1" || recs[2].Text != "queued s1" {
		t.Fatalf("s1 records = %+v", recs)
	}
	if recs := r2.recordsSnapshot(); len(recs) != 2 || recs[1].Msg.Content != "reply:s2" {
		t.Fatalf("s2 records = %+v", recs)
	}
	if !strings.Contains(r1.todoJSON(), "todo:s1") || strings.Contains(r1.todoJSON(), "todo:s2") {
		t.Fatalf("s1 todo leaked: %s", r1.todoJSON())
	}
	if !strings.Contains(r2.todoJSON(), "todo:s2") || strings.Contains(r2.todoJSON(), "todo:s1") {
		t.Fatalf("s2 todo leaked: %s", r2.todoJSON())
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

	gw.Submit(SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"}, "m1")
	gw.Submit(SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s2"}, "m2")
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

	keyMain := SessionKey{AgentID: "main", UserID: "alice", SessionID: "chat-1"}
	keyOps := SessionKey{AgentID: "ops", UserID: "bob", SessionID: "chat-1"}
	if _, ok := gw.Submit(keyMain, "hello main"); !ok {
		t.Fatal("Submit main failed")
	}
	if _, ok := gw.Submit(keyOps, "hello ops"); !ok {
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
	if len(mainOpts.HostTools) != 5 || mainOpts.BuiltinSkills == nil {
		t.Fatalf("main options = %+v, want 5 host tools and non-nil BuiltinSkills", mainOpts)
	}
	if len(opsOpts.HostTools) != 5 || opsOpts.BuiltinSkills == nil {
		t.Fatalf("ops options = %+v, want 5 host tools and non-nil BuiltinSkills", opsOpts)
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
	opsView := testView{gw: gw, key: SessionKey{AgentID: "ops", UserID: "bob", SessionID: "chat-ops"}}
	if raw, ok := opsView.StartupInfoJSON(); !ok || !strings.Contains(raw, "claude-sonnet-4-6") || !strings.Contains(raw, `"agent":"ops"`) {
		t.Fatalf("StartupInfoJSON after agent switch = (%q, %v)", raw, ok)
	}
	if raw, ok := (testView{gw: gw, key: keyMain}).StartupInfoJSON(); !ok || !strings.Contains(raw, "deepseek-reasoner") {
		t.Fatalf("main banner must be unaffected by the client switching to ops: (%q, %v)", raw, ok)
	}
	if len(gw.room(keyMain).recordsSnapshot()) != 2 {
		t.Fatal("switching the client target must not disturb the main room")
	}
}

func TestGatewayMultiUserIsolationOnSameAgent(t *testing.T) {
	fe := newFakeEngine()
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "for-" + req.UserID},
		})
		return engine.TurnOutcomeCompleted
	}
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	keyA := SessionKey{AgentID: "main", UserID: "user-A", SessionID: "same-channel"}
	keyB := SessionKey{AgentID: "main", UserID: "user-B", SessionID: "same-channel"}
	if _, ok := gw.Submit(keyA, "hi A"); !ok {
		t.Fatal("Submit A failed")
	}
	if _, ok := gw.Submit(keyB, "hi B"); !ok {
		t.Fatal("Submit B failed")
	}
	waitKeyIdle(t, gw, keyA)
	waitKeyIdle(t, gw, keyB)

	recsA := gw.room(keyA).recordsSnapshot()
	recsB := gw.room(keyB).recordsSnapshot()
	if len(recsA) != 2 || recsA[1].Msg.Content != "for-user-A" {
		t.Fatalf("user-A room = %+v", recsA)
	}
	if len(recsB) != 2 || recsB[1].Msg.Content != "for-user-B" {
		t.Fatalf("user-B room = %+v", recsB)
	}
}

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
	disk, err := LoadGatewayConfig(cfgPath)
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

func TestGatewayStartGoalDoesNotDisturbOtherSessions(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	fg := openTestView(gw, "fg-sess")
	fg.ClearRecords() // 先物化前台房间，版本号才取自房间而非进程计数器
	fgRecs := len(fg.Records())
	fgVersion := fg.Version()

	bgKey := SessionKey{AgentID: "main", UserID: "im-u2", SessionID: "bg-sess"}
	if err := gw.StartGoal(bgKey.AgentID, bgKey.UserID, bgKey.SessionID, "  monitor service health "); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	if got := len(fg.Records()); got != fgRecs {
		t.Fatalf("background goal disturbed the foreground room: %d records, want %d", got, fgRecs)
	}
	if fg.Version() != fgVersion {
		t.Fatalf("background goal bumped the foreground version: %d -> %d", fgVersion, fg.Version())
	}
	if got := fe.goals["im-u2|bg-sess"]; got != "monitor service health" {
		t.Fatalf("bg goal = %q, want monitor service health", got)
	}
}

func TestListResumeItemsFiltersByWorkspace(t *testing.T) {
	fe := newFakeEngine()
	fe.startInfo.CWD = "/ws/current"
	fe.sessions = []engine.SessionMeta{
		{ID: "here-1", FirstText: "in this workspace", Workspace: "/ws/current"},
		{ID: "elsewhere", FirstText: "other project", Workspace: "/ws/other"},
		{ID: "legacy", FirstText: "untagged old session"},
	}
	gw, _ := newSingleFakeGateway(t, fe, true)
	gw.store.opts.WorkDir = "/ws/current"
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	var filtered []ResumeItem
	raw := gw.ListResumeItems(testAgentID, "uid-test", "here-1", false)
	if err := json.Unmarshal([]byte(raw), &filtered); err != nil {
		t.Fatalf("unmarshal filtered: %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("filtered items = %+v, want the current workspace plus untagged legacy", filtered)
	}
	for _, it := range filtered {
		if it.ID == "elsewhere" {
			t.Fatal("other workspace must be hidden by default")
		}
		if it.ID == "here-1" && !it.Current {
			t.Fatal("the addressed session must be marked current")
		}
	}

	var all []ResumeItem
	if err := json.Unmarshal([]byte(gw.ListResumeItems(testAgentID, "uid-test", "here-1", true)), &all); err != nil {
		t.Fatalf("unmarshal all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("all-workspace items = %d, want 3", len(all))
	}
	for _, it := range all {
		if it.ID == "elsewhere" && it.Workspace != "/ws/other" {
			t.Fatalf("workspace must be exposed for cross-project display: %+v", it)
		}
	}
}

func TestCheckoutSessionHydratesOrErrors(t *testing.T) {
	fe := newFakeEngine()
	fe.snapshots["stored"] = &engine.SessionSnapshot{
		ID:      "stored",
		Records: []engine.Record{{Type: engine.RecUser, Text: "old prompt"}},
		Todos:   []todo.Item{{Content: "restored task", Status: todo.StatusInProgress}},
	}
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	// 存储里有历史：水合记录与 todo，并发 resumed 通知
	if err := gw.CheckoutSession(testAgentID, "uid-test", "stored"); err != nil {
		t.Fatalf("CheckoutSession(stored): %v", err)
	}
	v := newTestView(gw, "stored")
	if recs := v.Records(); len(recs) != 1 || !strings.Contains(recs[0], "old prompt") {
		t.Fatalf("hydrated records = %v", recs)
	}
	if !strings.Contains(v.TodoJSON(), "restored task") {
		t.Fatalf("hydrated todo = %s", v.TodoJSON())
	}
	if n := readNotice(t, v); n.Code != "resumed" {
		t.Fatalf("notice = %+v, want resumed", n)
	}

	// 不存在的会话：CheckoutSession 报错且记入房间错误日志
	if err := gw.CheckoutSession(testAgentID, "uid-test", "missing-id"); err == nil {
		t.Fatal("CheckoutSession(missing) must fail")
	}

	// 未知 Agent：拒绝并给 agent_unknown 通知
	if err := gw.CheckoutSession("ghost", "uid-test", "whatever"); err == nil {
		t.Fatal("CheckoutSession on an unknown agent must fail")
	}
	if n := readNotice(t, v); n.Code != "agent_unknown" || n.Params["id"] != "ghost" {
		t.Fatalf("notice = %+v, want agent_unknown for ghost", n)
	}
}

func TestBootstrapJSONExposesDefaultsAndAgents(t *testing.T) {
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

	raw := gw.BootstrapJSON()
	if strings.Contains(raw, `"defaultUser"`) || strings.Contains(raw, `"workspace"`) {
		t.Fatalf("BootstrapJSON must not expose defaultUser or workspace: %s", raw)
	}
	var bs BootstrapState
	if err := json.Unmarshal([]byte(raw), &bs); err != nil {
		t.Fatalf("BootstrapJSON unmarshal: %v", err)
	}
	if bs.State != BootReady {
		t.Fatalf("bootstrap = %+v, want ready", bs)
	}
	if len(bs.Agents) != 2 || bs.Agents[0].ID != testAgentID || bs.Agents[0].Name != "HyperBot" || bs.Agents[0].Running ||
		bs.Agents[1].ID != "ops" || bs.Agents[1].Name != "OpsBot" || bs.Agents[1].Running {
		t.Fatalf("bootstrap agents = %+v, want main and ops idle in id order", bs.Agents)
	}
}

func TestBootstrapJSONReportsAgentRunningState(t *testing.T) {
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

	if _, ok := gw.Submit(SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "s-run"}, "long task"); !ok {
		t.Fatal("Submit ops failed")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ops turn to start")
	}

	var bs BootstrapState
	if err := json.Unmarshal([]byte(gw.BootstrapJSON()), &bs); err != nil {
		t.Fatalf("BootstrapJSON unmarshal: %v", err)
	}
	if len(bs.Agents) != 2 || bs.Agents[0].Running || !bs.Agents[1].Running {
		t.Fatalf("expected main idle and ops running during turn, got %+v", bs.Agents)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var after BootstrapState
		if err := json.Unmarshal([]byte(gw.BootstrapJSON()), &after); err == nil && len(after.Agents) == 2 && !after.Agents[1].Running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ops still reported running after turn completion: %s", gw.BootstrapJSON())
}

func TestGatewayInitPartialModelAndEmptyAgentsCreateFlow(t *testing.T) {
	// 1. 磁盘已有 gateway.json 但缺少 apikey：进 BootConfigNeeded 并预填已有字段（apikey 留空防误提交）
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
	var cs struct {
		State  string            `json:"state"`
		Fields map[string]string `json:"fields"`
	}
	if err := json.Unmarshal([]byte(gw1.ConfigJSON("")), &cs); err != nil {
		t.Fatal(err)
	}
	if cs.State != BootConfigNeeded || cs.Fields["model"] != "gpt-4o" || cs.Fields["apikey"] != "" {
		t.Fatalf("unexpected partial ConfigJSON: %+v", cs)
	}

	// 通过 UpdateConfig 补全 apikey 后以空 Agent 清单进入 BootReady，待客户端显式 CreateAgent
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
	var bs1 BootstrapState
	_ = json.Unmarshal([]byte(gw1.BootstrapJSON()), &bs1)
	if bs1.State != BootReady || len(bs1.Agents) != 0 {
		t.Fatalf("after filling empty-agent config = %+v, want ready with 0 agents", bs1)
	}
	createdID, err := gw1.CreateAgent("Research Bot")
	if err != nil || createdID != "research-bot" {
		t.Fatalf("CreateAgent(\"Research Bot\") = (%q, %v), want research-bot", createdID, err)
	}
	_ = json.Unmarshal([]byte(gw1.BootstrapJSON()), &bs1)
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
	var bs2 BootstrapState
	_ = json.Unmarshal([]byte(gw2.BootstrapJSON()), &bs2)
	if bs2.State != BootReady || len(bs2.Agents) != 0 {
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

func TestVersionForNonexistentRoomReturnsZeroAndIgnoresOtherSessions(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	if got := gw.Version(testAgentID, "uid-test", "not-opened"); got != 0 {
		t.Fatalf("Version of unopened room = %d, want 0", got)
	}
	fe.currentSink().OnRecord(engine.EventScope{UserID: "uid-test", SessionID: "other"}, engine.Record{Type: engine.RecDelta, Text: "x"})
	if got := gw.Version(testAgentID, "uid-test", "not-opened"); got != 0 {
		t.Fatalf("Version of unopened room changed after activity elsewhere: %d, want 0", got)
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

	key := SessionKey{AgentID: testAgentID, UserID: "uid-sr", SessionID: "s-reload"}
	reqID, ok := gw.Submit(key, "hi")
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
	retiredLen := len(gw.retired)
	gw.mu.Unlock()
	if active != newEng || retiredLen != 0 {
		t.Fatalf("rejected mid-turn Reload must leave active=newEng retired=0, got active=%v retired=%d", active == newEng, retiredLen)
	}

	if !gw.InterruptKey(key) {
		t.Fatal("InterruptKey must succeed on running engine")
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

func TestGatewayRejectsEmptyUserID(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	if reqID, ok := gw.Submit(SessionKey{AgentID: testAgentID, UserID: "  ", SessionID: "s-1"}, "hi"); ok || reqID != "" {
		t.Fatalf("Submit with empty userID = (%q, %v), want rejected", reqID, ok)
	}
	if gw.InterruptKey(SessionKey{AgentID: testAgentID, UserID: "", SessionID: "s-1"}) {
		t.Fatal("InterruptKey with empty userID must return false")
	}
	if gw.NewSession(testAgentID, " ", "s-1") {
		t.Fatal("NewSession with empty userID must return false")
	}
	if gw.ClearRecords(testAgentID, "", "s-1") {
		t.Fatal("ClearRecords with empty userID must return false")
	}
	if err := gw.CheckoutSession(testAgentID, "", "s-1"); err == nil {
		t.Fatal("CheckoutSession with empty userID must return error")
	}
	if err := gw.StartGoal(testAgentID, " ", "s-1", "do work"); err == nil {
		t.Fatal("StartGoal with empty userID must return error")
	}
	if _, err := gw.ListSessionsFor(context.Background(), testAgentID, "", ""); err == nil {
		t.Fatal("ListSessionsFor with empty userID must return error")
	}
	if raw := gw.ListResumeItems(testAgentID, "", "s-1", false); raw != "[]" {
		t.Fatalf("ListResumeItems with empty userID = %q, want []", raw)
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

	// 1. broken 首次 StartupInfoJSON 触发异步启动失败：发出 agent_start_failed 通知，且后续轮询不重复启动
	brokenView := testView{gw: gw, key: SessionKey{AgentID: "broken", UserID: "u1", SessionID: "s-b1"}}
	if raw, ok := brokenView.StartupInfoJSON(); ok || raw != "" {
		t.Fatalf("initial StartupInfoJSON(broken) = (%q, %v), want empty/false", raw, ok)
	}
	select {
	case <-brokenDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for broken lazy start attempt")
	}

	deadline := time.Now().Add(2 * time.Second)
	var failNotice engine.Notice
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
		if _, ok := brokenView.StartupInfoJSON(); ok {
			t.Fatal("broken StartupInfoJSON must stay false after failure")
		}
	}
	time.Sleep(20 * time.Millisecond)
	hookMu.Lock()
	gotBrokenCount := brokenStartCount
	hookMu.Unlock()
	if gotBrokenCount != 1 {
		t.Fatalf("broken StartupInfoJSON polling must not spin-retry start, got %d", gotBrokenCount)
	}

	// 2. broken 失败完全不影响 main 正常启动使用
	mainView := testView{gw: gw, key: SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-m1"}}
	if raw, ok := waitStartupInfo(t, mainView); !ok || !strings.Contains(raw, "main-model") {
		t.Fatalf("main StartupInfoJSON = (%q, %v), want main-model", raw, ok)
	}

	// 3. 修复 broken 后显式 Submit 清除失败标记并恢复成功
	hookMu.Lock()
	brokenShouldFail = false
	hookMu.Unlock()
	brokenKey := SessionKey{AgentID: "broken", UserID: "u1", SessionID: "s-b2"}
	if _, ok := gw.Submit(brokenKey, "retry broken"); !ok {
		t.Fatal("Submit(broken) failed")
	}
	waitKeyIdle(t, gw, brokenKey)
	if raw, ok := brokenView.StartupInfoJSON(); !ok || !strings.Contains(raw, "broken-recovered") {
		t.Fatalf("broken StartupInfoJSON after recovery = (%q, %v)", raw, ok)
	}

	// 4. 并发调用 Submit / ListSessionsFor / ensureAgent 只触发一次 ops Engine.Start（singleflight）
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 2; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := SessionKey{AgentID: "ops", UserID: "u1", SessionID: fmt.Sprintf("ops-s-%d", idx)}
			if _, ok := gw.Submit(key, "hi ops"); !ok {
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

		key1 := SessionKey{AgentID: testAgentID, UserID: "u1", SessionID: "s-cancel"}
		key2 := SessionKey{AgentID: testAgentID, UserID: "u2", SessionID: "s-keep"}
		if _, ok := gw.Submit(key1, "cancel during cold start"); !ok {
			t.Fatal("Submit(key1) failed")
		}
		select {
		case <-startEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for cold start entry")
		}

		if !gw.InterruptKey(key1) {
			t.Fatal("InterruptKey(key1) during cold start must return true")
		}
		// 仅中断 key1 等待轮次，必须立刻结束，而不必等待 Start 完成
		waitKeyIdle(t, gw, key1)
		if n := readNotice(t, testView{gw: gw, key: key1}); n.Kind != NoticeCancelled {
			t.Fatalf("cancelled cold start notice = %+v, want NoticeCancelled", n)
		}

		// 同时发起 key2 请求复用同一个 in-flight 启动，放行后 key2 正常完成
		if _, ok := gw.Submit(key2, "continue"); !ok {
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

		v := testView{gw: gw, key: SessionKey{AgentID: testAgentID, UserID: "u1", SessionID: "s-close"}}
		v.StartupInfoJSON()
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

func TestGatewayQueuedInputSteerAndTailContinuation(t *testing.T) {
	// 1. 验证 SteerSink（DrainSteer -> RestoreSteer -> OnSteerConsumed）完整流转
	fe1 := newFakeEngine()
	fe2 := newFakeEngine()
	turn1Entered := make(chan struct{})
	releaseTurn1 := make(chan struct{})

	var mu sync.Mutex
	var fe1Prompts []string
	var fe2Prompts []string

	var v testView
	fe1.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		fe1Prompts = append(fe1Prompts, req.Prompt)
		mu.Unlock()
		close(turn1Entered)
		<-releaseTurn1

		steerSink, ok := sink.(engine.SteerSink)
		if !ok {
			t.Fatal("hub sink must implement engine.SteerSink")
		}
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		got := steerSink.DrainSteer(scope)
		if len(got) != 1 || got[0] != "steer-msg" {
			t.Fatalf("DrainSteer = %v, want [steer-msg]", got)
		}
		// 模拟注入失败回滚后，再追加新入队消息，必须保序放在后面
		steerSink.RestoreSteer(scope)
		if !v.SubmitInput("after-restore") {
			t.Fatal("submit after RestoreSteer failed")
		}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "turn1 done"},
		})
		return engine.TurnOutcomeCompleted
	}

	fe2.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		fe2Prompts = append(fe2Prompts, req.Prompt)
		mu.Unlock()
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "turn2 on reloaded engine"},
		})
		return engine.TurnOutcomeCompleted
	}

	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.Model = "test-model"
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	store, _ := newTestConfigStore(t, cfg)
	var idx int
	gw := New(Options{
		Store: store,
		EngineFactory: func(string, EngineOptions) Engine {
			mu.Lock()
			defer mu.Unlock()
			idx++
			if idx == 1 {
				return fe1
			}
			return fe2
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	v = openTestView(gw, "sess-tail")
	if !v.SubmitInput("initial") {
		t.Fatal("initial SubmitInput failed")
	}
	<-turn1Entered

	if !v.SubmitInput("steer-msg") {
		t.Fatal("queued SubmitInput failed")
	}
	// 运行中经 turn 内宿主工具触发旧 fe1 退役，并在本轮结束后自动切换到 fe2 续跑合并队列
	if _, err := gw.toolUpsertMCP(context.Background(), testAgentID, mcpUpsertRequest{
		Kind:     "http",
		Name:     "docs",
		Endpoint: "https://mcp.example.com",
	}); err != nil {
		t.Fatalf("toolUpsertMCP during active turn failed: %v", err)
	}

	close(releaseTurn1)
	// RestoreSteer 退回后，再追加入队应位于 steer-msg 之后；等待续跑全部完成
	waitRoomIdle(t, gw, v.key.SessionID)

	mu.Lock()
	if len(fe1Prompts) != 1 || fe1Prompts[0] != "initial" {
		t.Fatalf("fe1Prompts = %v, want [initial]", fe1Prompts)
	}
	if len(fe2Prompts) != 1 || fe2Prompts[0] != "steer-msg\n\nafter-restore" {
		t.Fatalf("fe2Prompts = %v, want [steer-msg\\n\\nafter-restore] on reloaded engine", fe2Prompts)
	}
	mu.Unlock()

	// 2. 再测一次多条排队消息在无工具终态结束时按 "\n\n" 合并续跑，以及 OnSteerConsumed 清理
	fe2Turn1Entered := make(chan struct{})
	releaseFe2Turn1 := make(chan struct{})
	var mergedPrompts []string
	var call int
	fe2.mu.Lock()
	fe2.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		call++
		mu.Lock()
		mergedPrompts = append(mergedPrompts, req.Prompt)
		mu.Unlock()
		if call == 1 {
			close(fe2Turn1Entered)
			<-releaseFe2Turn1
		}
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: fmt.Sprintf("reply-%d", call)},
		})
		return engine.TurnOutcomeCompleted
	}
	fe2.mu.Unlock()

	if !v.SubmitInput("part-0") {
		t.Fatal("part-0 SubmitInput failed")
	}
	<-fe2Turn1Entered
	if !v.SubmitInput("part-1") || !v.SubmitInput("part-2") {
		t.Fatal("queued part-1/part-2 failed")
	}
	close(releaseFe2Turn1)
	waitRoomIdle(t, gw, v.key.SessionID)

	mu.Lock()
	if len(mergedPrompts) != 2 || mergedPrompts[1] != "part-1\n\npart-2" {
		t.Fatalf("mergedPrompts = %v, want [part-0, part-1\\n\\npart-2]", mergedPrompts)
	}
	mu.Unlock()

	// 3. 验证 OnSteerConsumed 会清理 inflightSteer，后续 RestoreSteer 不会复活已消费消息
	room := gw.getOrCreateRoom(v.key)
	steerSink := fe2.currentSink().(engine.SteerSink)
	scope := engine.EventScope{UserID: v.key.UserID, SessionID: v.key.SessionID}
	room.mu.Lock()
	room.enqueueQueuedLocked("will-consume")
	room.mu.Unlock()
	if got := steerSink.DrainSteer(scope); len(got) != 1 || got[0] != "will-consume" {
		t.Fatalf("DrainSteer = %v", got)
	}
	steerSink.OnSteerConsumed(scope)
	steerSink.RestoreSteer(scope)
	if got := v.QueuedJSON(); got != "[]" {
		t.Fatalf("consumed steer resurrected after OnSteerConsumed: %s", got)
	}
}

func TestGatewayQueuedInputCapRecallAndInterrupt(t *testing.T) {
	fe := newFakeEngine()
	started := make(chan string, 4)
	release := make(chan struct{})
	var mu sync.Mutex
	var prompts []string
	var mode string

	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		prompts = append(prompts, req.Prompt)
		curMode := mode
		mu.Unlock()
		started <- req.RequestID

		switch curMode {
		case "block_cancel":
			<-ctx.Done()
			return engine.TurnOutcomeCancelled
		default:
			<-release
			return engine.TurnOutcomeCompleted
		}
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	v := openTestView(gw, "sess-cap")

	// 1. 验证排队上限 3 条与 PopLastQueued LIFO 弹出
	if !v.SubmitInput("base") {
		t.Fatal("base submit failed")
	}
	<-started
	for _, msg := range []string{"q1", "q2", "q3"} {
		if !v.SubmitInput(msg) {
			t.Fatalf("queue %q failed", msg)
		}
	}
	if v.SubmitInput("q4") {
		t.Fatal("4th queued message must be rejected")
	}
	if last, ok := v.PopLastQueued(); !ok || last != "q3" {
		t.Fatalf("PopLastQueued = %q,%v, want q3,true", last, ok)
	}
	if got := v.QueuedJSON(); got != `["q1","q2"]` {
		t.Fatalf("QueuedJSON = %s, want [q1,q2]", got)
	}

	// 2. 等待第 1 阶段（含 q1\n\nq2 续跑）结束后，测运行态 InterruptAndDrainQueued 原子取消且不自动续跑
	close(release)
	waitRoomIdle(t, gw, v.key.SessionID)
	mu.Lock()
	mode = "block_cancel"
	prompts = nil
	mu.Unlock()

	if !v.SubmitInput("cancel-target") {
		t.Fatal("cancel-target submit failed")
	}
	<-started
	if !v.SubmitInput("stay-1") || !v.SubmitInput("stay-2") {
		t.Fatal("queue stay-1/stay-2 failed")
	}
	recalled, interrupted := v.InterruptAndDrainQueued()
	if !interrupted || len(recalled) != 2 || recalled[0] != "stay-1" || recalled[1] != "stay-2" {
		t.Fatalf("InterruptAndDrainQueued = %v,%v, want [stay-1 stay-2],true", recalled, interrupted)
	}
	waitRoomIdle(t, gw, v.key.SessionID)
	mu.Lock()
	if len(prompts) != 1 || prompts[0] != "cancel-target" {
		t.Fatalf("cancelled turn must not auto-continue: prompts=%v", prompts)
	}
	prompts = nil
	mu.Unlock()

	// 3. 验证取消收尾窗口内紧跟新 Submit 可无缝续跑（不丢失新提交）
	cancelBlockGate := make(chan struct{})
	inCancelHandler := make(chan struct{})
	slowStarted := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		prompts = append(prompts, req.Prompt)
		mu.Unlock()
		if req.Prompt == "slow-cancel" {
			close(slowStarted)
			<-ctx.Done()
			close(inCancelHandler)
			<-cancelBlockGate
			return engine.TurnOutcomeCancelled
		}
		return engine.TurnOutcomeCompleted
	}
	fe.mu.Unlock()

	if !v.SubmitInput("slow-cancel") {
		t.Fatal("slow-cancel submit failed")
	}
	<-slowStarted
	if !v.Interrupt() {
		t.Fatal("Interrupt(slow-cancel) failed")
	}
	<-inCancelHandler
	if !v.SubmitInput("after-cancel") {
		t.Fatal("SubmitInput during cancel tail window failed")
	}
	close(cancelBlockGate)
	waitRoomIdle(t, gw, v.key.SessionID)
	mu.Lock()
	if len(prompts) != 2 || prompts[0] != "slow-cancel" || prompts[1] != "after-cancel" {
		t.Fatalf("cancel tail window continuation prompts = %v, want [slow-cancel after-cancel]", prompts)
	}
	prompts = nil
	mu.Unlock()

	// 4. TurnOutcomeFailed 不得自动续跑队列，并保留队列供 DrainQueued 抽回；NewSession 与 CheckoutSession 清空队列
	failEntered := make(chan struct{})
	releaseFail := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		prompts = append(prompts, req.Prompt)
		mu.Unlock()
		close(failEntered)
		<-releaseFail
		return engine.TurnOutcomeFailed
	}
	fe.mu.Unlock()

	if !v.SubmitInput("will-fail") {
		t.Fatal("will-fail submit failed")
	}
	<-failEntered
	if !v.SubmitInput("keep-after-fail") {
		t.Fatal("keep-after-fail queue failed")
	}
	close(releaseFail)
	waitRoomIdle(t, gw, v.key.SessionID)

	mu.Lock()
	if len(prompts) != 1 || prompts[0] != "will-fail" {
		t.Fatalf("failed turn must not auto-continue: prompts=%v", prompts)
	}
	mu.Unlock()
	if got := v.QueuedJSON(); got != `["keep-after-fail"]` {
		t.Fatalf("QueuedJSON after failed turn = %s, want [keep-after-fail]", got)
	}
	if drained := v.DrainQueued(); len(drained) != 1 || drained[0] != "keep-after-fail" {
		t.Fatalf("DrainQueued after failed turn = %v", drained)
	}

	// 验证 CheckoutSession 与 NewSession 清空残留队列
	room := gw.getOrCreateRoom(v.key)
	room.mu.Lock()
	room.enqueueQueuedLocked("stale-1")
	room.mu.Unlock()
	fe.mu.Lock()
	fe.snapshots[v.key.SessionID] = &engine.SessionSnapshot{ID: v.key.SessionID}
	fe.mu.Unlock()
	if err := v.CheckoutSession(v.key.SessionID); err != nil {
		t.Fatalf("CheckoutSession failed: %v", err)
	}
	if got := v.QueuedJSON(); got != "[]" {
		t.Fatalf("CheckoutSession must clear queued inputs, got %s", got)
	}

	vNew := v.newSession("sess-new-clear")
	newRoom := gw.getOrCreateRoom(vNew.key)
	newRoom.mu.Lock()
	newRoom.enqueueQueuedLocked("stale-2")
	newRoom.mu.Unlock()
	if !gw.NewSession(vNew.key.AgentID, vNew.key.UserID, vNew.key.SessionID) {
		t.Fatal("NewSession failed")
	}
	if got := vNew.QueuedJSON(); got != "[]" {
		t.Fatalf("NewSession must clear queued inputs, got %s", got)
	}
}

func TestReloadAndUpdateConfigBusyScopeIsolation(t *testing.T) {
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

	mainKey := SessionKey{AgentID: "main", UserID: "uid-iso", SessionID: "s-main"}
	if _, ok := gw.Submit(mainKey, "hold main"); !ok {
		t.Fatal("Submit on main failed")
	}
	<-entered

	// 1. 同级空闲 Agent ops 可在 main 运行期间独立 /reload 与 /config（使用不同预设 "fast"）。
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

	if err := gw.UpdateConfig("ops", map[string]string{
		"model":   "gpt-b-v2",
		"baseurl": "https://b.example.com",
		"apikey":  "sk-b2",
		"apitype": config.APITypeOpenAI,
	}); err != nil {
		t.Fatalf("UpdateConfig(ops) while main busy: %v", err)
	}
	if got := store.Snapshot().Models["fast"].Model; got != "gpt-b-v2" {
		t.Fatalf("fast preset after UpdateConfig(ops) = %q, want gpt-b-v2", got)
	}

	// 3. peer 与运行中的 main 共享 "default" 预设：即使 peer 自身空闲，UpdateConfig("peer") 也必须被拒绝且不改磁盘。
	if err := gw.UpdateConfig("peer", map[string]string{
		"model":   "gpt-a-mutated",
		"baseurl": "https://a.example.com",
		"apikey":  "sk-a2",
		"apitype": config.APITypeOpenAI,
	}); err == nil {
		t.Fatal("UpdateConfig(peer) sharing preset with running main must fail")
	}
	if n := readNotice(t, openTestView(gw, mainKey.SessionID)); n.Kind != engine.NoticeWarning || n.Code != "busy_config" || n.Params["agents"] != "main" {
		t.Fatalf("notice after shared-preset busy UpdateConfig(peer) = %+v, want warning busy_config(main)", n)
	}
	if got := store.Snapshot().Models[DefaultModelPreset].Model; got != "gpt-a" {
		t.Fatalf("rejected UpdateConfig(peer) must leave disk preset intact, got %q", got)
	}

	// 4. main 结束后再次更新共享预设并执行 /reload all，应全部成功。
	close(release)
	waitKeyIdle(t, gw, mainKey)

	if err := gw.UpdateConfig("peer", map[string]string{
		"model":   "gpt-a-v2",
		"baseurl": "https://a.example.com",
		"apikey":  "sk-a2",
		"apitype": config.APITypeOpenAI,
	}); err != nil {
		t.Fatalf("UpdateConfig(peer) after main idle: %v", err)
	}
	if got := store.Snapshot().Models[DefaultModelPreset].Model; got != "gpt-a-v2" {
		t.Fatalf("default preset after idle UpdateConfig(peer) = %q, want gpt-a-v2", got)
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

	// 1. ModelsJSON 按预设名排序、正确标注 current、且不泄漏 apikey/baseurl/auth_header。
	rawModels := gw.ModelsJSON("main")
	if strings.Contains(rawModels, "sk-ds") || strings.Contains(rawModels, "sk-ant") || strings.Contains(rawModels, "X-Custom-Auth") {
		t.Fatalf("ModelsJSON leaked credentials: %s", rawModels)
	}
	var items []ModelPresetItem
	if err := json.Unmarshal([]byte(rawModels), &items); err != nil {
		t.Fatalf("unmarshal ModelsJSON: %v", err)
	}
	if len(items) != 2 || items[0].Preset != "claude" || items[0].Current || !items[0].Vision ||
		items[1].Preset != "default" || !items[1].Current {
		t.Fatalf("unexpected ModelsJSON items: %+v", items)
	}

	// 2. ModelPresetJSON 精准返回指定预设的 7 字段。
	var presetResp struct {
		Preset string            `json:"preset"`
		Fields map[string]string `json:"fields"`
	}
	if err := json.Unmarshal([]byte(gw.ModelPresetJSON("claude")), &presetResp); err != nil {
		t.Fatalf("unmarshal ModelPresetJSON: %v", err)
	}
	if presetResp.Preset != "claude" || presetResp.Fields["model"] != "claude-sonnet-4-6" || presetResp.Fields["vision"] != "true" {
		t.Fatalf("unexpected ModelPresetJSON: %+v", presetResp)
	}

	// 启动 main 与 ops 两个 Engine，以便验证热换不断旧 Engine。
	vMain := openTestView(gw, "s-main")
	if _, ok := waitStartupInfo(t, vMain); !ok {
		t.Fatal("main failed to warm up")
	}
	vOps := testView{gw: gw, key: SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "s-ops"}}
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
	if rawInfo, ok := gw.StartupInfoJSON("main", "s-main"); !ok || !strings.Contains(rawInfo, "claude-sonnet-4-6") {
		t.Fatalf("StartupInfoJSON after SwitchModel = (%q, %v)", rawInfo, ok)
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
	if rawInfo, ok := gw.StartupInfoJSON("main", "s-main"); !ok || !strings.Contains(rawInfo, "gpt-4o") {
		t.Fatalf("StartupInfoJSON after add+auto-switch = (%q, %v)", rawInfo, ok)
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
