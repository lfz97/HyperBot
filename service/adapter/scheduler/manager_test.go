package scheduler

import (
	"context"
	"fmt"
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
func (p *fakePort) RoomStatus(api.SessionKey) api.RoomBufferStatus                 { return api.RoomBufferStatus{} }
func (p *fakePort) InterruptAndDrainQueued(api.SessionKey) ([]string, bool)        { return nil, false }
func (p *fakePort) Reload(string) error                                            { return nil }
func (p *fakePort) SubscribeEvents(func(context.Context, api.GatewayEvent)) func() { return func() {} }
func (p *fakePort) RegisterOutboundHandler(api.OutboundHandler) func()             { return func() {} }

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }
func intPtr(i int) *int       { return &i }

func TestStoreCRUDValidationAndPersistence(t *testing.T) {
	baseNow := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
	port := newFakePort("main", "ops")

	mgr, err := NewManager(Options{
		Port:      port,
		StorePath: storePath,
		Now:       func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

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
	t.Cleanup(func() { _ = reloaded.Close() })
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

	storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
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
	t.Cleanup(func() { _ = mgr.Close() })

	target := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s1"}

	// Job 1: 命令退出 0 且无 stdout → 0 Token 静默跳过，完成后自动删除
	if _, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("健康巡检"),
		RunAfter:  strPtr("10ms"),
		Command:   strPtr("true"),
		Prompt:    strPtr("若异常请处理"),
	}); err != nil {
		t.Fatalf("upsert silent job: %v", err)
	}

	// Job 2: 命令退出 0 但自然输出文本 → 唤醒主会话并携带输出，完成后自动删除
	if _, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("磁盘巡检"),
		RunAfter:  strPtr("10ms"),
		Command:   strPtr("printf 'disk / at 95%%'"),
		Prompt:    strPtr("立刻清理日志并汇报"),
	}); err != nil {
		t.Fatalf("upsert output job: %v", err)
	}

	// Job 3: 命令退出非 0 → 携带退出码与 stderr 唤醒主会话，完成后自动删除
	if _, err := mgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: target,
		Name:      strPtr("服务探活"),
		RunAfter:  strPtr("10ms"),
		Command:   strPtr("echo 'conn refused' >&2; exit 2"),
	}); err != nil {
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

	// 等待 3 个一次性任务完成并被自动清理
	waitUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitUntil) && len(mgr.List("main")) > 0 {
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

	if gotJobs := mgr.List("main"); len(gotJobs) != 0 {
		t.Fatalf("expected completed one-off jobs to be auto-removed, got %+v", gotJobs)
	}
	reloaded, err := NewManager(Options{
		Port:      port,
		StorePath: storePath,
		Now:       getNow,
	})
	if err != nil {
		t.Fatalf("reload NewManager: %v", err)
	}
	t.Cleanup(func() { _ = reloaded.Close() })
	if gotJobs := reloaded.List("main"); len(gotJobs) != 0 {
		t.Fatalf("expected 0 jobs on disk after completion, got %+v", gotJobs)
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
	storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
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
	t.Cleanup(func() { _ = mgr.Close() })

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

	// 等待补发完成后自动移除
	waitUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitUntil) {
		foundRecent := false
		for _, j := range mgr.List("main") {
			if j.ID == "recent" {
				foundRecent = true
				break
			}
		}
		if !foundRecent {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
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
	if _, exists := byID["recent"]; exists {
		t.Fatalf("recent catch-up one-off must be auto-removed after completion, got %+v", byID["recent"])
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
	storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
	port := newFakePort("main", "ops")
	mgr, err := NewManager(Options{
		Port:      port,
		StorePath: storePath,
		Now:       func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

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
	t.Cleanup(func() { _ = mgr2.Close() })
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

func TestOneOffEvictionLifecycle(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	setNow := func(next time.Time) {
		nowMu.Lock()
		curNow = next
		nowMu.Unlock()
	}

	waitForCond := func(t *testing.T, desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for condition: %s", desc)
	}

	jobsByID := func(m *Manager) map[string]api.ScheduleJob {
		out := make(map[string]api.ScheduleJob)
		for _, j := range m.List("") {
			out[j.ID] = j
		}
		return out
	}

	const (
		graceWindow = 30 * time.Minute
		retention   = 2 * time.Hour
	)
	target := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-old"}
	newTarget := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-new"}

	// 1. cron 正常执行与暂停态永不自动淘汰；one_off 完成即删（submitted 与 silent）；异常终态保留至超过 retention 后定时清理。
	t.Run("runtime eviction and cron preservation", func(t *testing.T) {
		setNow(time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC))
		storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
		port := newFakePort("main")
		var failSubmits atomic.Bool
		port.submitFn = func(key api.SessionKey, prompt string) (string, bool, bool) {
			if failSubmits.Load() || strings.Contains(prompt, "fail-me") {
				return "", false, false
			}
			return "req-ok", false, true
		}

		mgr, err := NewManager(Options{
			Port:              port,
			StorePath:         storePath,
			TickInterval:      15 * time.Millisecond,
			OneOffGraceWindow: graceWindow,
			OneOffRetention:   retention,
			MinCronInterval:   time.Minute,
			SubmitRetryBase:   5 * time.Millisecond,
			Now:               getNow,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		cronSilent, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("cron-silent"),
			Cron: strPtr("* * * * *"), Timezone: strPtr("UTC"), Command: strPtr("true"), Prompt: strPtr("noop"),
		})
		if err != nil {
			t.Fatalf("Upsert cronSilent: %v", err)
		}
		cronActive, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("cron-active"),
			Cron: strPtr("* * * * *"), Timezone: strPtr("UTC"), Prompt: strPtr("cron-ping"),
		})
		if err != nil {
			t.Fatalf("Upsert cronActive: %v", err)
		}
		cronPaused, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("cron-paused"),
			Cron: strPtr("0 9 * * *"), Timezone: strPtr("UTC"), Prompt: strPtr("paused"), Enabled: boolPtr(false),
		})
		if err != nil {
			t.Fatalf("Upsert cronPaused: %v", err)
		}
		oneOffOK, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("oneoff-ok"),
			RunAfter: strPtr("1m"), Prompt: strPtr("ok-once"),
		})
		if err != nil {
			t.Fatalf("Upsert oneOffOK: %v", err)
		}
		oneOffSilent, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("oneoff-silent"),
			RunAfter: strPtr("1m"), Command: strPtr("true"), Prompt: strPtr("silent-once"),
		})
		if err != nil {
			t.Fatalf("Upsert oneOffSilent: %v", err)
		}
		oneOffErr, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("oneoff-err"),
			RunAfter: strPtr("1m"), Prompt: strPtr("fail-me"),
		})
		if err != nil {
			t.Fatalf("Upsert oneOffErr: %v", err)
		}
		cancelledJob, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("oneoff-cancel"),
			RunAfter: strPtr("1m"), Command: strPtr("sleep 5"), Prompt: strPtr("cancel-me"),
		})
		if err != nil {
			t.Fatalf("Upsert cancelledJob: %v", err)
		}

		// 模拟 cancelledJob 已进入执行态并因 ctx 取消而结束。
		cancelTime := getNow().Add(time.Minute)
		cancelledPast := cancelTime
		mgr.mu.Lock()
		mgr.jobs[cancelledJob.ID].Enabled = false
		mgr.jobs[cancelledJob.ID].NextRunAt = nil
		mgr.jobs[cancelledJob.ID].RunAt = &cancelledPast
		mgr.running[cancelledJob.ID] = true
		cancelledSnap := cloneJob(*mgr.jobs[cancelledJob.ID])
		mgr.mu.Unlock()
		setNow(cancelTime)
		cancelledCtx, stopCancel := context.WithCancel(context.Background())
		stopCancel()
		mgr.executeJob(cancelledCtx, cancelledSnap)

		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- mgr.Run(runCtx) }()

		// 先等 reconcileOnStart 与首轮 one_off 派发完成（此时 cron 的 NextRunAt 已被对齐到下一分钟）。
		waitForCond(t, "initial one-off dispatch completed", func() bool {
			byID := jobsByID(mgr)
			_, hasOK := byID[oneOffOK.ID]
			_, hasSilent := byID[oneOffSilent.ID]
			return !hasOK && !hasSilent &&
				byID[oneOffErr.ID].LastStatus == ScheduleStatusError &&
				byID[cancelledJob.ID].LastStatus == ScheduleStatusCancelled
		})

		// 推进 1 分钟触发 cron（仍远小于 retention），确认 cron 正常运行且异常终态 one_off 仍保留。
		setNow(cancelTime.Add(time.Minute))
		waitForCond(t, "cron jobs dispatched", func() bool {
			byID := jobsByID(mgr)
			return byID[cronSilent.ID].LastStatus == ScheduleStatusSilent &&
				byID[cronActive.ID].LastStatus == ScheduleStatusSubmitted
		})

		byID := jobsByID(mgr)
		if byID[oneOffErr.ID].LastError == "" {
			t.Fatalf("expected oneOffErr to retain LastError, got %+v", byID[oneOffErr.ID])
		}
		if byID[cancelledJob.ID].LastStatus != ScheduleStatusCancelled {
			t.Fatalf("expected cancelledJob retained within retention window, got %+v", byID[cancelledJob.ID])
		}
		if _, ok := byID[cronPaused.ID]; !ok {
			t.Fatal("paused cron must be retained")
		}

		// 推进时钟越过 retention：暂停 cron 与正常 cron 仍保留，失败与取消的 one_off 被定时清理并落盘。
		setNow(cancelTime.Add(retention + time.Minute))
		waitForCond(t, "expired abnormal one-offs pruned on tick", func() bool {
			byID := jobsByID(mgr)
			_, hasErr := byID[oneOffErr.ID]
			_, hasCancel := byID[cancelledJob.ID]
			return !hasErr && !hasCancel
		})

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}

		reloaded, err := NewManager(Options{
			Port:              port,
			StorePath:         storePath,
			OneOffGraceWindow: graceWindow,
			OneOffRetention:   retention,
			Now:               getNow,
		})
		if err != nil {
			t.Fatalf("reload NewManager: %v", err)
		}
		t.Cleanup(func() { _ = reloaded.Close() })
		diskByID := jobsByID(reloaded)
		for _, keepID := range []string{cronSilent.ID, cronActive.ID, cronPaused.ID} {
			if _, ok := diskByID[keepID]; !ok {
				t.Fatalf("cron job %s missing on disk after retention window", keepID)
			}
		}
		for _, dropID := range []string{oneOffOK.ID, oneOffSilent.ID, oneOffErr.ID, cancelledJob.ID} {
			if _, ok := diskByID[dropID]; ok {
				t.Fatalf("one-off job %s should have been evicted from disk, got %+v", dropID, diskByID[dropID])
			}
		}
	})

	// 2. 在途执行期间被改期到未来或转为 cron 的 one_off，完成后不得被误删。
	t.Run("in-flight reschedule or convert to cron is preserved", func(t *testing.T) {
		baseNow := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
		setNow(baseNow)
		storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
		port := newFakePort("main")
		mgr, err := NewManager(Options{
			Port:              port,
			StorePath:         storePath,
			OneOffGraceWindow: graceWindow,
			OneOffRetention:   retention,
			Now:               getNow,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		rescheduled, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("rescheduled"),
			RunAfter: strPtr("1m"), Prompt: strPtr("later"),
		})
		if err != nil {
			t.Fatalf("Upsert rescheduled: %v", err)
		}
		converted, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("converted"),
			RunAfter: strPtr("1m"), Prompt: strPtr("repeat"),
		})
		if err != nil {
			t.Fatalf("Upsert converted: %v", err)
		}

		mgr.mu.Lock()
		mgr.jobs[rescheduled.ID].Enabled = false
		mgr.jobs[rescheduled.ID].NextRunAt = nil
		mgr.running[rescheduled.ID] = true
		mgr.jobs[converted.ID].Enabled = false
		mgr.jobs[converted.ID].NextRunAt = nil
		mgr.running[converted.ID] = true
		mgr.mu.Unlock()

		// 模拟执行中改期到未来（仍保持禁用）或切换为 cron。
		if _, err := mgr.Upsert(api.SchedulePatch{
			ID: rescheduled.ID, AgentID: "main", RunAfter: strPtr("30m"), Enabled: boolPtr(false),
		}); err != nil {
			t.Fatalf("reschedule in-flight: %v", err)
		}
		if _, err := mgr.Upsert(api.SchedulePatch{
			ID: converted.ID, AgentID: "main", Cron: strPtr("0 * * * *"), Enabled: boolPtr(true),
		}); err != nil {
			t.Fatalf("convert in-flight: %v", err)
		}

		mgr.finishJobRun(rescheduled.ID, baseNow.Add(time.Minute), ScheduleStatusSubmitted, "", true)
		mgr.finishJobRun(converted.ID, baseNow.Add(time.Minute), ScheduleStatusSilent, "", false)

		byID := jobsByID(mgr)
		if _, ok := byID[rescheduled.ID]; !ok {
			t.Fatal("in-flight rescheduled one-off must not be auto-removed")
		}
		if _, ok := byID[converted.ID]; !ok {
			t.Fatal("in-flight job converted to cron must not be auto-removed")
		}
	})

	// 3. reconcileOnStart 清理已超期终态与新标记过期且超出 retention 的任务，保留 grace<age<retention 的刚过期任务与暂停未来任务。
	t.Run("reconcileOnStart pruning", func(t *testing.T) {
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		setNow(now)
		storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
		port := newFakePort("main")
		mgr, err := NewManager(Options{
			Port:              port,
			StorePath:         storePath,
			OneOffGraceWindow: graceWindow,
			OneOffRetention:   retention,
			Now:               getNow,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		oldTerminalAt := now.Add(-3 * time.Hour)
		freshExpiredAt := now.Add(-45 * time.Minute)
		veryOldRunAt := now.Add(-4 * time.Hour)
		futureRunAt := now.Add(2 * time.Hour)

		mgr.mu.Lock()
		mgr.jobs["aged-err"] = &api.ScheduleJob{
			ID: "aged-err", Name: "aged-err", AgentID: "main", Enabled: false,
			RunAt: &oldTerminalAt, LastRunAt: &oldTerminalAt, LastStatus: ScheduleStatusError, TargetKey: target,
		}
		mgr.jobs["very-old-missed"] = &api.ScheduleJob{
			ID: "very-old-missed", Name: "very-old-missed", AgentID: "main", Enabled: true,
			RunAt: &veryOldRunAt, Prompt: "too old", TargetKey: target,
		}
		mgr.jobs["fresh-expired"] = &api.ScheduleJob{
			ID: "fresh-expired", Name: "fresh-expired", AgentID: "main", Enabled: true,
			RunAt: &freshExpiredAt, Prompt: "keep for inspection", TargetKey: target,
		}
		mgr.jobs["paused-future"] = &api.ScheduleJob{
			ID: "paused-future", Name: "paused-future", AgentID: "main", Enabled: false,
			RunAt: &futureRunAt, Prompt: "future", TargetKey: target,
		}
		mgr.mu.Unlock()

		mgr.reconcileOnStart()

		byID := jobsByID(mgr)
		if _, ok := byID["aged-err"]; ok {
			t.Fatal("aged-err should be pruned on start")
		}
		if _, ok := byID["very-old-missed"]; ok {
			t.Fatal("very-old-missed should be expired and immediately pruned on start")
		}
		if j, ok := byID["fresh-expired"]; !ok || j.Enabled || j.LastStatus != ScheduleStatusExpired {
			t.Fatalf("fresh-expired = (%+v, %t), want disabled expired", j, ok)
		}
		if _, ok := byID["paused-future"]; !ok {
			t.Fatal("paused-future must be retained on start")
		}
	})

	// 4. 达到 maxJobsPerAgent (200) 个已超期终态一次性任务时，Upsert 仍可成功创建并顺手清理。
	t.Run("upsert ignores and prunes expired one-offs at quota", func(t *testing.T) {
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		setNow(now)
		storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
		port := newFakePort("main")
		mgr, err := NewManager(Options{
			Port:              port,
			StorePath:         storePath,
			OneOffGraceWindow: graceWindow,
			OneOffRetention:   retention,
			Now:               getNow,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		expiredAt := now.Add(-retention - time.Minute)
		mgr.mu.Lock()
		for i := range maxJobsPerAgent {
			id := fmt.Sprintf("exp-%03d", i)
			tCopy := expiredAt
			mgr.jobs[id] = &api.ScheduleJob{
				ID: id, Name: id, AgentID: "main", Enabled: false,
				RunAt: &tCopy, LastRunAt: &tCopy, LastStatus: ScheduleStatusError, TargetKey: target,
			}
		}
		mgr.mu.Unlock()

		created, err := mgr.Upsert(api.SchedulePatch{
			AgentID: "main", TargetKey: target, Name: strPtr("fresh-job"),
			RunAfter: strPtr("10m"), Prompt: strPtr("still works"),
		})
		if err != nil {
			t.Fatalf("Upsert with 200 expired jobs failed: %v", err)
		}
		jobs := mgr.List("main")
		if len(jobs) != 1 || jobs[0].ID != created.ID {
			t.Fatalf("expected only newly created job after pruning 200 expired ones, got %d jobs", len(jobs))
		}
	})

	// 5. RebindSession 跳过终态 one_off，但迁移活跃/暂停 cron、暂停未来 one_off 以及在途 one_off。
	t.Run("RebindSession skips terminal one-offs", func(t *testing.T) {
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		setNow(now)
		storePath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
		port := newFakePort("main")
		mgr, err := NewManager(Options{
			Port:              port,
			StorePath:         storePath,
			OneOffGraceWindow: graceWindow,
			OneOffRetention:   retention,
			Now:               getNow,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		past := now.Add(-30 * time.Minute)
		future := now.Add(2 * time.Hour)
		mgr.mu.Lock()
		mgr.jobs["term-err"] = &api.ScheduleJob{
			ID: "term-err", Name: "term-err", AgentID: "main", Enabled: false,
			RunAt: &past, LastRunAt: &past, LastStatus: ScheduleStatusError, TargetKey: target,
		}
		mgr.jobs["term-exp"] = &api.ScheduleJob{
			ID: "term-exp", Name: "term-exp", AgentID: "main", Enabled: false,
			RunAt: &past, LastStatus: ScheduleStatusExpired, TargetKey: target,
		}
		mgr.jobs["term-paused-past"] = &api.ScheduleJob{
			ID: "term-paused-past", Name: "term-paused-past", AgentID: "main", Enabled: false,
			RunAt: &past, TargetKey: target,
		}
		mgr.jobs["cron-on"] = &api.ScheduleJob{
			ID: "cron-on", Name: "cron-on", AgentID: "main", Enabled: true,
			Cron: "0 9 * * *", Timezone: "UTC", TargetKey: target,
		}
		mgr.jobs["cron-off"] = &api.ScheduleJob{
			ID: "cron-off", Name: "cron-off", AgentID: "main", Enabled: false,
			Cron: "0 10 * * *", Timezone: "UTC", TargetKey: target,
		}
		mgr.jobs["paused-future"] = &api.ScheduleJob{
			ID: "paused-future", Name: "paused-future", AgentID: "main", Enabled: false,
			RunAt: &future, TargetKey: target,
		}
		mgr.jobs["inflight-oneoff"] = &api.ScheduleJob{
			ID: "inflight-oneoff", Name: "inflight-oneoff", AgentID: "main", Enabled: false,
			RunAt: &past, TargetKey: target,
		}
		mgr.running["inflight-oneoff"] = true
		mgr.mu.Unlock()

		count, err := mgr.RebindSession(target, newTarget)
		if err != nil {
			t.Fatalf("RebindSession: %v", err)
		}
		if count != 4 {
			t.Fatalf("RebindSession count = %d, want 4", count)
		}
		byID := jobsByID(mgr)
		for _, stay := range []string{"term-err", "term-exp", "term-paused-past"} {
			if byID[stay].TargetKey != target {
				t.Fatalf("terminal job %s migrated to %+v, want unchanged %+v", stay, byID[stay].TargetKey, target)
			}
		}
		for _, move := range []string{"cron-on", "cron-off", "paused-future", "inflight-oneoff"} {
			if byID[move].TargetKey != newTarget {
				t.Fatalf("job %s TargetKey = %+v, want %+v", move, byID[move].TargetKey, newTarget)
			}
		}
	})
}
