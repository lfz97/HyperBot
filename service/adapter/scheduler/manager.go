package scheduler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/logx"
)

const (
	// ScheduleStatusSubmitted 等常量表示定时任务最近一次触发的执行结果状态（持久化于 scheduler.db 的 last_status 列）。
	ScheduleStatusSubmitted       = "submitted"
	ScheduleStatusSilent          = "silent"
	ScheduleStatusSkippedCooldown = "skipped_cooldown"
	ScheduleStatusCancelled       = "cancelled"
	ScheduleStatusError           = "error"
	ScheduleStatusExpired         = "expired"

	defaultTickInterval      = 5 * time.Second
	defaultOneOffGraceWindow = 24 * time.Hour
	defaultOneOffRetention   = 7 * 24 * time.Hour
	defaultSubmitRetryBase   = 3 * time.Second
	maxSubmitAttempts        = 3
	promptTimeLayout         = "2006-01-02 15:04:05"
)

// Options 配置定时调度适配器。
type Options struct {
	Port              adapter.Port
	StorePath         string
	WorkDir           string
	TickInterval      time.Duration
	OneOffGraceWindow time.Duration
	// OneOffRetention 指定异常/过期等终态一次性任务的保留时长；<= 0 时默认保留 7 天。
	OneOffRetention time.Duration
	MinCronInterval time.Duration
	SubmitRetryBase time.Duration
	Now             func() time.Time
}

// Manager 是平权定时调度适配器：实现 adapter.Adapter（经 adapter.RunAll 常驻运行）与 api.ScheduleService。
// 锁序约束：persistMu -> mu；mu 为叶锁，绝不在持有 mu 时执行外部命令、调用 Port 或触盘 I/O。
type Manager struct {
	port              adapter.Port
	storePath         string
	dao               *jobDAO
	workDir           string
	tickInterval      time.Duration
	oneOffGraceWindow time.Duration
	oneOffRetention   time.Duration
	minCronInterval   time.Duration
	submitRetryBase   time.Duration

	persistMu sync.Mutex
	mu        sync.Mutex
	now       func() time.Time
	jobs      map[string]*api.ScheduleJob
	running   map[string]bool
}

var (
	_ adapter.Adapter     = (*Manager)(nil)
	_ api.ScheduleService = (*Manager)(nil)
)

// NewManager 构造并加载持久化定时任务列表。
func NewManager(opts Options) (*Manager, error) {
	if opts.Port == nil {
		return nil, fmt.Errorf("scheduler manager requires a non-nil adapter port")
	}
	tickInterval := opts.TickInterval
	if tickInterval <= 0 {
		tickInterval = defaultTickInterval
	}
	graceWindow := opts.OneOffGraceWindow
	if graceWindow <= 0 {
		graceWindow = defaultOneOffGraceWindow
	}
	retention := opts.OneOffRetention
	if retention <= 0 {
		retention = defaultOneOffRetention
	}
	minCron := opts.MinCronInterval
	if minCron == 0 {
		minCron = defaultMinCronInterval
	}
	retryBase := opts.SubmitRetryBase
	if retryBase <= 0 {
		retryBase = defaultSubmitRetryBase
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	m := &Manager{
		port:              opts.Port,
		storePath:         strings.TrimSpace(opts.StorePath),
		workDir:           strings.TrimSpace(opts.WorkDir),
		tickInterval:      tickInterval,
		oneOffGraceWindow: graceWindow,
		oneOffRetention:   retention,
		minCronInterval:   minCron,
		submitRetryBase:   retryBase,
		now:               nowFn,
		jobs:              make(map[string]*api.ScheduleJob),
		running:           make(map[string]bool),
	}
	if m.storePath != "" {
		dao, err := openJobDAO(m.storePath)
		if err != nil {
			return nil, err
		}
		m.dao = dao
	}
	if err := m.loadPersisted(); err != nil {
		_ = m.dao.Close()
		m.dao = nil
		return nil, err
	}
	return m, nil
}

// Close 安全关闭底层 scheduler.db 连接。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	if m.dao == nil {
		return nil
	}
	err := m.dao.Close()
	m.dao = nil
	return err
}

// Name 返回适配器名称。
func (m *Manager) Name() string { return "scheduler" }

func (m *Manager) nowTime() time.Time {
	m.mu.Lock()
	fn := m.now
	m.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// Run 启动定时调度主循环，阻塞至 ctx 取消并等待在途任务收尾。
func (m *Manager) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.reconcileOnStart()

	var wg sync.WaitGroup
	m.dispatchDue(ctx, &wg)

	ticker := time.NewTicker(m.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case <-ticker.C:
			m.dispatchDue(ctx, &wg)
		}
	}
}

func isCleanOneOffCompletion(status string) bool {
	return status == ScheduleStatusSubmitted || status == ScheduleStatusSilent
}

// oneOffTerminalAtLocked 判断任务是否已进入不可再自动触发的一次性终态，并返回淘汰计时的锚点时间。
// 调用方必须持有 m.mu。暂停但仍处于未来的 one_off、cron 任务及在途运行任务均返回 false。
func (m *Manager) oneOffTerminalAtLocked(j *api.ScheduleJob, now time.Time) (time.Time, bool) {
	if j == nil || j.Cron != "" || j.Enabled || m.running[j.ID] {
		return time.Time{}, false
	}
	if j.RunAt != nil && j.RunAt.After(now) {
		return time.Time{}, false
	}
	var anchor time.Time
	if j.LastRunAt != nil {
		anchor = *j.LastRunAt
	}
	if j.RunAt != nil && (anchor.IsZero() || j.RunAt.After(anchor)) {
		anchor = *j.RunAt
	}
	if anchor.IsZero() {
		return time.Time{}, false
	}
	return anchor, true
}

func (m *Manager) isExpiredOneOffLocked(j *api.ScheduleJob, now time.Time) bool {
	if m.oneOffRetention <= 0 {
		return false
	}
	anchor, terminal := m.oneOffTerminalAtLocked(j, now)
	return terminal && now.Sub(anchor) >= m.oneOffRetention
}

func (m *Manager) hasExpiredOneOffLocked(now time.Time) bool {
	for _, j := range m.jobs {
		if m.isExpiredOneOffLocked(j, now) {
			return true
		}
	}
	return false
}

func (m *Manager) pruneExpiredOneOffLocked(now time.Time) []api.ScheduleJob {
	var pruned []api.ScheduleJob
	for id, j := range m.jobs {
		if !m.isExpiredOneOffLocked(j, now) {
			continue
		}
		pruned = append(pruned, cloneJob(*j))
		delete(m.jobs, id)
	}
	return pruned
}

// reconcileOnStart 在 Daemon 启动时对齐全部任务的下一次触发时间：
// - cron：按当前时间重新计算 NextRunAt（不补跑停机期间积压的历史拍次）；
// - one_off：若在离线期间过期但在 graceWindow 内保留待立刻补发一次，超出则标 expired，超过 retention 则清理。
func (m *Manager) reconcileOnStart() {
	now := m.nowTime()
	var updatedJobs []api.ScheduleJob

	m.persistMu.Lock()
	m.mu.Lock()
	for _, j := range m.jobs {
		if !j.Enabled {
			if j.NextRunAt != nil {
				j.NextRunAt = nil
				updatedJobs = append(updatedJobs, cloneJob(*j))
			}
			continue
		}
		if j.Cron != "" {
			next, err := m.nextFireTime(j, now)
			if err != nil {
				j.Enabled = false
				j.NextRunAt = nil
				j.LastStatus = ScheduleStatusError
				j.LastError = err.Error()
				updatedJobs = append(updatedJobs, cloneJob(*j))
				logx.Adapter().Warnf("scheduler disabling invalid cron job %s: %v", j.ID, err)
				continue
			}
			j.NextRunAt = next
			updatedJobs = append(updatedJobs, cloneJob(*j))
			continue
		}
		if j.RunAt != nil {
			if !j.RunAt.After(now) && now.Sub(*j.RunAt) > m.oneOffGraceWindow {
				j.Enabled = false
				j.NextRunAt = nil
				j.LastStatus = ScheduleStatusExpired
				updatedJobs = append(updatedJobs, cloneJob(*j))
				logx.Adapter().Infof("scheduler expired missed one-off job: id=%s name=%q run_at=%s",
					j.ID, j.Name, j.RunAt.Format(time.RFC3339))
				continue
			}
			t := *j.RunAt
			j.NextRunAt = &t
			updatedJobs = append(updatedJobs, cloneJob(*j))
		}
	}
	pruned := m.pruneExpiredOneOffLocked(now)
	m.mu.Unlock()
	if len(pruned) > 0 {
		logx.Adapter().Infof("scheduler pruned %d expired one-off job(s) on start", len(pruned))
	}
	if len(updatedJobs) > 0 || len(pruned) > 0 {
		prunedIDs := jobIDs(pruned)
		prunedSet := make(map[string]struct{}, len(prunedIDs))
		for _, id := range prunedIDs {
			prunedSet[id] = struct{}{}
		}
		liveUpdates := make([]api.ScheduleJob, 0, len(updatedJobs))
		for _, j := range updatedJobs {
			if _, dropped := prunedSet[j.ID]; !dropped {
				liveUpdates = append(liveUpdates, j)
			}
		}
		if err := m.applyPersistLocked(liveUpdates, prunedIDs); err != nil {
			logx.Adapter().Warnf("scheduler reconcile persist failed: %v", err)
		}
	}
	m.persistMu.Unlock()
}

func (m *Manager) dispatchDue(ctx context.Context, wg *sync.WaitGroup) {
	now := m.nowTime()

	// 先在锁外探测到期任务所属 Agent 是否已配置，严格遵守绝不在持有 mu 时调用 Port 的锁序约束。
	m.mu.Lock()
	candidateAgents := make(map[string]struct{})
	for _, j := range m.jobs {
		if j.Enabled && !m.running[j.ID] && j.NextRunAt != nil && !j.NextRunAt.After(now) {
			candidateAgents[j.AgentID] = struct{}{}
		}
	}
	needPrune := m.hasExpiredOneOffLocked(now)
	m.mu.Unlock()
	if len(candidateAgents) == 0 && !needPrune {
		return
	}
	var readyAgents map[string]bool
	if len(candidateAgents) > 0 {
		readyAgents = make(map[string]bool, len(candidateAgents))
		for agentID := range candidateAgents {
			readyAgents[agentID] = m.port.HasAgent(agentID)
		}
	}

	var due []api.ScheduleJob
	var changedJobs []api.ScheduleJob

	m.persistMu.Lock()
	m.mu.Lock()
	pruned := m.pruneExpiredOneOffLocked(now)
	for _, j := range m.jobs {
		if !j.Enabled || m.running[j.ID] || j.NextRunAt == nil || j.NextRunAt.After(now) {
			continue
		}
		if !readyAgents[j.AgentID] {
			continue
		}
		m.running[j.ID] = true
		if j.Cron != "" {
			next, err := m.nextFireTime(j, now)
			if err != nil {
				j.Enabled = false
				j.NextRunAt = nil
				j.LastStatus = ScheduleStatusError
				j.LastError = err.Error()
				delete(m.running, j.ID)
				changedJobs = append(changedJobs, cloneJob(*j))
				continue
			}
			j.NextRunAt = next
		} else {
			// 一次性任务在启动执行前即置 disabled，防止进程异常重启导致重复补发。
			j.Enabled = false
			j.NextRunAt = nil
		}
		snap := cloneJob(*j)
		changedJobs = append(changedJobs, snap)
		due = append(due, snap)
	}
	m.mu.Unlock()
	if len(pruned) > 0 {
		logx.Adapter().Infof("scheduler pruned %d expired one-off job(s)", len(pruned))
	}
	if len(changedJobs) > 0 || len(pruned) > 0 {
		if err := m.applyPersistLocked(changedJobs, jobIDs(pruned)); err != nil {
			logx.Adapter().Warnf("scheduler pre-dispatch persist failed: %v", err)
		}
	}
	m.persistMu.Unlock()

	for _, job := range due {
		wg.Add(1)
		go func(snapshot api.ScheduleJob) {
			defer wg.Done()
			m.executeJob(ctx, snapshot)
		}(job)
	}
}

func (m *Manager) executeJob(ctx context.Context, job api.ScheduleJob) {
	executedAt := m.nowTime()
	status := ScheduleStatusSubmitted
	errText := ""
	triggered := false

	defer func() {
		m.finishJobRun(job.ID, executedAt, status, errText, triggered)
	}()

	var cmdRes *commandResult
	if job.Command != "" {
		timeout := time.Duration(job.TimeoutSec) * time.Second
		if timeout <= 0 {
			timeout = defaultCommandTimeoutSec * time.Second
		}
		res := runShellCommand(ctx, m.workDir, job.Command, timeout)
		if ctx.Err() != nil {
			status = ScheduleStatusCancelled
			return
		}
		// Claude Code Hook 式 0-Token 门控：脚本正常退出且无 stdout 输出即静默结束。
		if res.StartErr == nil && !res.TimedOut && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) == "" {
			status = ScheduleStatusSilent
			logx.Adapter().Debugf("scheduler silent skip (exit 0, empty stdout): id=%s name=%q", job.ID, job.Name)
			return
		}
		cmdRes = &res
	}

	if job.CooldownSec > 0 && job.LastTriggeredAt != nil {
		if executedAt.Sub(*job.LastTriggeredAt) < time.Duration(job.CooldownSec)*time.Second {
			status = ScheduleStatusSkippedCooldown
			logx.Adapter().Infof("scheduler skipped within cooldown: id=%s name=%q cooldown=%ds", job.ID, job.Name, job.CooldownSec)
			return
		}
	}

	targetKey := job.TargetKey
	m.mu.Lock()
	if live, ok := m.jobs[job.ID]; ok && live.TargetKey.Valid() {
		targetKey = live.TargetKey
	}
	m.mu.Unlock()

	prompt := buildTriggerPrompt(job, executedAt, cmdRes)
	if !m.submitWithRetry(ctx, targetKey, prompt) {
		status = ScheduleStatusError
		errText = "failed to submit scheduled trigger to target session (busy/unavailable)"
		logx.Adapter().Warnf("scheduler submit failed: id=%s name=%q target=%+v", job.ID, job.Name, targetKey)
		return
	}
	triggered = true
	logx.Adapter().Infof("scheduler triggered main session: id=%s name=%q target=%s/%s",
		job.ID, job.Name, targetKey.AgentID, targetKey.SessionID)
}

func (m *Manager) submitWithRetry(ctx context.Context, key api.SessionKey, prompt string) bool {
	delay := m.submitRetryBase
	for attempt := 0; attempt < maxSubmitAttempts; attempt++ {
		if ctx.Err() != nil {
			return false
		}
		if _, _, ok := m.port.SubmitDeferred(key, prompt); ok {
			return true
		}
		if attempt == maxSubmitAttempts-1 {
			return false
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		delay *= 2
	}
	return false
}

func (m *Manager) finishJobRun(id string, executedAt time.Time, status, errText string, triggered bool) {
	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	var updated *api.ScheduleJob
	autoRemoved := false
	removedAgent := ""
	removedName := ""

	m.mu.Lock()
	delete(m.running, id)
	if j, ok := m.jobs[id]; ok {
		if _, terminal := m.oneOffTerminalAtLocked(j, executedAt); terminal && isCleanOneOffCompletion(status) {
			removedAgent = j.AgentID
			removedName = j.Name
			autoRemoved = true
			delete(m.jobs, id)
		} else {
			t := executedAt
			j.LastRunAt = &t
			j.LastStatus = status
			j.LastError = errText
			if triggered {
				trig := executedAt
				j.LastTriggeredAt = &trig
			}
			if status == ScheduleStatusError {
				j.ConsecutiveFailures++
			} else {
				j.ConsecutiveFailures = 0
			}
			snap := cloneJob(*j)
			updated = &snap
		}
	}
	m.mu.Unlock()

	if autoRemoved {
		logx.Adapter().Infof("scheduler auto-removed completed one-off job: id=%s agent=%s name=%q status=%s",
			id, removedAgent, removedName, status)
		if err := m.applyPersistLocked(nil, []string{id}); err != nil {
			logx.Adapter().Warnf("scheduler finish delete failed (id=%s): %v", id, err)
		}
	} else if updated != nil {
		if err := m.applyPersistLocked([]api.ScheduleJob{*updated}, nil); err != nil {
			logx.Adapter().Warnf("scheduler finish persist failed (id=%s): %v", id, err)
		}
	}
}

func buildTriggerPrompt(job api.ScheduleJob, executedAt time.Time, cmdRes *commandResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Schedule %s] 任务: %s (id=%s)", executedAt.Format(promptTimeLayout), job.Name, job.ID)

	if cmdRes != nil {
		switch {
		case cmdRes.TimedOut:
			fmt.Fprintf(&b, "\n[Command timed out after %ds]", job.TimeoutSec)
		case cmdRes.StartErr != nil:
			fmt.Fprintf(&b, "\n[Command failed to start: %v]", cmdRes.StartErr)
		case cmdRes.ExitCode != 0:
			fmt.Fprintf(&b, "\n[Command exited with code %d]", cmdRes.ExitCode)
		}
		if cmdRes.Stdout != "" {
			fmt.Fprintf(&b, "\n[Output]\n%s", cmdRes.Stdout)
		}
		if cmdRes.Stderr != "" {
			fmt.Fprintf(&b, "\n[Stderr]\n%s", cmdRes.Stderr)
		}
	}

	if strings.TrimSpace(job.Prompt) != "" {
		fmt.Fprintf(&b, "\n\n%s", strings.TrimSpace(job.Prompt))
	}
	return b.String()
}
