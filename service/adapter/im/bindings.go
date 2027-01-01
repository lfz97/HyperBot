package im

import (
	"slices"
	"strings"
	"sync"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

// replyBindingStore 统一维护 IM 会话窗口到活跃 SessionID 的映射与 SessionKey 到 DeliveryRoute 的回邮表，
// 并经由 SessionStore 持久化到 adapters/im/im.db 的 sessions 表（刻意不落盘 ReplyToMsgID）。
// 锁序约束：rotateMu -> persistMu -> mu；mu 为叶锁，绝不在持有 mu 时执行数据库 I/O 或调用 onRotate。
type replyBindingStore struct {
	store SessionStore

	rotateMu  sync.Mutex
	persistMu sync.Mutex

	mu             sync.Mutex
	activeSessions map[ConversationKey]string
	deliveryRoutes map[api.SessionKey]DeliveryRoute
}

func newReplyBindingStore(store SessionStore) *replyBindingStore {
	return &replyBindingStore{
		store:          store,
		activeSessions: make(map[ConversationKey]string),
		deliveryRoutes: make(map[api.SessionKey]DeliveryRoute),
	}
}

func (s *replyBindingStore) Load(canRoute func(agentID string, conv ConversationKey) bool) {
	if s == nil || s.store == nil {
		return
	}
	entries, err := s.store.ListSessions()
	if err != nil {
		logx.Adapter().Warnf("im load persisted sessions failed: %v", err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	bestKey := make(map[ConversationKey]api.SessionKey)
	bestUpdated := make(map[ConversationKey]time.Time)
	for _, entry := range entries {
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
		// 强不变量：仅恢复 UserID 与 <channelId>:<chatType>:<peerId> 一致的记录。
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

// C2CPeers 返回指定渠道在内存中已知的全部单聊（c2c）去重对端 ID（按字典序稳定排序）。
func (s *replyBindingStore) C2CPeers(channelID string) []string {
	if s == nil {
		return nil
	}
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var peers []string
	for conv := range s.activeSessions {
		if conv.ChannelID == channelID && conv.ChatType == ChatTypeC2C && conv.PeerID != "" {
			peers = append(peers, conv.PeerID)
		}
	}
	slices.Sort(peers)
	return peers
}

func (s *replyBindingStore) Rotate(oldKey api.SessionKey, route DeliveryRoute, onRotate func(oldKey, newKey api.SessionKey) (int, error)) (api.SessionKey, int, error) {
	oldKey = oldKey.Normalize()
	conv := route.Conversation.Normalize()
	route.Conversation = conv

	s.rotateMu.Lock()
	defer s.rotateMu.Unlock()

	s.mu.Lock()
	prevSessionID := s.activeSessions[conv]
	effectiveOldKey := oldKey
	if prevSessionID != "" && effectiveOldKey.SessionID != prevSessionID {
		effectiveOldKey.SessionID = prevSessionID
		effectiveOldKey.UserID = conv.UserID()
	}
	var newSessionID string
	for {
		candidate := conv.NewSessionID()
		if candidate != effectiveOldKey.SessionID && candidate != oldKey.SessionID {
			newSessionID = candidate
			break
		}
	}
	newKey := (api.SessionKey{
		AgentID:   effectiveOldKey.AgentID,
		UserID:    conv.UserID(),
		SessionID: newSessionID,
	}).Normalize()
	s.activeSessions[conv] = newKey.SessionID
	// 暂留旧键直至 onRotate 成功，确保过渡期 newKey 已可投递且失败可回滚。
	s.deliveryRoutes[newKey] = route
	s.mu.Unlock()

	var migrated int
	if onRotate != nil {
		var err error
		migrated, err = onRotate(effectiveOldKey, newKey)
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
		if k == effectiveOldKey || k == oldKey || r.Conversation == conv {
			removed[k] = r
			delete(s.deliveryRoutes, k)
		}
	}
	s.mu.Unlock()

	if err := s.PersistConversation(conv); err != nil {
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
			if _, revErr := onRotate(newKey, effectiveOldKey); revErr != nil {
				logx.Adapter().Warnf("im session rotate rollback schedules failed: channel=%s peer=%s err=%v",
					conv.ChannelID, conv.PeerID, revErr)
			}
		}
		return api.SessionKey{}, 0, err
	}

	return newKey, migrated, nil
}

// PersistConversation 将指定会话窗口当前的活跃 SessionKey 单行写入 SessionStore。
func (s *replyBindingStore) PersistConversation(conv ConversationKey) error {
	if s == nil || s.store == nil {
		return nil
	}
	conv = conv.Normalize()
	if !conv.Valid() {
		return nil
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	sessionID := s.activeSessions[conv]
	var rec SessionRecord
	found := false
	if sessionID != "" {
		for k, r := range s.deliveryRoutes {
			if k.SessionID == sessionID && r.Conversation == conv {
				rec = SessionRecord{
					ChannelID: conv.ChannelID,
					ChatType:  conv.ChatType,
					PeerID:    conv.PeerID,
					AgentID:   k.AgentID,
					UserID:    k.UserID,
					SessionID: k.SessionID,
					UpdatedAt: r.UpdatedAt,
				}
				found = true
				break
			}
		}
	}
	s.mu.Unlock()

	if !found {
		return nil
	}
	return s.store.UpsertSession(rec)
}
