package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

type fakeEngine struct {
	mu           sync.Mutex
	sink         engine.EngineSink
	hasConfig    bool
	prepNotices  []engine.Notice
	prepErr      error
	modelFields  map[string]string
	saveErr      error
	saveCalls    int
	refreshInfo  engine.RuntimeInfo
	refreshErr   error
	refreshCalls int
	startInfo    engine.RuntimeInfo
	startNotices []engine.Notice
	startErr     error
	startCalls   int
	skills       []engine.SkillItem
	sessions     []engine.SessionMeta
	listErr      error
	snapshots    map[string]*engine.SessionSnapshot
	loadErr      error
	loadHook     func(ctx context.Context, id string) (*engine.SessionSnapshot, error)
	goalErr      error
	goals        map[string]string
	runHandler   func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome
	cancelledIDs []string
	sinkHistory  []engine.EngineSink
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		hasConfig: true,
		snapshots: make(map[string]*engine.SessionSnapshot),
		goals:     make(map[string]string),
		modelFields: map[string]string{
			"model":            "test-model",
			"baseurl":          "https://api.example.com",
			"apikey":           "sk-test",
			"apitype":          "openai",
			"contextwindow":    "64000",
			"reasoning_effort": "max",
			"vision":           "false",
		},
		startInfo: engine.RuntimeInfo{
			Model:         "test-model",
			ContextWindow: 64000,
			Endpoint:      "api.example.com",
			CWD:           "/tmp/ws",
			Tools:         5,
			Skills:        1,
			MCP:           2,
		},
		refreshInfo: engine.RuntimeInfo{
			Model:         "refreshed-model",
			ContextWindow: 128000,
			Endpoint:      "refreshed.example.com",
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
	f.sinkHistory = append(f.sinkHistory, s)
	f.mu.Unlock()
}

func (f *fakeEngine) currentSink() engine.EngineSink {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sink
}

func (f *fakeEngine) Prepare() (bool, []engine.Notice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hasConfig, append([]engine.Notice(nil), f.prepNotices...), f.prepErr
}

func (f *fakeEngine) ModelFields() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneStringMap(f.modelFields)
}

func (f *fakeEngine) SaveConfig(vals map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveCalls++
	if f.saveErr != nil {
		return f.saveErr
	}
	f.modelFields = cloneStringMap(vals)
	return nil
}

func (f *fakeEngine) RefreshConfig(context.Context) (engine.RuntimeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls++
	if f.refreshErr != nil {
		return engine.RuntimeInfo{}, f.refreshErr
	}
	return f.refreshInfo, nil
}

func (f *fakeEngine) Start() (engine.RuntimeInfo, []engine.Notice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	if f.startErr != nil {
		return engine.RuntimeInfo{}, append([]engine.Notice(nil), f.startNotices...), f.startErr
	}
	return f.startInfo, append([]engine.Notice(nil), f.startNotices...), nil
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

func (f *fakeEngine) StartGoal(_ context.Context, sessionID, objective string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.goalErr != nil {
		return f.goalErr
	}
	f.goals[sessionID] = objective
	return nil
}

func (f *fakeEngine) ListSessions(context.Context) ([]engine.SessionMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]engine.SessionMeta(nil), f.sessions...), nil
}

func (f *fakeEngine) LoadSession(ctx context.Context, id string) (*engine.SessionSnapshot, error) {
	f.mu.Lock()
	hook := f.loadHook
	loadErr := f.loadErr
	snap := f.snapshots[id]
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, id)
	}
	if loadErr != nil {
		return nil, loadErr
	}
	if snap == nil {
		return nil, errors.New("not found")
	}
	return snap, nil
}

func (f *fakeEngine) SkillItems() []engine.SkillItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]engine.SkillItem(nil), f.skills...)
}

func (f *fakeEngine) StartupInfo() engine.RuntimeInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startInfo
}

func readNotice(t *testing.T, gw *Gateway) engine.Notice {
	t.Helper()
	var n engine.Notice
	if err := json.Unmarshal([]byte(gw.NoticeJSON()), &n); err != nil {
		t.Fatalf("NoticeJSON unmarshal: %v", err)
	}
	return n
}

func readRunState(t *testing.T, gw *Gateway) RunState {
	t.Helper()
	var rs RunState
	if err := json.Unmarshal([]byte(gw.RunStateJSON()), &rs); err != nil {
		t.Fatalf("RunStateJSON unmarshal: %v", err)
	}
	return rs
}

func readConfigState(t *testing.T, gw *Gateway) (string, map[string]string) {
	t.Helper()
	var cs struct {
		State  string            `json:"state"`
		Fields map[string]string `json:"fields"`
	}
	if err := json.Unmarshal([]byte(gw.ConfigJSON()), &cs); err != nil {
		t.Fatalf("ConfigJSON unmarshal: %v", err)
	}
	return cs.State, cs.Fields
}

func waitRoomIdle(t *testing.T, gw *Gateway, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gw.mu.Lock()
		room := gw.rooms[sessionID]
		gw.mu.Unlock()
		if room == nil || !room.isRunning() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("session %s still running after 2s", sessionID)
}

func TestGatewayInitReadyAndStartupInfo(t *testing.T) {
	fe := newFakeEngine()
	fe.prepNotices = []engine.Notice{{
		Kind:  engine.NoticeSuccess,
		Code:  "boot_config_folder_created",
		SetAt: time.Now(),
	}}
	fe.startNotices = []engine.Notice{{
		Kind:  engine.NoticeSuccess,
		Code:  "obs_enabled",
		SetAt: time.Now(),
	}}
	gw := New(fe)
	defer gw.Close()

	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if state, fields := readConfigState(t, gw); state != BootReady || fields["model"] != "test-model" {
		t.Fatalf("ConfigJSON = (%q, %+v), want ready/test-model", state, fields)
	}
	if gw.ActiveSessionID() == "" {
		t.Fatal("Init must create initial active session")
	}
	raw, ok := gw.StartupInfoJSON()
	if !ok {
		t.Fatal("StartupInfoJSON must be ready after Init")
	}
	var info StartupInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatalf("StartupInfoJSON unmarshal: %v", err)
	}
	if info.Model != "test-model" || info.MCP != 2 || info.Session != shortID(gw.ActiveSessionID()) {
		t.Fatalf("StartupInfo = %+v", info)
	}
	if n := readNotice(t, gw); n.Code != "obs_enabled" {
		t.Fatalf("Init notice = %+v, want obs_enabled", n)
	}
}

func TestGatewayInitFirstConfigAndRetryableApply(t *testing.T) {
	fe := newFakeEngine()
	fe.hasConfig = false
	fe.modelFields = map[string]string{
		"model":            "gpt",
		"apitype":          "openai",
		"contextwindow":    "1000000",
		"reasoning_effort": "max",
		"vision":           "false",
	}
	fe.prepNotices = []engine.Notice{{
		Kind:  engine.NoticeSuccess,
		Code:  "boot_config_folder_created",
		SetAt: time.Now(),
	}}
	gw := New(fe)
	defer gw.Close()

	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if fe.startCalls != 0 {
		t.Fatalf("Start must not be called when config missing, got %d calls", fe.startCalls)
	}
	state, fields := readConfigState(t, gw)
	if state != BootConfigNeeded || fields["model"] != "gpt" || fields["vision"] != "false" {
		t.Fatalf("first startup = (%q, %+v)", state, fields)
	}
	if _, ok := gw.StartupInfoJSON(); ok {
		t.Fatal("StartupInfoJSON must be false before config applied")
	}

	// 1. SaveConfig 校验失败：返回错误供界面重试，绝不置 fatal。
	fe.saveErr = errors.New("bad yaml")
	if err := gw.UpdateConfig(map[string]string{"model": "x"}); err == nil {
		t.Fatal("expected save config error")
	}
	if rs := readRunState(t, gw); rs.Fatal != nil {
		t.Fatalf("config error must not set fatal, got %+v", rs.Fatal)
	}
	if state, _ := readConfigState(t, gw); state != BootConfigNeeded {
		t.Fatalf("state after failed save = %q, want config", state)
	}

	// 2. SaveConfig 成功但 Start 失败：停留在配置页，可直接覆盖修正重试，无需回滚删文件。
	fe.saveErr = nil
	fe.startErr = errors.New("bad model init")
	if err := gw.UpdateConfig(map[string]string{"model": "bad-model"}); err == nil {
		t.Fatal("expected start error")
	}
	if rs := readRunState(t, gw); rs.Fatal != nil {
		t.Fatalf("start error during first startup must not set fatal, got %+v", rs.Fatal)
	}
	if state, _ := readConfigState(t, gw); state != BootConfigNeeded {
		t.Fatalf("state after failed start = %q, want config", state)
	}

	// 3. 修正后覆盖保存并重试成功
	fe.startErr = nil
	fe.startInfo = engine.RuntimeInfo{Model: "fixed-model", ContextWindow: 128000}
	fe.startNotices = []engine.Notice{{Kind: engine.NoticeSuccess, Code: "obs_enabled", SetAt: time.Now()}}
	if err := gw.UpdateConfig(map[string]string{"model": "fixed-model", "apitype": "openai"}); err != nil {
		t.Fatalf("retry UpdateConfig: %v", err)
	}
	if state, fields := readConfigState(t, gw); state != BootReady || fields["model"] != "fixed-model" {
		t.Fatalf("state after retry = (%q, %+v)", state, fields)
	}
	if gw.ActiveSessionID() == "" {
		t.Fatal("UpdateConfig must create active session")
	}
	if raw, ok := gw.StartupInfoJSON(); !ok || !strings.Contains(raw, "fixed-model") {
		t.Fatalf("StartupInfoJSON = (%q, %v)", raw, ok)
	}
}

func TestGatewayRuntimeConfigUpdateAndBusyGuard(t *testing.T) {
	fe := newFakeEngine()
	entered := make(chan struct{})
	release := make(chan struct{})
	fe.runHandler = func(context.Context, engine.TurnRequest, engine.EngineSink) engine.TurnOutcome {
		close(entered)
		<-release
		return engine.TurnOutcomeCompleted
	}

	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	sidBefore := gw.ActiveSessionID()

	// 1. 对话运行期间拒绝 /config 提交并提示 busy_config
	if !gw.SubmitInput("hello") {
		t.Fatal("SubmitInput failed")
	}
	<-entered

	saveBefore := fe.saveCalls
	refreshBefore := fe.refreshCalls
	if err := gw.UpdateConfig(map[string]string{"model": "blocked"}); err == nil {
		t.Fatal("UpdateConfig must fail while agent is running")
	}
	if fe.saveCalls != saveBefore || fe.refreshCalls != refreshBefore {
		t.Fatalf("busy UpdateConfig must not touch engine: save=%d refresh=%d", fe.saveCalls, fe.refreshCalls)
	}
	if n := readNotice(t, gw); n.Code != "busy_config" {
		t.Fatalf("busy notice = %+v, want busy_config", n)
	}

	close(release)
	waitRoomIdle(t, gw, sidBefore)

	// 2. 空闲期 /config 热重载成功，更新 ConfigJSON/StartupInfoJSON，发送 config_updated，并保留原会话房间
	updated := map[string]string{
		"model":            "refreshed-model",
		"baseurl":          "https://refreshed.example.com",
		"apikey":           "sk-new",
		"apitype":          "anthropic",
		"contextwindow":    "128000",
		"reasoning_effort": "high",
		"vision":           "true",
	}
	if err := gw.UpdateConfig(updated); err != nil {
		t.Fatalf("runtime UpdateConfig: %v", err)
	}
	if fe.saveCalls != saveBefore+1 || fe.refreshCalls != refreshBefore+1 {
		t.Fatalf("runtime UpdateConfig calls = (save=%d, refresh=%d)", fe.saveCalls, fe.refreshCalls)
	}
	if gw.ActiveSessionID() != sidBefore || len(gw.Records()) != 1 {
		t.Fatalf("runtime UpdateConfig must preserve session & records: sid=%s recs=%d", gw.ActiveSessionID(), len(gw.Records()))
	}
	if state, fields := readConfigState(t, gw); state != BootReady || fields["model"] != "refreshed-model" || fields["vision"] != "true" {
		t.Fatalf("ConfigJSON after runtime update = (%q, %+v)", state, fields)
	}
	if raw, ok := gw.StartupInfoJSON(); !ok || !strings.Contains(raw, "refreshed-model") || !strings.Contains(raw, shortID(sidBefore)) {
		t.Fatalf("StartupInfoJSON after refresh = (%q, %v)", raw, ok)
	}
	if n := readNotice(t, gw); n.Code != "config_updated" || n.Kind != engine.NoticeSuccess {
		t.Fatalf("notice after UpdateConfig = %+v, want success config_updated", n)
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
			sink.OnRecord(req.SessionID, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "done"},
			})
			return engine.TurnOutcomeCompleted
		}
	}

	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	sid := gw.ActiveSessionID()

	if gw.SubmitInput("") || gw.SubmitInput("   ") {
		t.Fatal("empty input must be rejected")
	}
	if gw.Interrupt() {
		t.Fatal("idle Interrupt must return false")
	}

	if !gw.SubmitInput("hello") {
		t.Fatal("idle SubmitInput must succeed")
	}
	<-started
	if !readRunState(t, gw).Running {
		t.Fatal("RunState must be Running while turn is active")
	}
	if gw.SubmitInput("second") {
		t.Fatal("busy SubmitInput must be rejected")
	}

	close(release)
	waitRoomIdle(t, gw, sid)

	if readRunState(t, gw).Running {
		t.Fatal("RunState must be idle after turn finishes")
	}
	if recs := gw.Records(); len(recs) != 2 {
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

	if !gw.SubmitInput("cancel me") {
		t.Fatal("second SubmitInput must succeed")
	}
	reqID := <-started
	if !gw.Interrupt() {
		t.Fatal("running Interrupt must return true")
	}
	<-block
	waitRoomIdle(t, gw, sid)

	if n := readNotice(t, gw); n.Kind != engine.NoticeCancelled {
		t.Fatalf("notice after interrupt = %+v, want cancelled", n)
	}
	fe.mu.Lock()
	cancelled := append([]string(nil), fe.cancelledIDs...)
	fe.mu.Unlock()
	if len(cancelled) != 1 || cancelled[0] != reqID {
		t.Fatalf("Engine.Cancel received %v, want [%s]", cancelled, reqID)
	}
}

// TestGatewayImmediateInterruptDoesNotDropCancel 锁定“SubmitInput 返回后、goroutine 尚未进 RunTurn 时立即 Interrupt”的竞态安全。
func TestGatewayImmediateInterruptDoesNotDropCancel(t *testing.T) {
	fe := newFakeEngine()
	sawCancelledCtx := make(chan bool, 1)
	fe.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		// 等待一小段以便即使先调度进 goroutine 也能观察到 ctx，或若晚调度则 ctx 已取消
		select {
		case <-ctx.Done():
			sawCancelledCtx <- true
			return engine.TurnOutcomeCancelled
		case <-time.After(500 * time.Millisecond):
			sawCancelledCtx <- false
			return engine.TurnOutcomeCompleted
		}
	}

	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	if !gw.SubmitInput("fast cancel") {
		t.Fatal("SubmitInput failed")
	}
	if !gw.Interrupt() {
		t.Fatal("immediate Interrupt must return true")
	}
	if !<-sawCancelledCtx {
		t.Fatal("RunTurn did not observe cancelled ctx")
	}
	waitRoomIdle(t, gw, gw.ActiveSessionID())
	if n := readNotice(t, gw); n.Kind != engine.NoticeCancelled {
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

	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	// 验证 NewConversation 清空旧记录、留 /new 且版本号递增 2
	gw.hub.OnRecord(gw.ActiveSessionID(), engine.Record{Type: engine.RecUser, Text: "old"})
	vBeforeNew := gw.Version()
	if !gw.NewConversation() {
		t.Fatal("NewConversation must succeed")
	}
	if vAfter := gw.Version(); vAfter != vBeforeNew+2 {
		t.Fatalf("NewConversation version = %d, want %d (before+2)", vAfter, vBeforeNew+2)
	}
	if recs := gw.Records(); len(recs) != 1 || !strings.Contains(recs[0], `"cmd":"new"`) {
		t.Fatalf("records after /new = %v", recs)
	}
	if n := readNotice(t, gw); n.Kind != engine.NoticeNewConversation {
		t.Fatalf("notice = %+v, want new_conversation", n)
	}

	// 验证 ClearRecords
	vBeforeClear := gw.Version()
	if !gw.ClearRecords() {
		t.Fatal("ClearRecords must succeed")
	}
	if len(gw.Records()) != 0 || gw.Version() <= vBeforeClear {
		t.Fatalf("ClearRecords did not clear/bump version")
	}
	if n := readNotice(t, gw); n.Kind != engine.NoticeClear {
		t.Fatalf("notice = %+v, want cleared", n)
	}

	// 验证 StartGoal
	if err := gw.StartGoal("   "); err == nil {
		t.Fatal("empty goal must fail")
	}
	if n := readNotice(t, gw); n.Code != "goal_usage" {
		t.Fatalf("empty goal notice = %+v, want goal_usage", n)
	}
	if err := gw.StartGoal("  finish refactor "); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	if got := fe.goals[gw.ActiveSessionID()]; got != "finish refactor" {
		t.Fatalf("goal objective = %q, want finish refactor", got)
	}
	if n := readNotice(t, gw); n.Code != "goal_started" {
		t.Fatalf("goal notice = %+v, want goal_started", n)
	}

	// 验证 ListResumeItems 格式化（40 runes 截断、空文本占位、本地时间）
	var items []ResumeItem
	if err := json.Unmarshal([]byte(gw.ListResumeItems()), &items); err != nil {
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

	// 验证 CheckoutSession 跨会话切换版本号只增不减、水合记录与 todo、更新 StartupInfo
	vBeforeCheckout := gw.Version()
	if err := gw.CheckoutSession("sess-1234567890"); err != nil {
		t.Fatalf("CheckoutSession: %v", err)
	}
	if gw.ActiveSessionID() != "sess-1234567890" {
		t.Fatalf("activeSID = %q, want sess-1234567890", gw.ActiveSessionID())
	}
	if gw.Version() <= vBeforeCheckout {
		t.Fatalf("version must strictly increase across session checkout: before=%d after=%d", vBeforeCheckout, gw.Version())
	}
	if len(gw.Records()) != 2 {
		t.Fatalf("replayed records = %d, want 2", len(gw.Records()))
	}
	if !strings.Contains(gw.TodoJSON(), "resumed task") {
		t.Fatalf("TodoJSON after resume = %s", gw.TodoJSON())
	}
	if n := readNotice(t, gw); n.Code != "resumed" || n.Params["id"] != "sess-123" {
		t.Fatalf("resumed notice = %+v", n)
	}
	if raw, ok := gw.StartupInfoJSON(); !ok || !strings.Contains(raw, `"session":"sess-123"`) {
		t.Fatalf("StartupInfoJSON after resume = (%q, %v)", raw, ok)
	}
	// 验证 ListResumeItems 空列表与错误分支
	fe.mu.Lock()
	fe.sessions = nil
	fe.mu.Unlock()
	if got := gw.ListResumeItems(); got != "[]" {
		t.Fatalf("empty ListResumeItems = %s, want []", got)
	}
	if n := readNotice(t, gw); n.Code != "resume_empty" {
		t.Fatalf("empty resume notice = %+v, want resume_empty", n)
	}

	fe.mu.Lock()
	fe.listErr = errors.New("db down")
	fe.mu.Unlock()
	recsBeforeErr := len(gw.Records())
	if got := gw.ListResumeItems(); got != "[]" {
		t.Fatalf("error ListResumeItems = %s, want []", got)
	}
	if recs := gw.Records(); len(recs) != recsBeforeErr+1 || !strings.Contains(recs[len(recs)-1], "db down") {
		t.Fatalf("ListResumeItems error must append RecError, got %v", recs)
	}

	// 验证 goal_failed 与 SkillItemsJSON
	fe.mu.Lock()
	fe.goalErr = errors.New("goal storage broken")
	fe.skills = []engine.SkillItem{{Cmd: "lint", Desc: "run linter"}}
	fe.mu.Unlock()
	if err := gw.StartGoal("failing"); err == nil {
		t.Fatal("StartGoal error must propagate")
	}
	if n := readNotice(t, gw); n.Code != "goal_failed" || n.Params["err"] != "goal storage broken" {
		t.Fatalf("goal_failed notice = %+v", n)
	}
	if sk := gw.SkillItemsJSON(); !strings.Contains(sk, `"cmd":"lint"`) {
		t.Fatalf("SkillItemsJSON = %s, want lint skill", sk)
	}
}

func TestGatewayAndRealEngineIntegrationSmoke(t *testing.T) {
	eng := engine.GetEngineService("test")
	defer eng.Shutdown()

	gw := New(eng)
	defer gw.Close()

	// 未初始化前 StartGoal 应把 ErrEngineNotReady 映射为 engine_not_ready 通知
	gw.mu.Lock()
	gw.activeSID = "smoke-sid"
	gw.rooms["smoke-sid"] = newSessionRoom("smoke-sid", gw.nextVersion())
	gw.mu.Unlock()
	if err := gw.StartGoal("check"); !errors.Is(err, engine.ErrEngineNotReady) {
		t.Fatalf("StartGoal before Init = %v, want ErrEngineNotReady", err)
	}
	if n := readNotice(t, gw); n.Code != "engine_not_ready" {
		t.Fatalf("notice = %+v, want engine_not_ready", n)
	}

	// 验证 RunTurn 在未初始化时通过真实 EngineSink 回调将告警与错误路由到 Gateway 房间
	if outcome := eng.RunTurn(context.Background(), engine.TurnRequest{
		SessionID: "smoke-sid",
		RequestID: "smoke-req",
		Prompt:    "hi",
	}); outcome != engine.TurnOutcomeFailed {
		t.Fatalf("RunTurn without init = %q, want failed", outcome)
	}
	if recs := gw.Records(); len(recs) == 0 || !strings.Contains(recs[len(recs)-1], "runtime prepare failed") {
		t.Fatalf("EngineSink did not route error record into Gateway room: %v", recs)
	}
	if n := readNotice(t, gw); n.Code != "config_reload_failed" {
		t.Fatalf("EngineSink did not route reload warning into Gateway room: %+v", n)
	}

	if got := gw.SkillItemsJSON(); got != "[]" {
		t.Fatalf("SkillItemsJSON before Init = %s, want []", got)
	}
	if err := gw.UpdateConfig(map[string]string{}); err == nil {
		t.Fatal("UpdateConfig in BootBooting state must fail")
	}
}

func TestGatewaySessionOpMutualExclusion(t *testing.T) {
	// 1. 会话变更槽位持有期间阻止 SubmitInput 与其它会话变更
	fe := newFakeEngine()
	enteredLoad := make(chan struct{})
	releaseLoad := make(chan struct{})
	fe.loadHook = func(context.Context, string) (*engine.SessionSnapshot, error) {
		close(enteredLoad)
		<-releaseLoad
		return &engine.SessionSnapshot{ID: "target"}, nil
	}

	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	checkoutDone := make(chan error, 1)
	go func() {
		checkoutDone <- gw.CheckoutSession("target")
	}()
	<-enteredLoad

	if gw.SubmitInput("blocked") {
		t.Fatal("SubmitInput must be rejected while CheckoutSession holds slot")
	}
	if gw.NewConversation() {
		t.Fatal("NewConversation must be rejected while slot held")
	}
	if gw.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while slot held")
	}
	if err := gw.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while slot held")
	}
	if err := gw.CheckoutSession("other"); err == nil {
		t.Fatal("concurrent CheckoutSession must be rejected")
	}

	close(releaseLoad)
	if err := <-checkoutDone; err != nil {
		t.Fatalf("CheckoutSession failed: %v", err)
	}
	if !gw.NewConversation() {
		t.Fatal("slot must be released after CheckoutSession")
	}

	// 2. 运行中 turn 独占会话槽位，阻止所有会话变更
	turnStarted := make(chan struct{})
	turnRelease := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(context.Context, engine.TurnRequest, engine.EngineSink) engine.TurnOutcome {
		close(turnStarted)
		<-turnRelease
		return engine.TurnOutcomeCompleted
	}
	fe.mu.Unlock()

	if !gw.SubmitInput("running") {
		t.Fatal("SubmitInput failed")
	}
	<-turnStarted

	if gw.NewConversation() {
		t.Fatal("NewConversation must be rejected while running")
	}
	if gw.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while running")
	}
	if err := gw.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while running")
	}
	if err := gw.CheckoutSession("other"); err == nil {
		t.Fatal("CheckoutSession must be rejected while running")
	}

	close(turnRelease)
	waitRoomIdle(t, gw, gw.ActiveSessionID())

	// 3. CheckoutSession 失败必须释放槽位
	fe.mu.Lock()
	fe.loadHook = nil
	fe.loadErr = errors.New("missing")
	fe.mu.Unlock()
	if err := gw.CheckoutSession("missing"); err == nil {
		t.Fatal("missing session must fail")
	}
	if !gw.NewConversation() {
		t.Fatal("failed CheckoutSession must release slot")
	}
}

func TestGatewayTodoDismissOnSubmitAndReappear(t *testing.T) {
	fe := newFakeEngine()
	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	sid := gw.ActiveSessionID()

	completed := []todo.Item{{Content: "task a", Status: todo.StatusCompleted}}
	gw.hub.OnTodoSnapshot(sid, completed)

	var got []todo.Item
	if err := json.Unmarshal([]byte(gw.TodoJSON()), &got); err != nil {
		t.Fatalf("TodoJSON: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("completed todo must stay visible before next submit, got %+v", got)
	}

	if !gw.SubmitInput("next turn") {
		t.Fatal("SubmitInput failed")
	}
	waitRoomIdle(t, gw, sid)
	if js := gw.TodoJSON(); js != "[]" {
		t.Fatalf("completed todo must hide after next submit, got %s", js)
	}

	// 新一轮 todo_write（哪怕内容一致）重新可见
	gw.hub.OnTodoSnapshot(sid, completed)
	if js := gw.TodoJSON(); js == "[]" {
		t.Fatal("new OnTodoSnapshot must clear dismissed state")
	}
}

func TestGatewayDiscardDeltasAndScopedNoticeCleanup(t *testing.T) {
	fe := newFakeEngine()
	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	sid := gw.ActiveSessionID()

	gw.hub.OnRecord(sid, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "prior"}})
	gw.hub.OnRecord(sid, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "d1"}})
	gw.hub.OnRecord(sid, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "d2"}})
	gw.hub.OnDiscardDeltas(sid)

	recs := gw.Records()
	if len(recs) != 1 || !strings.Contains(recs[0], "prior") {
		t.Fatalf("trailing deltas must be discarded cleanly, got %v", recs)
	}

	// taskrun_guard 设置并按 Source 清除
	gw.hub.OnNotice(sid, engine.Notice{Kind: engine.NoticeWarning, Source: engine.NoticeSourceTaskRun, Code: "taskrun_waiting"})
	if n := readNotice(t, gw); n.Code != "taskrun_waiting" {
		t.Fatalf("waiting notice = %+v", n)
	}
	gw.hub.OnNotice(sid, engine.Notice{Kind: engine.NoticeNone, Source: engine.NoticeSourceTaskRun})
	if n := readNotice(t, gw); n.Kind != engine.NoticeNone {
		t.Fatalf("notice after scoped clear = %+v, want none", n)
	}

	// 不同 Source 的通知不被误清
	gw.hub.OnNotice(sid, engine.Notice{Kind: engine.NoticeWarning, Code: "other_warning"})
	gw.hub.OnNotice(sid, engine.Notice{Kind: engine.NoticeNone, Source: engine.NoticeSourceTaskRun})
	if n := readNotice(t, gw); n.Kind != engine.NoticeWarning || n.Code != "other_warning" {
		t.Fatalf("other source notice was clobbered: %+v", n)
	}
}

func TestGatewayMultiSessionConcurrencyAndIsolation(t *testing.T) {
	fe := newFakeEngine()
	s1Entered := make(chan struct{})
	s2Entered := make(chan struct{})
	releaseBoth := make(chan struct{})

	fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		switch req.SessionID {
		case "s1":
			close(s1Entered)
		case "s2":
			close(s2Entered)
		}
		<-releaseBoth
		sink.OnRecord(req.SessionID, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "reply:" + req.SessionID},
		})
		sink.OnTodoSnapshot(req.SessionID, []todo.Item{{Content: "todo:" + req.SessionID, Status: todo.StatusInProgress}})
		return engine.TurnOutcomeCompleted
	}

	gw := New(fe)
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	if _, ok := gw.SubmitToSession("s1", "hi s1"); !ok {
		t.Fatal("SubmitToSession s1 failed")
	}
	if _, ok := gw.SubmitToSession("s2", "hi s2"); !ok {
		t.Fatal("SubmitToSession s2 failed")
	}
	// 同会话并发提交必须拒绝
	if _, ok := gw.SubmitToSession("s1", "dup s1"); ok {
		t.Fatal("duplicate concurrent submit on s1 must be rejected")
	}

	<-s1Entered
	<-s2Entered
	close(releaseBoth)
	waitRoomIdle(t, gw, "s1")
	waitRoomIdle(t, gw, "s2")

	r1 := gw.getOrCreateRoom("s1")
	r2 := gw.getOrCreateRoom("s2")
	if recs := r1.recordsSnapshot(); len(recs) != 2 || recs[1].Msg.Content != "reply:s1" {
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

	gw := New(fe)
	if fe.currentSink() != gw.hub {
		t.Fatalf("New must register gw.hub as sink, got %T", fe.currentSink())
	}
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	gw.SubmitToSession("s1", "m1")
	gw.SubmitToSession("s2", "m2")
	<-started
	<-started

	gw.Close()
	gw.Close()

	<-exited
	<-exited
	if fe.currentSink() != nil {
		t.Fatal("Close must detach sink with SetSink(nil)")
	}
	if fe.mu.Lock(); len(fe.cancelledIDs) != 2 {
		fe.mu.Unlock()
		t.Fatalf("Close must cancel all in-flight runs, got %v", fe.cancelledIDs)
	} else {
		fe.mu.Unlock()
	}

	// Close 后拒绝新提交，忽略延迟到达的 sink 事件
	if gw.SubmitInput("after close") {
		t.Fatal("SubmitInput after Close must fail")
	}
	verBefore := gw.Version()
	gw.hub.OnRecord("s1", engine.Record{Type: engine.RecUser, Text: "late"})
	if gw.Version() != verBefore {
		t.Fatal("hub.OnRecord after Close must be ignored")
	}
}
