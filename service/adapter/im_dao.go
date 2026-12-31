package adapter

import (
	"encoding/json"
	"fmt"
	"time"

	"HyperBot/service/sqlitex"

	"gorm.io/gorm"
)

type imChannelRow struct {
	Name           string    `gorm:"primaryKey"`
	Type           string    `gorm:"not null"`
	Enabled        bool      `gorm:"not null"`
	OptionsJSON    string    `gorm:"column:options_json;not null"`
	AllowUsersJSON string    `gorm:"column:allow_users_json;not null"`
	UpdatedAt      time.Time `gorm:"not null"`
}

func (imChannelRow) TableName() string { return "channels" }

type imRouteRow struct {
	ChannelName string       `gorm:"primaryKey;column:channel_name;not null"`
	ChatType    string       `gorm:"primaryKey;column:chat_type;not null"`
	PeerID      string       `gorm:"primaryKey;column:peer_id;not null"`
	AgentID     string       `gorm:"column:agent_id;not null;index:idx_routes_agent"`
	UpdatedAt   time.Time    `gorm:"not null"`
	Channel     imChannelRow `gorm:"foreignKey:ChannelName;references:Name;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT;"`
}

func (imRouteRow) TableName() string { return "routes" }

type imSessionRow struct {
	ChannelID string    `gorm:"primaryKey;column:channel_id;not null"`
	ChatType  string    `gorm:"primaryKey;column:chat_type;not null"`
	PeerID    string    `gorm:"primaryKey;column:peer_id;not null"`
	AgentID   string    `gorm:"column:agent_id;not null;index:idx_sessions_key,priority:1"`
	UserID    string    `gorm:"column:user_id;not null;index:idx_sessions_key,priority:2"`
	SessionID string    `gorm:"column:session_id;not null;index:idx_sessions_key,priority:3"`
	UpdatedAt time.Time `gorm:"not null"`
}

func (imSessionRow) TableName() string { return "sessions" }

func openIMDB(dbPath string) (*gorm.DB, error) {
	// 按父表 -> 子表顺序注册，保证 SQLite 外键约束迁移顺序确定。
	return sqlitex.Open(dbPath, &imChannelRow{}, &imRouteRow{}, &imSessionRow{})
}

func encodeIMChannelRow(name string, ch IMChannelConfig, now time.Time) (imChannelRow, error) {
	ch.Normalize()
	var opts any = map[string]string{}
	if len(ch.Options) > 0 {
		opts = ch.Options
	}
	optsBytes, err := json.Marshal(opts)
	if err != nil {
		return imChannelRow{}, fmt.Errorf("marshal options for channel %q: %w", name, err)
	}
	var allow any = []string{}
	if len(ch.AllowUsers) > 0 {
		allow = ch.AllowUsers
	}
	allowBytes, err := json.Marshal(allow)
	if err != nil {
		return imChannelRow{}, fmt.Errorf("marshal allow_users for channel %q: %w", name, err)
	}
	return imChannelRow{
		Name:           name,
		Type:           ch.Type,
		Enabled:        ch.Enabled,
		OptionsJSON:    string(optsBytes),
		AllowUsersJSON: string(allowBytes),
		UpdatedAt:      now.UTC(),
	}, nil
}

func decodeIMChannelRow(row imChannelRow) (IMChannelConfig, error) {
	var opts map[string]string
	if row.OptionsJSON != "" {
		if err := json.Unmarshal([]byte(row.OptionsJSON), &opts); err != nil {
			return IMChannelConfig{}, fmt.Errorf("parse options_json for channel %q: %w", row.Name, err)
		}
	}
	var allow []string
	if row.AllowUsersJSON != "" {
		if err := json.Unmarshal([]byte(row.AllowUsersJSON), &allow); err != nil {
			return IMChannelConfig{}, fmt.Errorf("parse allow_users_json for channel %q: %w", row.Name, err)
		}
	}
	ch := IMChannelConfig{
		Type:       row.Type,
		Enabled:    row.Enabled,
		AllowUsers: allow,
		Options:    opts,
	}
	ch.Normalize()
	return ch, nil
}
