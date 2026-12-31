package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/layout"
)

type fakeEngine struct {
	mu           sync.Mutex
	sink         engine.EngineSink
	startInfo    engine.RuntimeInfo
	startNotices []engine.Notice
	startHook    func(ctx context.Context, cfg *config.Config) (engine.RuntimeInfo, []engine.Notice, error)
	startErr     error
	startCalls   int
	startedCfgs  []*config.Config
	skills       []engine.SkillItem
	sessions     []engine.SessionMeta
	listErr      error
	snapshots    map[string]*engine.SessionSnapshot
	loadErr      error
	loadHook     func(ctx context.Context, userID, id string) (*engine.SessionSnapshot, error)
	goalErr      error
	goals        map[string]string
	runHandler   func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome
	cancelledIDs []string
	activeRuns   []engine.TaskRunActive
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
			WorkDir:       "/tmp/ws",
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

func (f *fakeEngine) ActiveGoal(_ context.Context, userID, sessionID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.goals[userID+"|"+sessionID]
}

func (f *fakeEngine) ListSessions(_ context.Context, _ string) ([]engine.SessionMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]engine.SessionMeta(nil), f.sessions...), nil
}

func (f *fakeEngine) ActiveTaskRuns(_ context.Context, _, _ string) []engine.TaskRunActive {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]engine.TaskRunActive(nil), f.activeRuns...)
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

func seedGatewayStore(t *testing.T, store *ConfigStore, cfg *GatewayConfig) {
	t.Helper()
	if cfg == nil {
		return
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("invalid test GatewayConfig: %v", err)
	}
	homeDir := store.homeDir()
	if cfg.Observability != DefaultGatewayConfig().Observability && homeDir != "" {
		obsPath := layout.NewHome(homeDir).ObservabilityConfig()
		if err := os.MkdirAll(filepath.Dir(obsPath), 0o700); err != nil {
			t.Fatal(err)
		}
		data, err := json.MarshalIndent(cfg.Observability, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(obsPath, append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for preset, m := range cfg.Models {
		if _, err := store.SaveModel(preset, m); err != nil {
			t.Fatalf("seed model %q: %v", preset, err)
		}
	}
	for id, srv := range cfg.MCPs {
		srvCopy := srv.Clone()
		if _, err := store.UpsertMCPServer(id, func(*config.MCPServer, bool) (config.MCPServer, error) {
			return srvCopy, nil
		}); err != nil {
			t.Fatalf("seed mcp %q: %v", id, err)
		}
	}
	for _, id := range sortedAgentIDs(cfg.Agents) {
		if _, err := store.CreateAgent(id, cfg.Agents[id], "", "", ""); err != nil {
			t.Fatalf("seed agent %q: %v", id, err)
		}
	}
}

func newTestConfigStore(t *testing.T, cfg *GatewayConfig) (*ConfigStore, string) {
	t.Helper()
	root := t.TempDir()
	homeDir := filepath.Join(root, layout.HomeFolder)
	dbPath := layout.NewHome(homeDir).GatewayDB()
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := NewConfigStore(StoreOptions{
		DBPath:    dbPath,
		HomeDir:   homeDir,
		WorkDir:   filepath.Join(root, "ws"),
		OutputDir: filepath.Join(root, "output"),
	})
	t.Cleanup(func() { _ = store.Close() })
	seedGatewayStore(t, store, cfg)
	return store, dbPath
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
	key api.SessionKey
}

func newTestView(gw *Gateway, sessionID string) testView {
	return testView{gw: gw, key: api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: sessionID}}
}

func (v testView) Notice() api.Notice {
	return v.gw.Notice(v.key)
}
func (v testView) RunState() api.RunState {
	return v.gw.RunState(v.key)
}
func (v testView) Records() []api.Record {
	return v.gw.Records(v.key)
}
func (v testView) Todo() []api.TodoItem {
	return v.gw.Todo(v.key)
}
func (v testView) Queued() []string {
	return v.gw.Queued(v.key)
}
func (v testView) SkillItems() []api.SkillItem { return v.gw.SkillItems(v.key.AgentID) }
func (v testView) StartupInfo() (api.StartupInfo, bool) {
	return v.gw.StartupInfo(v.key.AgentID, v.key.SessionID)
}
func (v testView) ListResumeItems() []api.ResumeItem {
	return v.gw.ListResumeItems(v.key, false)
}
func (v testView) SubmitInput(line string) bool {
	return v.gw.SubmitInput(v.key, line)
}
func (v testView) Interrupt() bool {
	_, ok := v.gw.InterruptAndDrainQueued(v.key)
	return ok
}
func (v testView) PopLastQueued() (string, bool) {
	return v.gw.PopLastQueued(v.key)
}
func (v testView) DrainQueued() []string {
	return v.gw.DrainQueued(v.key)
}
func (v testView) InterruptAndDrainQueued() ([]string, bool) {
	return v.gw.InterruptAndDrainQueued(v.key)
}
func (v testView) ClearRecords() bool {
	return v.gw.ClearRecords(v.key)
}
func (v testView) StartGoal(objective string) error {
	return v.gw.StartGoal(v.key, objective)
}
func (v testView) CheckoutSession(id string) error {
	k := v.key
	k.SessionID = id
	return v.gw.CheckoutSession(k)
}

// newSession 由客户端生成会话 ID 并让网关建房间，返回切换后的视图。
func (v testView) newSession(id string) testView {
	v.key.SessionID = id
	v.gw.NewSession(v.key)
	return v
}

// openTestView 建立客户端首个会话视图。与 TUI 启动路径一致：只本地持键，
// 房间由首次提交或首个 sink 事件懒创建，因此启动通知仍从全局槽位可见。
func openTestView(gw *Gateway, sessionID string) testView {
	return newTestView(gw, sessionID)
}

func readNotice(t *testing.T, v testView) api.Notice {
	t.Helper()
	return v.Notice()
}

func readRunState(t *testing.T, v testView) api.RunState {
	t.Helper()
	return v.RunState()
}

func waitKeyIdle(t *testing.T, gw *Gateway, key api.SessionKey) {
	t.Helper()
	key = key.Normalize()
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
	waitKeyIdle(t, gw, api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: sessionID})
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

func waitStartupInfo(t *testing.T, v testView) (api.StartupInfo, bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if info, ok := v.StartupInfo(); ok {
			return info, true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return v.StartupInfo()
}
