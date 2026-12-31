package gateway

import (
	"encoding/json"
	"fmt"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/sqlitex"

	"gorm.io/gorm"
)

type gatewayModelRow struct {
	Preset          string    `gorm:"primaryKey;column:preset;not null"`
	Model           string    `gorm:"column:model;not null"`
	BaseURL         string    `gorm:"column:base_url;not null"`
	APIKey          string    `gorm:"column:api_key;not null"`
	APIType         string    `gorm:"column:api_type;not null"`
	AuthHeader      string    `gorm:"column:auth_header;not null"`
	Stream          bool      `gorm:"column:stream;not null"`
	ContextWindow   int       `gorm:"column:context_window;not null"`
	MaxTokens       int       `gorm:"column:max_tokens;not null"`
	ReasoningEffort string    `gorm:"column:reasoning_effort;not null"`
	Vision          bool      `gorm:"column:vision;not null"`
	MaxViewImages   *int      `gorm:"column:max_view_images"`
	HTTPTimeout     int       `gorm:"column:http_timeout;not null"`
	UpdatedAt       time.Time `gorm:"column:updated_at;not null"`
}

func (gatewayModelRow) TableName() string { return "models" }

type gatewayMCPRow struct {
	ID          string    `gorm:"primaryKey;column:id;not null"`
	Enabled     bool      `gorm:"column:enabled;not null"`
	Type        string    `gorm:"column:type;not null"`
	Endpoint    string    `gorm:"column:endpoint;not null"`
	HeadersJSON string    `gorm:"column:headers_json;not null"`
	Command     string    `gorm:"column:command;not null"`
	ArgsJSON    string    `gorm:"column:args_json;not null"`
	Description string    `gorm:"column:description;not null"`
	Timeout     int       `gorm:"column:timeout;not null"`
	UpdatedAt   time.Time `gorm:"column:updated_at;not null"`
}

func (gatewayMCPRow) TableName() string { return "mcp_servers" }

type gatewayAgentRow struct {
	ID          string          `gorm:"primaryKey;column:id;not null"`
	Name        string          `gorm:"column:name;not null"`
	ModelPreset string          `gorm:"column:model_preset;not null;index:idx_agents_model_preset"`
	UpdatedAt   time.Time       `gorm:"column:updated_at;not null"`
	ModelRef    gatewayModelRow `gorm:"foreignKey:ModelPreset;references:Preset;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT;"`
}

func (gatewayAgentRow) TableName() string { return "agents" }

type gatewayAgentMCPRow struct {
	AgentID  string          `gorm:"primaryKey;column:agent_id;not null"`
	MCPID    string          `gorm:"primaryKey;column:mcp_id;not null;index:idx_agent_mcps_mcp"`
	Position int             `gorm:"column:position;not null;default:0"`
	AgentRef gatewayAgentRow `gorm:"foreignKey:AgentID;references:ID;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
	MCPRef   gatewayMCPRow   `gorm:"foreignKey:MCPID;references:ID;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT;"`
}

func (gatewayAgentMCPRow) TableName() string { return "agent_mcps" }

func openGatewayDB(dbPath string) (*gorm.DB, error) {
	// 按父表 -> 子表顺序注册，确保 SQLite 外键约束建表顺序确定。
	return sqlitex.Open(dbPath, &gatewayModelRow{}, &gatewayMCPRow{}, &gatewayAgentRow{}, &gatewayAgentMCPRow{})
}

func encodeGatewayModelRow(preset string, m config.Model, now time.Time) gatewayModelRow {
	cp := m.Clone()
	NormalizeModel(&cp)
	var maxView *int
	if cp.MaxViewImages != nil {
		v := *cp.MaxViewImages
		maxView = &v
	}
	return gatewayModelRow{
		Preset:          preset,
		Model:           cp.Model,
		BaseURL:         cp.BaseURL,
		APIKey:          cp.APIKey,
		APIType:         cp.APIType,
		AuthHeader:      cp.AuthHeader,
		Stream:          cp.Stream,
		ContextWindow:   cp.ContextWindow,
		MaxTokens:       cp.MaxTokens,
		ReasoningEffort: cp.ReasoningEffort,
		Vision:          cp.Vision,
		MaxViewImages:   maxView,
		HTTPTimeout:     cp.HTTPTimeout,
		UpdatedAt:       now.UTC(),
	}
}

func decodeGatewayModelRow(row gatewayModelRow) config.Model {
	var maxView *int
	if row.MaxViewImages != nil {
		v := *row.MaxViewImages
		maxView = &v
	}
	m := config.Model{
		Model:           row.Model,
		BaseURL:         row.BaseURL,
		APIKey:          row.APIKey,
		APIType:         row.APIType,
		AuthHeader:      row.AuthHeader,
		Stream:          row.Stream,
		ContextWindow:   row.ContextWindow,
		MaxTokens:       row.MaxTokens,
		ReasoningEffort: row.ReasoningEffort,
		Vision:          row.Vision,
		MaxViewImages:   maxView,
		HTTPTimeout:     row.HTTPTimeout,
	}
	NormalizeModel(&m)
	return m
}

func encodeGatewayMCPRow(id string, srv config.MCPServer, now time.Time) (gatewayMCPRow, error) {
	cp := srv.Clone()
	NormalizeMCPServer(&cp)

	var headers any = map[string]string{}
	if len(cp.Headers) > 0 {
		headers = cp.Headers
	}
	headersBytes, err := json.Marshal(headers)
	if err != nil {
		return gatewayMCPRow{}, fmt.Errorf("marshal headers for mcp server %q: %w", id, err)
	}

	var args any = []string{}
	if len(cp.Args) > 0 {
		args = cp.Args
	}
	argsBytes, err := json.Marshal(args)
	if err != nil {
		return gatewayMCPRow{}, fmt.Errorf("marshal args for mcp server %q: %w", id, err)
	}

	return gatewayMCPRow{
		ID:          id,
		Enabled:     cp.Enabled,
		Type:        string(cp.Type),
		Endpoint:    cp.Endpoint,
		HeadersJSON: string(headersBytes),
		Command:     cp.Command,
		ArgsJSON:    string(argsBytes),
		Description: cp.Description,
		Timeout:     cp.Timeout,
		UpdatedAt:   now.UTC(),
	}, nil
}

func decodeGatewayMCPRow(row gatewayMCPRow) (config.MCPServer, error) {
	var headers map[string]string
	if row.HeadersJSON != "" {
		if err := json.Unmarshal([]byte(row.HeadersJSON), &headers); err != nil {
			return config.MCPServer{}, fmt.Errorf("parse headers_json for mcp server %q: %w", row.ID, err)
		}
		if len(headers) == 0 {
			headers = nil
		}
	}
	var args []string
	if row.ArgsJSON != "" {
		if err := json.Unmarshal([]byte(row.ArgsJSON), &args); err != nil {
			return config.MCPServer{}, fmt.Errorf("parse args_json for mcp server %q: %w", row.ID, err)
		}
		if len(args) == 0 {
			args = nil
		}
	}
	srv := config.MCPServer{
		Enabled:     row.Enabled,
		Type:        config.MCPType(row.Type),
		Endpoint:    row.Endpoint,
		Headers:     headers,
		Command:     row.Command,
		Args:        args,
		Description: row.Description,
		Timeout:     row.Timeout,
	}
	NormalizeMCPServer(&srv)
	return srv, nil
}
