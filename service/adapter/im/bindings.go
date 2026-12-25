package im

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/fsutil"
	"HyperBot/service/logx"
)

const (
	// DefaultBindingsFile 是 IM 回复路由持久化文件名（位于 <HYPERBOT_HOME>/state/im-reply-bindings.json）。
	DefaultBindingsFile  = "im-reply-bindings.json"
	persistedBindingsVer = 2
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

// replyBindingStore 统一维护 IM 会话窗口到活跃 SessionID 的映射与 SessionKey 到 DeliveryRoute 的回邮表，
// 并负责原子持久化到 state/im-reply-bindings.json（刻意不落盘 ReplyToMsgID）。
// 锁序约束：persistMu -> mu；mu 为叶锁，绝不在持有 mu 时执行磁盘 I/O 或调用 onRotate。
type replyBindingStore struct {
	persistPath string

	persistMu sync.Mutex

	mu             sync.Mutex
	activeSessions map[ConversationKey]string
	deliveryRoutes map[api.SessionKey]DeliveryRoute
}

func newReplyBindingStore(persistPath string) *replyBindingStore {
	return &replyBindingStore{
		persistPath:    strings.TrimSpace(persistPath),
		activeSessions: make(map[ConversationKey]string),
		deliveryRoutes: make(map[api.SessionKey]DeliveryRoute),
	}
}

func (s *replyBindingStore) Load(canRoute func(agentID string, conv ConversationKey) bool) {
	if s == nil || s.persistPath == "" {
		return
	}
	data, err := os.ReadFile(s.persistPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logx.Adapter().Warnf("im load persisted bindings failed (%s): %v", s.persistPath, err)
		}
		return
	}
	var doc persistedBindingsFile
	if err := json.Unmarshal(data, &doc); err != nil {
		logx.Adapter().Warnf("im parse persisted bindings failed (%s): %v", s.persistPath, err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	bestKey := make(map[ConversationKey]api.SessionKey)
	bestUpdated := make(map[ConversationKey]time.Time)
	for _, entry := range doc.Bindings {
		if strings.TrimSpace(entry.ChannelID) == "" || strings.TrimSpace(entry.PeerID) == "" {
			continue
		}
		conv := (ConversationKey{
			ChannelID: entry.ChannelID,
			ChatType:  entry.ChatType,
			PeerID:    entry.PeerID,
		}).Normalize()
		key := (api.SessionKey{
			AgentID:   entry.AgentID,
			UserID:    entry.UserID,
			SessionID: entry.SessionID,
		}).Normalize()
		if !key.Valid() || !conv.Valid() {
			continue
		}
		// 方案 2 强不变量：仅恢复 UserID 与 <channelId>:<chatType>:<peerId> 一致的记录，旧版 v1 条目静默跳过。
		if key.UserID != conv.UserID() {
			continue
		}
		if canRoute != nil && !canRoute(key.AgentID, conv) {
			continue
		}
		if prevKey, exists := bestKey[conv]; exists {
			if entry.UpdatedAt.Before(bestUpdated[conv]) {
				continue
			}
			delete(s.deliveryRoutes, prevKey)
		}
		// 刻意不持久化 ReplyToMsgID：进程重启后触发的主动推送不附带过期的被动回复消息 ID。
		s.deliveryRoutes[key] = DeliveryRoute{
			Conversation: conv,
			ReplyToMsgID: "",
			UpdatedAt:    entry.UpdatedAt,
		}
		s.activeSessions[conv] = key.SessionID
		bestKey[conv] = key
		bestUpdated[conv] = entry.UpdatedAt
	}
}

func (s *replyBindingStore) ResolveOrCreate(agentID string, conv ConversationKey, replyToMsgID string, now time.Time) (api.SessionKey, DeliveryRoute, bool) {
	conv = conv.Normalize()
	route := DeliveryRoute{
		Conversation: conv,
		ReplyToMsgID: strings.TrimSpace(replyToMsgID),
		UpdatedAt:    now,
	}

	s.mu.Lock()
	sessionID := s.activeSessions[conv]
	sessionCreated := false
	if sessionID == "" {
		sessionID = conv.NewSessionID()
		s.activeSessions[conv] = sessionID
		sessionCreated = true
	}
	key := (api.SessionKey{
		AgentID:   agentID,
		UserID:    conv.UserID(),
		SessionID: sessionID,
	}).Normalize()
	prev, existed := s.deliveryRoutes[key]
	staleRemoved := false
	for k, existing := range s.deliveryRoutes {
		if k != key && existing.Conversation == conv {
			delete(s.deliveryRoutes, k)
			staleRemoved = true
		}
	}
	s.deliveryRoutes[key] = route
	routeChanged := sessionCreated || !existed || staleRemoved || prev.Conversation != conv
	s.mu.Unlock()

	return key, route, routeChanged
}

func (s *replyBindingStore) LookupDelivery(key api.SessionKey) (DeliveryRoute, bool) {
	if s == nil {
		return DeliveryRoute{}, false
	}
	key = key.Normalize()
	s.mu.Lock()
	route, ok := s.deliveryRoutes[key]
	s.mu.Unlock()
	return route, ok
}

func (s *replyBindingStore) HasDelivery(key api.SessionKey, canDeliver func(ConversationKey) bool) bool {
	if s == nil {
		return false
	}
	key = key.Normalize()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" {
		return false
	}
	s.mu.Lock()
	route, ok := s.deliveryRoutes[key]
	s.mu.Unlock()
	if !ok {
		return false
	}
	if canDeliver != nil && !canDeliver(route.Conversation) {
		return false
	}
	return true
}

func (s *replyBindingStore) Rotate(oldKey api.SessionKey, route DeliveryRoute, onRotate func(oldKey, newKey api.SessionKey) (int, error)) (api.SessionKey, int, error) {
	conv := route.Conversation.Normalize()
	route.Conversation = conv

	s.mu.Lock()
	var newSessionID string
	for {
		candidate := conv.NewSessionID()
		if candidate != oldKey.SessionID {
			newSessionID = candidate
			break
		}
	}
	newKey := (api.SessionKey{
		AgentID:   oldKey.AgentID,
		UserID:    conv.UserID(),
		SessionID: newSessionID,
	}).Normalize()
	prevSessionID := s.activeSessions[conv]
	s.activeSessions[conv] = newKey.SessionID
	// 暂留 oldKey 直至 onRotate 成功，确保过渡期 newKey 已可投递且失败可回滚。
	s.deliveryRoutes[newKey] = route
	s.mu.Unlock()

	var migrated int
	if onRotate != nil {
		var err error
		migrated, err = onRotate(oldKey, newKey)
		if err != nil {
			s.mu.Lock()
			delete(s.deliveryRoutes, newKey)
			if prevSessionID == "" {
				delete(s.activeSessions, conv)
			} else {
				s.activeSessions[conv] = prevSessionID
			}
			s.mu.Unlock()
			return api.SessionKey{}, 0, err
		}
	}

	removed := make(map[api.SessionKey]DeliveryRoute)
	s.mu.Lock()
	for k, r := range s.deliveryRoutes {
		if k == newKey {
			continue
		}
		if k == oldKey || r.Conversation == conv {
			removed[k] = r
			delete(s.deliveryRoutes, k)
		}
	}
	s.mu.Unlock()

	if err := s.Persist(); err != nil {
		s.mu.Lock()
		delete(s.deliveryRoutes, newKey)
		for k, r := range removed {
			s.deliveryRoutes[k] = r
		}
		if prevSessionID == "" {
			delete(s.activeSessions, conv)
		} else {
			s.activeSessions[conv] = prevSessionID
		}
		s.mu.Unlock()
		if migrated > 0 && onRotate != nil {
			if _, revErr := onRotate(newKey, oldKey); revErr != nil {
				logx.Adapter().Warnf("im session rotate rollback schedules failed: channel=%s peer=%s err=%v",
					conv.ChannelID, conv.PeerID, revErr)
			}
		}
		return api.SessionKey{}, 0, err
	}

	return newKey, migrated, nil
}

func (s *replyBindingStore) Persist() error {
	if s == nil || s.persistPath == "" {
		return nil
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	items := make([]persistedBinding, 0, len(s.deliveryRoutes))
	for key, r := range s.deliveryRoutes {
		items = append(items, persistedBinding{
			AgentID:   key.AgentID,
			UserID:    key.UserID,
			SessionID: key.SessionID,
			ChannelID: r.Conversation.ChannelID,
			ChatType:  r.Conversation.ChatType,
			PeerID:    r.Conversation.PeerID,
			UpdatedAt: r.UpdatedAt,
		})
	}
	s.mu.Unlock()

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
	return fsutil.WriteFileAtomic(s.persistPath, payload, 0o600)
}
