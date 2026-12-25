package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/layout"
)

type submittedCall struct {
	Key    api.SessionKey
	Prompt string
}

type fakePort struct {
	mu          sync.Mutex
	agents      map[string]bool
	submissions []submittedCall
	submitFn    func(key api.SessionKey, prompt string) (string, bool, bool)
	subCh       chan submittedCall
}

func newFakePort(agents ...string) *fakePort {
	m := make(map[string]bool, len(agents))
	for _, a := range agents {
		m[a] = true
	}
	return &fakePort{
		agents: m,
		subCh:  make(chan submittedCall, 32),
	}
}

func (p *fakePort) HasAgent(agentID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.agents[agentID]
}

func (p *fakePort) Submit(api.SessionKey, string) (string, bool, bool) {
	panic("scheduler must call SubmitDeferred, not interactive Submit")
}

func (p *fakePort) SubmitDeferred(key api.SessionKey, prompt string) (string, bool, bool) {
	if p.submitFn != nil {
		id, deferred, ok := p.submitFn(key, prompt)
		if ok {
			p.record(key, prompt)
		}
		return id, deferred, ok
	}
	p.record(key, prompt)
	return "req-1", false, true
}

func (p *fakePort) record(key api.SessionKey, prompt string) {
	call := submittedCall{Key: key, Prompt: prompt}
	p.mu.Lock()
	p.submissions = append(p.submissions, call)
	p.mu.Unlock()
	select {
	case p.subCh <- call:
	default:
	}
}

func (p *fakePort) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.submissions)
}

func (p *fakePort) StartGoal(api.SessionKey, string) error                         { return nil }
func (p *fakePort) RunState(api.SessionKey) api.RunState                           { return api.RunState{} }
func (p *fakePort) InterruptAndDrainQueued(api.SessionKey) ([]string, bool)        { return nil, false }
func (p *fakePort) Reload(string) error                                            { return nil }
func (p *fakePort) SubscribeEvents(func(context.Context, api.GatewayEvent)) func() { return func() {} }
func (p *fakePort) RegisterOutboundHandler(api.OutboundHandler) func()             { return func() {} }

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }
func intPtr(i int) *int       { return &i }

func TestStoreCRUDValidationAndPersistence(t *testing.T) {
	baseNow := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	storePath := filepath.Join(t.TempDir(), layout.SchedulesFile)
	port := newFakePort("main", "ops")

	mgr, err := NewManager(Options{
		Port:      port,
		StorePath: storePath,
		Now:       func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	target := api.SessionKey{AgentID: "main", UserID: "qq:u1", SessionID: "qq:u1"}

	// 1. 新建 cron 任务（带时区）
	cronJob, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("每日早报"),
		Cron:      strPtr("0 9 * * 1-5"),
		Timezone:  strPtr("Asia/Shanghai"),
		Prompt:    strPtr("汇总今日要闻"),
	})
	if err != nil {
		t.Fatalf("Upsert cron: %v", err)
	}
	if cronJob.ID == "" || !cronJob.Enabled || cronJob.NextRunAt == nil {
		t.Fatalf("unexpected cronJob: %+v", cronJob)
	}
	if cronJob.NextRunAt.Hour() != 9 || cronJob.NextRunAt.Location().String() != "Asia/Shanghai" {
		t.Fatalf("NextRunAt = %v (%s), want 09:00 Asia/Shanghai", cronJob.NextRunAt, cronJob.NextRunAt.Location())
	}

	// 2. 新建 run_after 一次性任务（相对延迟）
	oneOff, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("回电话提醒"),
		RunAfter:  strPtr("30m"),
		Prompt:    strPtr("提醒用户回电话"),
	})
	if err != nil {
		t.Fatalf("Upsert run_after: %v", err)
	}
	if oneOff.RunAt == nil || !oneOff.RunAt.Equal(baseNow.Add(30*time.Minute)) {
		t.Fatalf("oneOff.RunAt = %v, want %v", oneOff.RunAt, baseNow.Add(30*time.Minute))
	}

	// 3. 本地时间格式 run_at（无 UTC 偏移）
	localJob, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "ops",
		TargetKey: api.SessionKey{AgentID: "ops", UserID: "u2", SessionID: "s2"},
		Name:      strPtr("晚间检查"),
		Timezone:  strPtr("UTC"),
		RunAt:     strPtr("2026-12-22 23:00:00"),
		Command:   strPtr("echo ok"),
	})
	if err != nil {
		t.Fatalf("Upsert local run_at: %v", err)
	}
	if localJob.RunAt == nil || localJob.RunAt.Hour() != 23 {
		t.Fatalf("localJob.RunAt = %v", localJob.RunAt)
	}

	// 4. 局部更新：暂停任务 & 切换触发类型
	paused, err := mgr.Upsert(api.SchedulePatch{
		ID:      cronJob.ID,
		AgentID: "main",
		Enabled: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("pause job: %v", err)
	}
	if paused.Enabled || paused.NextRunAt != nil || paused.Name != "每日早报" {
		t.Fatalf("paused = %+v", paused)
	}

	// 5. 各类非法输入校验
	badPatches := []api.SchedulePatch{
		{AgentID: "main", TargetKey: target, Name: strPtr("submin"), Cron: strPtr("@every 10s"), Prompt: strPtr("x")},
		{AgentID: "main", TargetKey: target, Name: strPtr("both"), Cron: strPtr("0 * * * *"), RunAfter: strPtr("10m"), Prompt: strPtr("x")},
		{AgentID: "main", TargetKey: target, Name: strPtr("past"), RunAt: strPtr("2026-12-22T07:00:00Z"), Prompt: strPtr("x")},
		{AgentID: "main", TargetKey: target, Name: strPtr("empty"), Cron: strPtr("0 * * * *")},
		{AgentID: "main", TargetKey: target, Name: strPtr("badtz"), Cron: strPtr("0 * * * *"), Timezone: strPtr("Mars/Phobos"), Prompt: strPtr("x")},
		{ID: cronJob.ID, AgentID: "ops", Enabled: boolPtr(true)}, // 跨 Agent 越权更新
	}
	for i, p := range badPatches {
		if _, err := mgr.Upsert(p); err == nil {
			t.Errorf("badPatches[%d]: expected error, got nil", i)
		}
	}

	// 6. 验证 0600 落盘与重启重载
	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("stat %s: %v", storePath, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("store perm = %o, want 0600", info.Mode().Perm())
	}

	reloaded, err := NewManager(Options{
		Port:      port,
		StorePath: storePath,
		Now:       func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("reload NewManager: %v", err)
	}
	if got := reloaded.List("main"); len(got) != 2 {
		t.Fatalf("reloaded List(main) len = %d, want 2", len(got))
	}
	if err := reloaded.Delete("ops", cronJob.ID); err == nil {
		t.Fatal("cross-agent Delete must fail")
	}
	if err := reloaded.Delete("main", oneOff.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := reloaded.List("main"); len(got) != 1 {
		t.Fatalf("List(main) after delete = %d, want 1", len(got))
	}
}

func TestCommandGateSilentOutputErrorAndCooldown(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	storePath := filepath.Join(t.TempDir(), layout.SchedulesFile)
	port := newFakePort("main")
	mgr, err := NewManager(Options{
		Port:            port,
		StorePath:       storePath,
		TickInterval:    20 * time.Millisecond,
		MinCronInterval: time.Millisecond,
		SubmitRetryBase: 5 * time.Millisecond,
		Now:             getNow,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	target := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s1"}

	// Job 1: 命令退出 0 且无 stdout → 0 Token 静默跳过
	silentJob, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("健康巡检"),
		RunAfter:  strPtr("10ms"),
		Command:   strPtr("true"),
		Prompt:    strPtr("若异常请处理"),
	})
	if err != nil {
		t.Fatalf("upsert silent job: %v", err)
	}

	// Job 2: 命令退出 0 但自然输出文本 → 唤醒主会话并携带输出
	outputJob, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("磁盘巡检"),
		RunAfter:  strPtr("10ms"),
		Command:   strPtr("printf 'disk / at 95%%'"),
		Prompt:    strPtr("立刻清理日志并汇报"),
	})
	if err != nil {
		t.Fatalf("upsert output job: %v", err)
	}

	// Job 3: 命令退出非 0 → 携带退出码与 stderr 唤醒主会话
	errJob, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("服务探活"),
		RunAfter:  strPtr("10ms"),
		Command:   strPtr("echo 'conn refused' >&2; exit 2"),
	})
	if err != nil {
		t.Fatalf("upsert err job: %v", err)
	}

	advance(time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 应只收到 outputJob 和 errJob 两条 Submit，silentJob 绝不触发 Submit。
	got := make([]submittedCall, 0, 2)
	deadline := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case c := <-port.subCh:
			got = append(got, c)
		case <-deadline:
			cancel()
			t.Fatalf("timed out waiting for 2 submits, got %d: %+v", len(got), got)
		}
	}

	// 等待 silentJob 的状态落盘完成
	waitUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitUntil) {
		var sStatus string
		for _, j := range mgr.List("main") {
			if j.ID == silentJob.ID {
				sStatus = j.LastStatus
			}
		}
		if sStatus == ScheduleStatusSilent {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	if port.count() != 2 {
		t.Fatalf("total submits = %d, want 2 (silent job must not submit)", port.count())
	}

	var sawOutput, sawErr bool
	for _, c := range got {
		if c.Key != target {
			t.Fatalf("submitted key = %+v, want %+v", c.Key, target)
		}
		if strings.Contains(c.Prompt, "disk / at 95%") && strings.Contains(c.Prompt, "立刻清理日志并汇报") {
			sawOutput = true
		}
		if strings.Contains(c.Prompt, "exited with code 2") && strings.Contains(c.Prompt, "conn refused") {
			sawErr = true
		}
	}
	if !sawOutput || !sawErr {
		t.Fatalf("unexpected submitted prompts: %+v", got)
	}

	statusByID := make(map[string]api.ScheduleJob)
	for _, j := range mgr.List("main") {
		statusByID[j.ID] = j
	}
	if statusByID[silentJob.ID].LastStatus != ScheduleStatusSilent || statusByID[silentJob.ID].Enabled {
		t.Fatalf("silentJob final = %+v", statusByID[silentJob.ID])
	}
	if statusByID[outputJob.ID].LastStatus != ScheduleStatusSubmitted || statusByID[errJob.ID].LastStatus != ScheduleStatusSubmitted {
		t.Fatalf("output/err final = %+v / %+v", statusByID[outputJob.ID], statusByID[errJob.ID])
	}

	// 验证冷却期：直接执行带 CooldownSec 的任务且 LastTriggeredAt 在冷却窗口内应记 skipped_cooldown
	recent := getNow().Add(-10 * time.Second)
	coolJob, err := mgr.Upsert(api.SchedulePatch{
		AgentID:     "main",
		TargetKey:   target,
		Name:        strPtr("冷却测试"),
		RunAfter:    strPtr("1h"),
		Prompt:      strPtr("告警"),
		CooldownSec: intPtr(600),
	})
	if err != nil {
		t.Fatalf("upsert coolJob: %v", err)
	}
	coolJob.LastTriggeredAt = &recent
	mgr.executeJob(context.Background(), coolJob)
	for _, j := range mgr.List("main") {
		if j.ID == coolJob.ID && j.LastStatus != ScheduleStatusSkippedCooldown {
			t.Fatalf("coolJob LastStatus = %q, want %s", j.LastStatus, ScheduleStatusSkippedCooldown)
		}
	}
	if port.count() != 2 {
		t.Fatalf("cooldown job must not submit, total = %d", port.count())
	}
}

func TestReconcileMisfireAndSubmitRetry(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	storePath := filepath.Join(t.TempDir(), layout.SchedulesFile)
	target := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s1"}

	// 预先落盘：1 个离线 2h 的 one_off（应补发）、1 个离线 30h 的 one_off（应标 expired）、1 个离线 cron（应跳到未来下一拍）
	port := newFakePort("main")
	var attempts atomic.Int32
	port.submitFn = func(key api.SessionKey, prompt string) (string, bool, bool) {
		if attempts.Add(1) == 1 {
			return "", false, false // 模拟首次队列满，验证退避重试
		}
		return "req-retry", false, true
	}

	mgr, err := NewManager(Options{
		Port:            port,
		StorePath:       storePath,
		TickInterval:    20 * time.Millisecond,
		SubmitRetryBase: 5 * time.Millisecond,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	recentMissed := now.Add(-2 * time.Hour)
	expiredMissed := now.Add(-30 * time.Hour)
	oldNext := now.Add(-5 * time.Hour)
	mgr.mu.Lock()
	mgr.jobs["recent"] = &api.ScheduleJob{
		ID: "recent", Name: "补发提醒", AgentID: "main", Enabled: true,
		RunAt: &recentMissed, Prompt: "记得吃药", TargetKey: target,
	}
	mgr.jobs["old"] = &api.ScheduleJob{
		ID: "old", Name: "过期提醒", AgentID: "main", Enabled: true,
		RunAt: &expiredMissed, Prompt: "太晚了", TargetKey: target,
	}
	mgr.jobs["daily"] = &api.ScheduleJob{
		ID: "daily", Name: "每天早报", AgentID: "main", Enabled: true,
		Cron: "0 8 * * *", Timezone: "UTC", NextRunAt: &oldNext, Prompt: "早报", TargetKey: target,
	}
	mgr.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	select {
	case call := <-port.subCh:
		if !strings.Contains(call.Prompt, "记得吃药") {
			t.Fatalf("unexpected catch-up prompt: %q", call.Prompt)
		}
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for missed one_off catch-up")
	}

	// 等待状态落盘
	time.Sleep(40 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	if port.count() != 1 {
		t.Fatalf("expected exactly 1 submit (recent catch-up only), got %d", port.count())
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected submit retry after queue full, attempts=%d", attempts.Load())
	}

	byID := make(map[string]api.ScheduleJob)
	for _, j := range mgr.List("main") {
		byID[j.ID] = j
	}
	if byID["old"].Enabled || byID["old"].LastStatus != ScheduleStatusExpired {
		t.Fatalf("old job = %+v, want disabled expired", byID["old"])
	}
	if byID["daily"].NextRunAt == nil || !byID["daily"].NextRunAt.After(now) {
		t.Fatalf("daily cron NextRunAt = %v, want strictly after %v", byID["daily"].NextRunAt, now)
	}
}

func TestRebindSessionAndLiveTarget(t *testing.T) {
	baseNow := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	storePath := filepath.Join(t.TempDir(), layout.SchedulesFile)
	port := newFakePort("main", "ops")
	mgr, err := NewManager(Options{
		Port:      port,
		StorePath: storePath,
		Now:       func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	oldKey := api.SessionKey{AgentID: "main", UserID: "qq:1:u1", SessionID: "qq:1:u1:old"}
	newKey := api.SessionKey{AgentID: "main", UserID: "qq:1:u1", SessionID: "qq:1:u1:new"}
	otherSession := api.SessionKey{AgentID: "main", UserID: "qq:1:u1", SessionID: "qq:1:u1:other"}
	opsKey := api.SessionKey{AgentID: "ops", UserID: "qq:2:u1", SessionID: "qq:2:u1:old"}

	jobEnabled, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: oldKey,
		Name:      strPtr("enabled-job"),
		Cron:      strPtr("0 9 * * *"),
		Timezone:  strPtr("UTC"),
		Prompt:    strPtr("morning"),
	})
	if err != nil {
		t.Fatalf("Upsert enabled: %v", err)
	}
	jobPaused, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: oldKey,
		Name:      strPtr("paused-job"),
		Cron:      strPtr("0 10 * * *"),
		Timezone:  strPtr("UTC"),
		Prompt:    strPtr("noon"),
		Enabled:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("Upsert paused: %v", err)
	}
	jobOther, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: otherSession,
		Name:      strPtr("other-job"),
		Cron:      strPtr("0 11 * * *"),
		Timezone:  strPtr("UTC"),
		Prompt:    strPtr("other"),
	})
	if err != nil {
		t.Fatalf("Upsert other: %v", err)
	}
	jobOps, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "ops",
		TargetKey: opsKey,
		Name:      strPtr("ops-job"),
		Cron:      strPtr("0 12 * * *"),
		Timezone:  strPtr("UTC"),
		Prompt:    strPtr("ops"),
	})
	if err != nil {
		t.Fatalf("Upsert ops: %v", err)
	}

	// Cross-agent rebind must be rejected.
	if _, err := mgr.RebindSession(oldKey, opsKey); err == nil {
		t.Fatal("cross-agent RebindSession must fail")
	}

	// Same key is a no-op.
	if count, err := mgr.RebindSession(oldKey, oldKey); err != nil || count != 0 {
		t.Fatalf("same-key RebindSession = (%d, %v), want (0, nil)", count, err)
	}

	// Rebind migrates both enabled and paused jobs matching oldKey, leaving others intact.
	count, err := mgr.RebindSession(oldKey, newKey)
	if err != nil || count != 2 {
		t.Fatalf("RebindSession = (%d, %v), want (2, nil)", count, err)
	}

	// Reload from disk to verify persistence.
	mgr2, err := NewManager(Options{
		Port:      port,
		StorePath: storePath,
		Now:       func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("NewManager reload: %v", err)
	}
	byID := make(map[string]api.ScheduleJob)
	for _, j := range mgr2.List("") {
		byID[j.ID] = j
	}
	if byID[jobEnabled.ID].TargetKey != newKey || byID[jobPaused.ID].TargetKey != newKey {
		t.Fatalf("migrated jobs target mismatch: enabled=%+v paused=%+v", byID[jobEnabled.ID].TargetKey, byID[jobPaused.ID].TargetKey)
	}
	if byID[jobOther.ID].TargetKey != otherSession || byID[jobOps.ID].TargetKey != opsKey {
		t.Fatalf("unrelated jobs must not move: other=%+v ops=%+v", byID[jobOther.ID].TargetKey, byID[jobOps.ID].TargetKey)
	}

	// In-flight command finishing after RebindSession must deliver to the live TargetKey.
	slowKey := api.SessionKey{AgentID: "main", UserID: "qq:1:u2", SessionID: "qq:1:u2:old"}
	slowNewKey := api.SessionKey{AgentID: "main", UserID: "qq:1:u2", SessionID: "qq:1:u2:new"}
	slowJob, err := mgr2.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: slowKey,
		Name:      strPtr("slow-check"),
		Cron:      strPtr("0 13 * * *"),
		Timezone:  strPtr("UTC"),
		Command:   strPtr("sleep 0.25 && echo alert"),
		Prompt:    strPtr("check"),
	})
	if err != nil {
		t.Fatalf("Upsert slowJob: %v", err)
	}
	snapshot := slowJob
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr2.executeJob(context.Background(), snapshot)
	}()
	time.Sleep(50 * time.Millisecond)
	if n, err := mgr2.RebindSession(slowKey, slowNewKey); err != nil || n != 1 {
		t.Fatalf("concurrent RebindSession = (%d, %v), want (1, nil)", n, err)
	}
	<-done
	select {
	case call := <-port.subCh:
		if call.Key != slowNewKey {
			t.Fatalf("in-flight job submitted to %+v, want %+v", call.Key, slowNewKey)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight job delivery")
	}
}
