package boot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/im"
	"HyperBot/service/adapter/scheduler"
	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/gateway"
	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestSchedulerEndToEndWithGatewayAndIM(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, layout.HomeFolder)
	cfgPath := filepath.Join(homeDir, layout.GatewayConfigFile)
	imDBPath := layout.NewHome(homeDir).IMDB()
	outDir := filepath.Join(homeDir, layout.CacheFolder)
	workDir := filepath.Join(root, "ws")
	schedPath := layout.NewHome(homeDir).SchedulerDB()
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := gateway.DefaultGatewayConfig()
	m := cfg.Models[gateway.DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[gateway.DefaultModelPreset] = m
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	mainDir := filepath.Join(homeDir, layout.AgentsFolder, "main")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agBytes, _ := json.MarshalIndent(gateway.AgentConfig{Name: "MainBot", Model: gateway.DefaultModelPreset}, "", "  ")
	if err := os.WriteFile(filepath.Join(mainDir, layout.AgentConfigFile), agBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	mainEng := newStubGatewayEngine()
	var toolsMu sync.Mutex
	var mainTools []tool.Tool

	store := gateway.NewConfigStore(gateway.StoreOptions{
		ConfigPath: cfgPath,
		HomeDir:    homeDir,
		WorkDir:    workDir,
		OutputDir:  outDir,
	})
	gw := gateway.New(gateway.Options{
		Store: store,
		EngineFactory: func(agentID string, opts gateway.EngineOptions) gateway.Engine {
			toolsMu.Lock()
			if agentID == "main" {
				mainTools = opts.HostTools
			}
			toolsMu.Unlock()
			return mainEng
		},
	})
	t.Cleanup(gw.Close)

	var clockMu sync.Mutex
	now := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		clockMu.Lock()
		now = next
		clockMu.Unlock()
	}

	schedMgr, err := scheduler.NewManager(scheduler.Options{
		Port:            gw,
		StorePath:       schedPath,
		WorkDir:         workDir,
		TickInterval:    10 * time.Millisecond,
		MinCronInterval: time.Minute,
		SubmitRetryBase: 10 * time.Millisecond,
		Now:             getNow,
	})
	if err != nil {
		t.Fatalf("scheduler.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = schedMgr.Close() })
	gw.SetScheduleService(schedMgr)
	if err := gw.Init(); err != nil {
		t.Fatalf("gw.Init: %v", err)
	}

	ch := newFakeIMChannel("qq:102000001")
	imMgr, err := im.NewManager(im.ManagerOptions{
		Port:       gw,
		Bindings:   []im.Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"owner-openid"}}},
		DBPath:     imDBPath,
		InboxDir:   filepath.Join(outDir, layout.IMInboxFolder),
	})
	if err != nil {
		t.Fatalf("im.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = imMgr.Close() })

	var (
		idsMu          sync.Mutex
		silentJobID    string
		alertJobID     string
		reminderJobID  string
		receivedTurns  []engine.TurnRequest
		receivedPrompt = make(chan engine.TurnRequest, 8)
	)

	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		idsMu.Lock()
		receivedTurns = append(receivedTurns, req)
		idsMu.Unlock()
		receivedPrompt <- req

		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}

		switch {
		case strings.Contains(req.Prompt, "创建巡检和提醒"):
			toolsMu.Lock()
			tl, ok := findTool(mainTools, api.ScheduleUpsertToolName)
			toolsMu.Unlock()
			if !ok {
				t.Errorf("%s tool not injected", api.ScheduleUpsertToolName)
				return engine.TurnOutcomeFailed
			}
			callable := tl.(tool.CallableTool)
			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
				agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
			)
			invCtx := agent.NewInvocationContext(ctx, inv)

			mustUpsert := func(payload map[string]any) string {
				raw, _ := json.Marshal(payload)
				res, err := callable.Call(invCtx, raw)
				if err != nil {
					t.Errorf("schedule_upsert(%s) failed: %v", raw, err)
					return ""
				}
				resJSON, err := json.Marshal(res)
				if err != nil {
					t.Errorf("marshal schedule_upsert result: %v", err)
					return ""
				}
				var view struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(resJSON, &view); err != nil || view.ID == "" {
					t.Errorf("decode schedule_upsert result %s: id=%q err=%v", resJSON, view.ID, err)
					return ""
				}
				return view.ID
			}

			silentID := mustUpsert(map[string]any{
				"name":     "silent-health",
				"cron":     "1 9 * * *",
				"timezone": "UTC",
				"command":  "true",
				"prompt":   "should never wake agent",
			})
			alertID := mustUpsert(map[string]any{
				"name":     "disk-alert",
				"cron":     "1 9 * * *",
				"timezone": "UTC",
				"command":  "printf 'disk 95%% full'",
				"prompt":   "请立即汇报磁盘告警",
			})
			reminderID := mustUpsert(map[string]any{
				"name":      "standup",
				"run_after": "2m",
				"prompt":    "提醒用户参加站会",
			})

			idsMu.Lock()
			silentJobID = silentID
			alertJobID = alertID
			reminderJobID = reminderID
			idsMu.Unlock()

			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "已为你配置 3 个定时任务"},
			})
			return engine.TurnOutcomeCompleted

		case strings.Contains(req.Prompt, "disk 95% full"):
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "告警：检测到磁盘使用率 95%"},
			})
			return engine.TurnOutcomeCompleted

		case strings.Contains(req.Prompt, "提醒用户参加站会"):
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "站会时间到了，请准时参加！"},
			})
			return engine.TurnOutcomeCompleted

		default:
			t.Errorf("unexpected turn prompt: %q", req.Prompt)
			return engine.TurnOutcomeFailed
		}
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- adapter.RunAll(runCtx, imMgr, schedMgr)
	}()
	var stopOnce sync.Once
	var stopErr error
	stop := func() error {
		stopOnce.Do(func() {
			cancel()
			stopErr = <-runDone
		})
		return stopErr
	}
	t.Cleanup(func() { _ = stop() })

	// Step 1: Inbound IM message registers all 3 schedules bound to the IM session.
	ch.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:102000001",
		Platform:  api.IMPlatformQQ,
		ChatType:  im.ChatTypeC2C,
		PeerID:    "owner-openid",
		SenderID:  "owner-openid",
		MessageID: "msg-init-1",
		Text:      "创建巡检和提醒",
	})
	firstOut := waitOutbound(t, ch)
	if firstOut.Text != "已为你配置 3 个定时任务" {
		t.Fatalf("first outbound = %q", firstOut.Text)
	}
	initTurn := <-receivedPrompt

	// Step 2: Advance clock to 09:01:05 UTC -> silent-health skips at 0 tokens; disk-alert wakes the same IM session.
	setNow(time.Date(2026, 5, 1, 9, 1, 5, 0, time.UTC))

	alertTurn := waitTurn(t, receivedPrompt)
	if alertTurn.UserID != initTurn.UserID || alertTurn.SessionID != initTurn.SessionID {
		t.Fatalf("alert turn session mismatch: got (%s, %s), want (%s, %s)",
			alertTurn.UserID, alertTurn.SessionID, initTurn.UserID, initTurn.SessionID)
	}
	if !strings.Contains(alertTurn.Prompt, "[Schedule ") || !strings.Contains(alertTurn.Prompt, "请立即汇报磁盘告警") {
		t.Fatalf("unexpected alert prompt: %q", alertTurn.Prompt)
	}
	alertOut := waitOutbound(t, ch)
	if alertOut.Text != "告警：检测到磁盘使用率 95%" {
		t.Fatalf("alert outbound = %q", alertOut.Text)
	}

	waitCondition(t, 2*time.Second, "silent job recorded as silent", func() bool {
		for _, j := range schedMgr.List("main") {
			if j.ID == silentJobID && j.LastStatus == scheduler.ScheduleStatusSilent && j.LastRunAt != nil {
				return true
			}
		}
		return false
	})

	// Step 3: Advance clock to 09:02:05 UTC -> one-off natural-language reminder fires and auto-disables.
	setNow(time.Date(2026, 5, 1, 9, 2, 5, 0, time.UTC))

	remTurn := waitTurn(t, receivedPrompt)
	if remTurn.UserID != initTurn.UserID || remTurn.SessionID != initTurn.SessionID {
		t.Fatalf("reminder turn session mismatch: got (%s, %s), want (%s, %s)",
			remTurn.UserID, remTurn.SessionID, initTurn.UserID, initTurn.SessionID)
	}
	remOut := waitOutbound(t, ch)
	if remOut.Text != "站会时间到了，请准时参加！" {
		t.Fatalf("reminder outbound = %q", remOut.Text)
	}

	waitCondition(t, 2*time.Second, "one-off reminder auto-removed after run", func() bool {
		for _, j := range schedMgr.List("main") {
			if j.ID == reminderJobID {
				return false
			}
		}
		return true
	})

	// Verify silent job never woke the LLM (only 3 total turns: init + alert + reminder).
	idsMu.Lock()
	totalTurns := len(receivedTurns)
	idsMu.Unlock()
	if totalTurns != 3 {
		t.Fatalf("total engine turns = %d, want 3 (silent job must not wake LLM)", totalTurns)
	}

	if err := stop(); err != nil {
		t.Fatalf("adapter.RunAll shutdown error: %v", err)
	}

	// Verify scheduler.db persisted with 0600 permissions, retaining only the 2 cron jobs.
	info, err := os.Stat(schedPath)
	if err != nil {
		t.Fatalf("stat scheduler.db: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("scheduler.db perm = %o, want 0600", perm)
	}
	reloaded, err := scheduler.NewManager(scheduler.Options{
		Port:      gw,
		StorePath: schedPath,
		Now:       getNow,
	})
	if err != nil {
		t.Fatalf("reload scheduler.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = reloaded.Close() })
	jobs := reloaded.List("main")
	if len(jobs) != 2 {
		t.Fatalf("reloaded jobs count = %d, want 2 (cron ids: %s, %s; removed one-off: %s)", len(jobs), silentJobID, alertJobID, reminderJobID)
	}
	foundSilent, foundAlert := false, false
	for _, j := range jobs {
		switch j.ID {
		case silentJobID:
			foundSilent = true
		case alertJobID:
			foundAlert = true
		case reminderJobID:
			t.Fatalf("completed one-off reminder %s must not remain in scheduler.db", reminderJobID)
		}
	}
	if !foundSilent || !foundAlert {
		t.Fatalf("reloaded cron jobs missing: silent=%t alert=%t jobs=%+v", foundSilent, foundAlert, jobs)
	}
}

func TestSchedulerDeferredDuringActiveTurn(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, layout.HomeFolder)
	cfgPath := filepath.Join(homeDir, layout.GatewayConfigFile)
	outDir := filepath.Join(homeDir, layout.CacheFolder)
	workDir := filepath.Join(root, "ws")
	schedPath := layout.NewHome(homeDir).SchedulerDB()
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := gateway.DefaultGatewayConfig()
	m := cfg.Models[gateway.DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[gateway.DefaultModelPreset] = m
	cfgBytes, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(homeDir, layout.AgentsFolder, "main")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agBytes, _ := json.MarshalIndent(gateway.AgentConfig{Name: "MainBot", Model: gateway.DefaultModelPreset}, "", "  ")
	if err := os.WriteFile(filepath.Join(mainDir, layout.AgentConfigFile), agBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	enteredUser := make(chan struct{})
	releaseUser := make(chan struct{})
	gotSchedTurn := make(chan string, 2)

	mainEng := newStubGatewayEngine()
	mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		if req.Prompt == "busy-user-turn" {
			close(enteredUser)
			<-releaseUser
			return engine.TurnOutcomeCompleted
		}
		gotSchedTurn <- req.Prompt
		return engine.TurnOutcomeCompleted
	}

	store := gateway.NewConfigStore(gateway.StoreOptions{
		ConfigPath: cfgPath,
		HomeDir:    homeDir,
		WorkDir:    workDir,
		OutputDir:  outDir,
	})
	gw := gateway.New(gateway.Options{
		Store: store,
		EngineFactory: func(string, gateway.EngineOptions) gateway.Engine {
			return mainEng
		},
	})
	t.Cleanup(gw.Close)

	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		clockMu.Lock()
		now = next
		clockMu.Unlock()
	}

	schedMgr, err := scheduler.NewManager(scheduler.Options{
		Port:            gw,
		StorePath:       schedPath,
		WorkDir:         workDir,
		TickInterval:    10 * time.Millisecond,
		MinCronInterval: time.Minute,
		SubmitRetryBase: 10 * time.Millisecond,
		Now:             getNow,
	})
	if err != nil {
		t.Fatalf("scheduler.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = schedMgr.Close() })
	gw.SetScheduleService(schedMgr)
	if err := gw.Init(); err != nil {
		t.Fatalf("gw.Init: %v", err)
	}

	key := api.SessionKey{AgentID: "main", UserID: "tui-user", SessionID: "tui-sess"}
	runAfter := "1m"
	name := "reminder-during-busy"
	prompt := "后台定时提醒"
	if _, err := schedMgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: key,
		Name:      &name,
		RunAfter:  &runAfter,
		Prompt:    &prompt,
	}); err != nil {
		t.Fatalf("schedMgr.Upsert: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- adapter.RunAll(runCtx, schedMgr) }()
	t.Cleanup(func() {
		cancel()
		<-runDone
	})

	// 1. 启动一个在途用户轮次。
	if _, _, ok := gw.Submit(key, "busy-user-turn"); !ok {
		t.Fatal("Submit(busy-user-turn) failed")
	}
	<-enteredUser

	// 2. 推进时钟触发定时任务：必须进入 DeferredCount=1，而不能污染用户 Queued 队列。
	setNow(time.Date(2026, 6, 1, 10, 1, 5, 0, time.UTC))
	waitCondition(t, 2*time.Second, "scheduled job queued into deferred", func() bool {
		return gw.DeferredCount(key) == 1
	})
	if q := gw.Queued(key); len(q) != 0 {
		t.Fatalf("scheduled trigger leaked into user Queued bar: %v", q)
	}
	if text, ok := gw.PopLastQueued(key); ok {
		t.Fatalf("PopLastQueued must not recall scheduled trigger, got %q", text)
	}

	// 3. 释放用户轮次后，后台定时任务立即顺延执行并清零 DeferredCount。
	close(releaseUser)
	select {
	case p := <-gotSchedTurn:
		if !strings.Contains(p, "后台定时提醒") {
			t.Fatalf("unexpected scheduled prompt: %q", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for deferred scheduled turn after user turn finished")
	}
	waitCondition(t, 2*time.Second, "deferred count drained", func() bool {
		return gw.DeferredCount(key) == 0 && !gw.RunState(key).Running
	})
}

func waitTurn(t *testing.T, ch <-chan engine.TurnRequest) engine.TurnRequest {
	t.Helper()
	select {
	case req := <-ch:
		return req
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for scheduled engine turn")
		return engine.TurnRequest{}
	}
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition: %s", desc)
}
