package api

import "time"

const (
	// ScheduleUpsertToolName 创建、修改或启停定时任务的宿主工具名。
	ScheduleUpsertToolName = "schedule_upsert"
	// ScheduleListToolName 查询当前 Agent 定时任务列表的宿主工具名。
	ScheduleListToolName = "schedule_list"
	// ScheduleDeleteToolName 删除定时任务的宿主工具名。
	ScheduleDeleteToolName = "schedule_delete"
)

// ScheduleJob 描述一条持久化的定时任务（落盘于 <HYPERBOT_HOME>/adapters/scheduler/scheduler.db）。
type ScheduleJob struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	AgentID     string     `json:"agent_id"`
	Enabled     bool       `json:"enabled"`
	Cron        string     `json:"cron,omitempty"`
	Timezone    string     `json:"timezone,omitempty"`
	RunAt       *time.Time `json:"run_at,omitempty"`
	Command     string     `json:"command,omitempty"`
	Prompt      string     `json:"prompt,omitempty"`
	TargetKey   SessionKey `json:"target_key"`
	TimeoutSec  int        `json:"timeout_sec,omitempty"`
	CooldownSec int        `json:"cooldown_sec,omitempty"`

	LastRunAt           *time.Time `json:"last_run_at,omitempty"`
	NextRunAt           *time.Time `json:"next_run_at,omitempty"`
	LastStatus          string     `json:"last_status,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	LastTriggeredAt     *time.Time `json:"last_triggered_at,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures,omitempty"`
}

// SchedulePatch 描述 schedule_upsert 的新建或局部修改请求。
type SchedulePatch struct {
	ID          string
	AgentID     string
	TargetKey   SessionKey
	Name        *string
	Cron        *string
	Timezone    *string
	RunAt       *string
	RunAfter    *string
	Command     *string
	Prompt      *string
	Enabled     *bool
	TimeoutSec  *int
	CooldownSec *int
}

// ScheduleService 定义跨界定时任务管理契约，由 service/adapter/scheduler 实现，供 Gateway 宿主工具调用。
type ScheduleService interface {
	List(agentID string) []ScheduleJob
	Upsert(patch SchedulePatch) (ScheduleJob, error)
	Delete(agentID, id string) error
}
