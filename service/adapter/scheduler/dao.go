package scheduler

import (
	"fmt"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/sqlitex"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type scheduleJobRow struct {
	ID                  string `gorm:"primaryKey"`
	Name                string `gorm:"not null"`
	AgentID             string `gorm:"not null;index:idx_jobs_agent"`
	Enabled             bool   `gorm:"not null;index:idx_jobs_next_run,priority:1"`
	Cron                string
	Timezone            string
	RunAt               *time.Time
	Command             string
	Prompt              string
	TargetAgentID       string `gorm:"not null"`
	TargetUserID        string `gorm:"not null"`
	TargetSessionID     string `gorm:"not null"`
	TimeoutSec          int    `gorm:"not null"`
	CooldownSec         int    `gorm:"not null"`
	LastRunAt           *time.Time
	NextRunAt           *time.Time `gorm:"index:idx_jobs_next_run,priority:2"`
	LastStatus          string
	LastError           string
	LastTriggeredAt     *time.Time
	ConsecutiveFailures int `gorm:"not null"`
}

func (scheduleJobRow) TableName() string { return "jobs" }

func jobToRow(j api.ScheduleJob) scheduleJobRow {
	target := j.TargetKey.Normalize()
	return scheduleJobRow{
		ID:                  j.ID,
		Name:                j.Name,
		AgentID:             j.AgentID,
		Enabled:             j.Enabled,
		Cron:                j.Cron,
		Timezone:            j.Timezone,
		RunAt:               cloneTimePtr(j.RunAt),
		Command:             j.Command,
		Prompt:              j.Prompt,
		TargetAgentID:       target.AgentID,
		TargetUserID:        target.UserID,
		TargetSessionID:     target.SessionID,
		TimeoutSec:          j.TimeoutSec,
		CooldownSec:         j.CooldownSec,
		LastRunAt:           cloneTimePtr(j.LastRunAt),
		NextRunAt:           cloneTimePtr(j.NextRunAt),
		LastStatus:          j.LastStatus,
		LastError:           j.LastError,
		LastTriggeredAt:     cloneTimePtr(j.LastTriggeredAt),
		ConsecutiveFailures: j.ConsecutiveFailures,
	}
}

func rowToJob(r scheduleJobRow) api.ScheduleJob {
	return api.ScheduleJob{
		ID:       r.ID,
		Name:     r.Name,
		AgentID:  r.AgentID,
		Enabled:  r.Enabled,
		Cron:     r.Cron,
		Timezone: r.Timezone,
		RunAt:    cloneTimePtr(r.RunAt),
		Command:  r.Command,
		Prompt:   r.Prompt,
		TargetKey: (api.SessionKey{
			AgentID:   r.TargetAgentID,
			UserID:    r.TargetUserID,
			SessionID: r.TargetSessionID,
		}).Normalize(),
		TimeoutSec:          r.TimeoutSec,
		CooldownSec:         r.CooldownSec,
		LastRunAt:           cloneTimePtr(r.LastRunAt),
		NextRunAt:           cloneTimePtr(r.NextRunAt),
		LastStatus:          r.LastStatus,
		LastError:           r.LastError,
		LastTriggeredAt:     cloneTimePtr(r.LastTriggeredAt),
		ConsecutiveFailures: r.ConsecutiveFailures,
	}
}

type jobDAO struct {
	db *gorm.DB
}

func openJobDAO(dbPath string) (*jobDAO, error) {
	db, err := sqlitex.Open(dbPath, &scheduleJobRow{})
	if err != nil {
		return nil, err
	}
	return &jobDAO{db: db}, nil
}

func (d *jobDAO) Close() error {
	if d == nil {
		return nil
	}
	return sqlitex.Close(d.db)
}

func (d *jobDAO) ListAll() ([]api.ScheduleJob, error) {
	if d == nil {
		return nil, nil
	}
	var rows []scheduleJobRow
	if err := d.db.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list schedule jobs: %w", err)
	}
	out := make([]api.ScheduleJob, 0, len(rows))
	for _, r := range rows {
		out = append(out, rowToJob(r))
	}
	return out, nil
}

func (d *jobDAO) Apply(upserts []api.ScheduleJob, deleteIDs []string) error {
	if d == nil || (len(upserts) == 0 && len(deleteIDs) == 0) {
		return nil
	}
	return d.db.Transaction(func(tx *gorm.DB) error {
		if len(deleteIDs) > 0 {
			if err := tx.Where("id IN ?", deleteIDs).Delete(&scheduleJobRow{}).Error; err != nil {
				return fmt.Errorf("delete schedule jobs: %w", err)
			}
		}
		if len(upserts) > 0 {
			rows := make([]scheduleJobRow, 0, len(upserts))
			for _, j := range upserts {
				rows = append(rows, jobToRow(j))
			}
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&rows).Error; err != nil {
				return fmt.Errorf("upsert schedule jobs: %w", err)
			}
		}
		return nil
	})
}
