package im

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

const (
	// DefaultBindingsFile 是 IM 回复路由持久化文件名（位于 <HYPERBOT_HOME>/state/im-reply-bindings.json）。
	DefaultBindingsFile  = "im-reply-bindings.json"
	persistedBindingsVer = 1
)

type persistedBinding struct {
	AgentID   string    `json:"agentId"`
	UserID    string    `json:"userId"`
	SessionID string    `json:"sessionId"`
	ChannelID string    `json:"channelId"`
	ChatType  string    `json:"chatType"`
	PeerID    string    `json:"peerId"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

type persistedBindingsFile struct {
	Version  int                `json:"version"`
	Bindings []persistedBinding `json:"bindings"`
}

func (m *Manager) loadPersistedBindings() {
	if strings.TrimSpace(m.bindingsPath) == "" {
		return
	}
	data, err := os.ReadFile(m.bindingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logx.Adapter().Warnf("im load persisted bindings failed (%s): %v", m.bindingsPath, err)
		}
		return
	}
	var doc persistedBindingsFile
	if err := json.Unmarshal(data, &doc); err != nil {
		logx.Adapter().Warnf("im parse persisted bindings failed (%s): %v", m.bindingsPath, err)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range doc.Bindings {
		key := (api.SessionKey{
			AgentID:   entry.AgentID,
			UserID:    entry.UserID,
			SessionID: entry.SessionID,
		}).Normalize()
		if !key.Valid() || key.UserID == "" {
			continue
		}
		chID := strings.TrimSpace(entry.ChannelID)
		bc := m.channels[chID]
		if bc == nil || bc.agentID != key.AgentID {
			continue
		}
		peerID := strings.TrimSpace(entry.PeerID)
		if peerID == "" {
			continue
		}
		chatType := strings.TrimSpace(entry.ChatType)
		if chatType == "" {
			chatType = ChatTypeC2C
		}
		// 刻意不持久化 ReplyToMsgID：进程重启后触发的主动推送不附带过期的被动回复消息 ID。
		m.replyBindings[key] = replyBinding{
			ChannelID:    bc.ch.ID(),
			ChatType:     chatType,
			PeerID:       peerID,
			ReplyToMsgID: "",
			UpdatedAt:    entry.UpdatedAt,
		}
	}
}

func (m *Manager) persistBindings() error {
	path := strings.TrimSpace(m.bindingsPath)
	if path == "" {
		return nil
	}

	m.bindingsMu.Lock()
	defer m.bindingsMu.Unlock()

	m.mu.Lock()
	items := make([]persistedBinding, 0, len(m.replyBindings))
	for key, b := range m.replyBindings {
		items = append(items, persistedBinding{
			AgentID:   key.AgentID,
			UserID:    key.UserID,
			SessionID: key.SessionID,
			ChannelID: b.ChannelID,
			ChatType:  b.ChatType,
			PeerID:    b.PeerID,
			UpdatedAt: b.UpdatedAt,
		})
	}
	m.mu.Unlock()

	sort.Slice(items, func(i, j int) bool {
		if items[i].AgentID != items[j].AgentID {
			return items[i].AgentID < items[j].AgentID
		}
		if items[i].UserID != items[j].UserID {
			return items[i].UserID < items[j].UserID
		}
		return items[i].SessionID < items[j].SessionID
	})

	payload, err := json.MarshalIndent(persistedBindingsFile{
		Version:  persistedBindingsVer,
		Bindings: items,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal persisted bindings: %w", err)
	}
	payload = append(payload, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create bindings directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-bindings-*")
	if err != nil {
		return fmt.Errorf("create temp bindings file: %w", err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	renamed = true
	return nil
}
