package scheduler

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/fsutil"
	"HyperBot/service/logx"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

const (
	defaultCommandTimeoutSec = 30
	maxCommandTimeoutSec     = 300
	defaultMinCronInterval   = time.Minute
	maxJobsPerAgent          = 200
)

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type schedulesFile struct {
	Jobs []api.ScheduleJob `json:"jobs"`
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneJob(j api.ScheduleJob) api.ScheduleJob {
	j.RunAt = cloneTimePtr(j.RunAt)
	j.LastRunAt = cloneTimePtr(j.LastRunAt)
	j.NextRunAt = cloneTimePtr(j.NextRunAt)
	j.LastTriggeredAt = cloneTimePtr(j.LastTriggeredAt)
	return j
}

func resolveLocation(tz string) (*time.Location, string, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return time.Local, "", nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, "", fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	return loc, tz, nil
}

func parseCronSchedule(expr string, minInterval time.Duration) (cron.Schedule, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, fmt.Errorf("cron expression is empty")
	}
	sched, err := cronParser.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid cron expression %q: %w", expr, err)
	}
	if minInterval > 0 {
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		t1 := sched.Next(base)
		t2 := sched.Next(t1)
		if t1.IsZero() || t2.IsZero() {
			return nil, fmt.Errorf("cron expression %q never fires", expr)
		}
		if gap := t2.Sub(t1); gap < minInterval {
			return nil, fmt.Errorf("cron interval %s is below minimum %s", gap, minInterval)
		}
	}
	return sched, nil
}

func parseRunAt(raw string, loc *time.Location) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("run_at is empty")
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.In(loc), nil
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
	} {
		if t, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid run_at %q (want RFC3339 or YYYY-MM-DD HH:MM[:SS])", raw)
}

func (m *Manager) nextFireTime(job *api.ScheduleJob, from time.Time) (*time.Time, error) {
	if !job.Enabled {
		return nil, nil
	}
	loc, _, err := resolveLocation(job.Timezone)
	if err != nil {
		return nil, err
	}
	if job.Cron != "" {
		sched, err := parseCronSchedule(job.Cron, m.minCronInterval)
		if err != nil {
			return nil, err
		}
		next := sched.Next(from.In(loc))
		if next.IsZero() {
			return nil, fmt.Errorf("cron expression %q has no next run time", job.Cron)
		}
		return &next, nil
	}
	if job.RunAt != nil {
		t := job.RunAt.In(loc)
		return &t, nil
	}
	return nil, fmt.Errorf("schedule requires either cron or run_at")
}

func (m *Manager) loadPersisted() error {
	if m.storePath == "" {
		return nil
	}
	raw, err := os.ReadFile(m.storePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", m.storePath, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var doc schedulesFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse %s: %w", m.storePath, err)
	}

	loaded := make(map[string]*api.ScheduleJob, len(doc.Jobs))
	for _, item := range doc.Jobs {
		j := cloneJob(item)
		j.ID = strings.TrimSpace(j.ID)
		j.Name = strings.TrimSpace(j.Name)
		j.AgentID = strings.TrimSpace(j.AgentID)
		j.Cron = strings.TrimSpace(j.Cron)
		j.Timezone = strings.TrimSpace(j.Timezone)
		j.Command = strings.TrimSpace(j.Command)
		j.Prompt = strings.TrimSpace(j.Prompt)
		j.TargetKey = j.TargetKey.Normalize()
		if j.ID == "" || j.AgentID == "" || !j.TargetKey.Valid() {
			logx.Adapter().Warnf("scheduler skipping malformed job in %s: id=%q agent=%q", m.storePath, j.ID, j.AgentID)
			continue
		}
		if j.Cron == "" && j.RunAt == nil {
			logx.Adapter().Warnf("scheduler skipping job without trigger in %s: id=%q", m.storePath, j.ID)
			continue
		}
		loaded[j.ID] = &j
	}
	m.mu.Lock()
	m.jobs = loaded
	m.mu.Unlock()
	return nil
}

func (m *Manager) persistLocked() error {
	if m.storePath == "" {
		return nil
	}
	m.mu.Lock()
	snapshot := m.sortedJobsLocked("")
	m.mu.Unlock()

	raw, err := json.MarshalIndent(schedulesFile{Jobs: snapshot}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal schedules: %w", err)
	}
	raw = append(raw, '\n')
	if err := fsutil.WriteFileAtomic(m.storePath, raw, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", m.storePath, err)
	}
	return nil
}

func (m *Manager) persist() error {
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	return m.persistLocked()
}

func (m *Manager) sortedJobsLocked(agentID string) []api.ScheduleJob {
	agentID = strings.TrimSpace(agentID)
	out := make([]api.ScheduleJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		if agentID != "" && j.AgentID != agentID {
			continue
		}
		out = append(out, cloneJob(*j))
	}
	slices.SortFunc(out, func(a, b api.ScheduleJob) int {
		if a.AgentID != b.AgentID {
			return strings.Compare(a.AgentID, b.AgentID)
		}
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// List 返回指定 Agent（或全部，当 agentID 为空时）的定时任务快照副本。
func (m *Manager) List(agentID string) []api.ScheduleJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sortedJobsLocked(agentID)
}

// Upsert 创建或局部修改一条定时任务并原子落盘。
func (m *Manager) Upsert(patch api.SchedulePatch) (api.ScheduleJob, error) {
	agentID := strings.TrimSpace(patch.AgentID)
	if err := api.ValidateAgentID(agentID); err != nil {
		return api.ScheduleJob{}, err
	}
	id := strings.TrimSpace(patch.ID)
	now := m.nowTime()

	// 校验触发字段互斥关系：cron / run_at / run_after 每次请求至多指定一种非空触发器。
	triggerCount := 0
	hasCronPatch := patch.Cron != nil && strings.TrimSpace(*patch.Cron) != ""
	hasRunAtPatch := patch.RunAt != nil && strings.TrimSpace(*patch.RunAt) != ""
	hasRunAfterPatch := patch.RunAfter != nil && strings.TrimSpace(*patch.RunAfter) != ""
	if hasCronPatch {
		triggerCount++
	}
	if hasRunAtPatch {
		triggerCount++
	}
	if hasRunAfterPatch {
		triggerCount++
	}
	if triggerCount > 1 {
		return api.ScheduleJob{}, fmt.Errorf("only one of cron, run_at, or run_after may be specified")
	}

	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	m.mu.Lock()
	var (
		job     api.ScheduleJob
		existed bool
		prevJob api.ScheduleJob
	)
	if id != "" {
		existing, ok := m.jobs[id]
		if !ok {
			m.mu.Unlock()
			return api.ScheduleJob{}, fmt.Errorf("schedule %q not found", id)
		}
		if existing.AgentID != agentID {
			m.mu.Unlock()
			return api.ScheduleJob{}, fmt.Errorf("schedule %q does not belong to agent %q", id, agentID)
		}
		existed = true
		prevJob = cloneJob(*existing)
		job = cloneJob(*existing)
	} else {
		count := 0
		for _, j := range m.jobs {
			if j.AgentID == agentID && !m.isExpiredOneOffLocked(j, now) {
				count++
			}
		}
		if count >= maxJobsPerAgent {
			m.mu.Unlock()
			return api.ScheduleJob{}, fmt.Errorf("agent %q reached maximum schedule limit (%d)", agentID, maxJobsPerAgent)
		}
		target := patch.TargetKey.Normalize()
		if !target.Valid() || target.AgentID != agentID {
			m.mu.Unlock()
			return api.ScheduleJob{}, fmt.Errorf("valid target session key for agent %q is required", agentID)
		}
		job = api.ScheduleJob{
			ID:         m.newJobIDLocked(),
			AgentID:    agentID,
			Enabled:    true,
			TargetKey:  target,
			TimeoutSec: defaultCommandTimeoutSec,
		}
	}
	m.mu.Unlock()

	if patch.Name != nil {
		job.Name = strings.TrimSpace(*patch.Name)
	}
	if job.Name == "" {
		return api.ScheduleJob{}, fmt.Errorf("schedule name is required")
	}

	if patch.Timezone != nil {
		job.Timezone = strings.TrimSpace(*patch.Timezone)
	}
	loc, normTZ, err := resolveLocation(job.Timezone)
	if err != nil {
		return api.ScheduleJob{}, err
	}
	job.Timezone = normTZ

	if hasCronPatch {
		expr := strings.TrimSpace(*patch.Cron)
		if _, err := parseCronSchedule(expr, m.minCronInterval); err != nil {
			return api.ScheduleJob{}, err
		}
		job.Cron = expr
		job.RunAt = nil
	} else if hasRunAtPatch {
		t, err := parseRunAt(*patch.RunAt, loc)
		if err != nil {
			return api.ScheduleJob{}, err
		}
		if !t.After(now) {
			return api.ScheduleJob{}, fmt.Errorf("run_at %s must be in the future", t.Format(time.RFC3339))
		}
		job.RunAt = &t
		job.Cron = ""
	} else if hasRunAfterPatch {
		d, err := time.ParseDuration(strings.TrimSpace(*patch.RunAfter))
		if err != nil {
			return api.ScheduleJob{}, fmt.Errorf("invalid run_after %q: %w", *patch.RunAfter, err)
		}
		if d <= 0 {
			return api.ScheduleJob{}, fmt.Errorf("run_after must be positive")
		}
		t := now.Add(d).In(loc)
		job.RunAt = &t
		job.Cron = ""
	} else if !existed {
		return api.ScheduleJob{}, fmt.Errorf("one of cron, run_at, or run_after is required")
	} else {
		// 修改时若仅改了 timezone，重新校验已有 cron。
		if job.Cron != "" {
			if _, err := parseCronSchedule(job.Cron, m.minCronInterval); err != nil {
				return api.ScheduleJob{}, err
			}
		}
	}

	if patch.Command != nil {
		job.Command = strings.TrimSpace(*patch.Command)
	}
	if patch.Prompt != nil {
		job.Prompt = strings.TrimSpace(*patch.Prompt)
	}
	if job.Command == "" && job.Prompt == "" {
		return api.ScheduleJob{}, fmt.Errorf("at least one of prompt or command is required")
	}

	if patch.Enabled != nil {
		job.Enabled = *patch.Enabled
		if job.Enabled {
			job.ConsecutiveFailures = 0
		}
	}
	if patch.TimeoutSec != nil {
		if *patch.TimeoutSec < 0 || *patch.TimeoutSec > maxCommandTimeoutSec {
			return api.ScheduleJob{}, fmt.Errorf("timeout_sec must be between 0 and %d", maxCommandTimeoutSec)
		}
		job.TimeoutSec = *patch.TimeoutSec
	}
	if job.TimeoutSec == 0 {
		job.TimeoutSec = defaultCommandTimeoutSec
	}
	if patch.CooldownSec != nil {
		if *patch.CooldownSec < 0 {
			return api.ScheduleJob{}, fmt.Errorf("cooldown_sec must be >= 0")
		}
		job.CooldownSec = *patch.CooldownSec
	}

	// 若重新启用了已过期的一次性任务且未更新触发时间，直接提示错误而非立即空转。
	if job.Enabled && job.Cron == "" && job.RunAt != nil && !job.RunAt.After(now) {
		return api.ScheduleJob{}, fmt.Errorf("one-off schedule run_at %s is already in the past; set a new run_at or run_after", job.RunAt.Format(time.RFC3339))
	}

	next, err := m.nextFireTime(&job, now)
	if err != nil {
		return api.ScheduleJob{}, err
	}
	job.NextRunAt = next

	saved := cloneJob(job)
	m.mu.Lock()
	pruned := m.pruneExpiredOneOffLocked(now)
	m.jobs[saved.ID] = &saved
	m.mu.Unlock()

	if err := m.persistLocked(); err != nil {
		m.mu.Lock()
		for _, p := range pruned {
			restored := cloneJob(p)
			m.jobs[restored.ID] = &restored
		}
		if existed {
			restored := cloneJob(prevJob)
			m.jobs[restored.ID] = &restored
		} else {
			delete(m.jobs, saved.ID)
		}
		m.mu.Unlock()
		return api.ScheduleJob{}, err
	}

	if len(pruned) > 0 {
		logx.Adapter().Infof("scheduler pruned %d expired one-off job(s) during upsert", len(pruned))
	}
	logx.Adapter().Infof("scheduler upsert: id=%s agent=%s name=%q enabled=%t cron=%q run_at=%v next=%v",
		saved.ID, saved.AgentID, saved.Name, saved.Enabled, saved.Cron, saved.RunAt, saved.NextRunAt)
	return cloneJob(saved), nil
}

// Delete 删除归属于指定 Agent 的定时任务并原子落盘。
func (m *Manager) Delete(agentID, id string) error {
	agentID = strings.TrimSpace(agentID)
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("schedule id is required")
	}

	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	m.mu.Lock()
	existing, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("schedule %q not found", id)
	}
	if agentID != "" && existing.AgentID != agentID {
		m.mu.Unlock()
		return fmt.Errorf("schedule %q does not belong to agent %q", id, agentID)
	}
	backup := cloneJob(*existing)
	delete(m.jobs, id)
	m.mu.Unlock()

	if err := m.persistLocked(); err != nil {
		m.mu.Lock()
		restored := cloneJob(backup)
		m.jobs[restored.ID] = &restored
		m.mu.Unlock()
		return err
	}

	logx.Adapter().Infof("scheduler delete: id=%s agent=%s name=%q", backup.ID, backup.AgentID, backup.Name)
	return nil
}

// RebindSession 将归属于 oldKey 的活跃与暂停定时任务原子改绑到 newKey 并落盘，跳过已进入终态的一次性任务。
func (m *Manager) RebindSession(oldKey, newKey api.SessionKey) (int, error) {
	oldKey = oldKey.Normalize()
	newKey = newKey.Normalize()
	if !oldKey.Valid() || !newKey.Valid() {
		return 0, fmt.Errorf("valid old and new session keys are required")
	}
	if oldKey.AgentID != newKey.AgentID {
		return 0, fmt.Errorf("cannot rebind schedule across agents (%q -> %q)", oldKey.AgentID, newKey.AgentID)
	}
	if oldKey == newKey {
		return 0, nil
	}

	now := m.nowTime()

	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	var migratedIDs []string
	m.mu.Lock()
	for id, j := range m.jobs {
		if j.TargetKey != oldKey {
			continue
		}
		if _, terminal := m.oneOffTerminalAtLocked(j, now); terminal {
			continue
		}
		j.TargetKey = newKey
		migratedIDs = append(migratedIDs, id)
	}
	m.mu.Unlock()
	if len(migratedIDs) == 0 {
		return 0, nil
	}

	if err := m.persistLocked(); err != nil {
		m.mu.Lock()
		for _, id := range migratedIDs {
			if j, ok := m.jobs[id]; ok && j.TargetKey == newKey {
				j.TargetKey = oldKey
			}
		}
		m.mu.Unlock()
		return 0, err
	}

	logx.Adapter().Infof("scheduler rebind session: agent=%s old=%s new=%s count=%d",
		newKey.AgentID, oldKey.SessionID, newKey.SessionID, len(migratedIDs))
	return len(migratedIDs), nil
}

func (m *Manager) newJobIDLocked() string {
	for range 8 {
		candidate := uuid.NewString()[:8]
		if _, dup := m.jobs[candidate]; !dup {
			return candidate
		}
	}
	return uuid.NewString()
}
