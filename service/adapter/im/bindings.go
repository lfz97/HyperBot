package im

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/fsutil"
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
	bestKey := make(map[peerKey]api.SessionKey)
	bestUpdated := make(map[peerKey]time.Time)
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
		pk := peerKey{
			ChannelID: bc.ch.ID(),
			ChatType:  chatType,
			PeerID:    peerID,
		}
		if prevKey, exists := bestKey[pk]; exists {
			if entry.UpdatedAt.Before(bestUpdated[pk]) {
				continue
			}
			delete(m.replyBindings, prevKey)
		}
		// 刻意不持久化 ReplyToMsgID：进程重启后触发的主动推送不附带过期的被动回复消息 ID。
		m.replyBindings[key] = replyBinding{
			ChannelID:    bc.ch.ID(),
			ChatType:     chatType,
			PeerID:       peerID,
			ReplyToMsgID: "",
			UpdatedAt:    entry.UpdatedAt,
		}
		m.activeSessions[pk] = key.SessionID
		bestKey[pk] = key
		bestUpdated[pk] = entry.UpdatedAt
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
	return fsutil.WriteFileAtomic(path, payload, 0o600)
}
