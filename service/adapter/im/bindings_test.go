package im

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/layout"
)

func TestReplyBindingsPersistenceAndProactiveDeliveryAfterRestart(t *testing.T) {
	inboxDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)

	// 1. 第一代运行期：收到入站消息后建立并持久化会话（不含 ReplyToMsgID）。
	port1 := &fakePort{submitted: make(chan string, 4)}
	ch1 := newFakeChannel("qq:102000099", api.IMPlatformQQ)
	mgr1, err := NewManager(ManagerOptions{
		Port: port1,
		Bindings: []Binding{
			{Channel: ch1, AgentID: "main", AllowUsers: []string{"u1"}},
		},
		DBPath:   dbPath,
		InboxDir: inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- mgr1.Run(ctx1) }()

	ch1.push(InboundMessage{
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeC2C,
		PeerID:    "peer-u1",
		SenderID:  "u1",
		MessageID: "msg-yesterday",
		Text:      "remind me tomorrow",
	})
	<-port1.submitted
	firstKey := port1.lastKey()
	if !strings.HasPrefix(firstKey.SessionID, "qq:102000099:c2c:peer-u1:") || len(firstKey.SessionID) <= len("qq:102000099:c2c:peer-u1:") {
		t.Fatalf("generated SessionID = %q, want prefix qq:102000099:c2c:peer-u1:<short-uuid>", firstKey.SessionID)
	}
	if firstKey.UserID != "qq:102000099:c2c:peer-u1" || firstKey.AgentID != "main" {
		t.Fatalf("unexpected firstKey = %+v", firstKey)
	}

	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("mgr1 exit: %v", err)
	}
	_ = mgr1.Close()

	// 向 im.db 额外写入一条已删除渠道的脏条目和一条 Agent 不匹配的条目，验证重启恢复会安全过滤。
	seedStore, err := OpenStore(StoreOptions{DBPath: dbPath})
	if err != nil {
		t.Fatalf("OpenStore seed: %v", err)
	}
	if err := seedStore.UpsertSession(SessionRecord{
		AgentID:   "main",
		UserID:    "qq:deleted:c2c:u2",
		SessionID: "qq:deleted:c2c:u2:old",
		ChannelID: "qq:deleted",
		ChatType:  ChatTypeC2C,
		PeerID:    "u2",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := seedStore.UpsertSession(SessionRecord{
		AgentID:   "ops",
		UserID:    "qq:102000099:c2c:u3",
		SessionID: "qq:102000099:c2c:u3:old",
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeC2C,
		PeerID:    "u3",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = seedStore.Close()

	// 2. 第二代重启后：未收到任何新入站消息，直接触发出站推送与兜底回复。
	port2 := &fakePort{submitted: make(chan string, 4)}
	ch2 := newFakeChannel("qq:102000099", api.IMPlatformQQ)
	mgr2, err := NewManager(ManagerOptions{
		Port: port2,
		Bindings: []Binding{
			{Channel: ch2, AgentID: "main", AllowUsers: []string{"u1"}},
		},
		DBPath:   dbPath,
		InboxDir: inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	defer func() { _ = mgr2.Close() }()

	restoredKey := firstKey
	staleKey := api.SessionKey{
		AgentID:   "main",
		UserID:    "qq:deleted:c2c:u2",
		SessionID: "qq:deleted:c2c:u2:old",
	}

	gotRestored, hasRestored := mgr2.replyBindings.LookupDelivery(restoredKey)
	_, hasDeleted := mgr2.replyBindings.LookupDelivery(staleKey)
	if !hasRestored || gotRestored.ReplyToMsgID != "" || gotRestored.Conversation.PeerID != "peer-u1" {
		t.Fatalf("restored binding = (%+v, %v), want ReplyToMsgID empty", gotRestored, hasRestored)
	}
	if hasDeleted {
		t.Fatal("stale binding for removed channel must not be restored")
	}
	if !mgr2.CanDeliver(restoredKey) {
		t.Fatalf("CanDeliver(%+v) = false, want true", restoredKey)
	}
	if mgr2.CanDeliver(staleKey) {
		t.Fatalf("CanDeliver(%+v) = true, want false", staleKey)
	}
	if mgr2.CanDeliver(api.SessionKey{AgentID: "main", UserID: "tui", SessionID: "s1"}) {
		t.Fatal("CanDeliver(unmatched tui key) = true, want false")
	}

	// 2a. 主动 send_message (EventOutbound) 命中恢复的绑定，主动发送且不携带过期 ReplyToMsgID。
	res, err := mgr2.Deliver(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: restoredKey,
		RequestID:  "sched-req-1",
		Outbound:   &api.OutboundMessage{Text: "morning reminder"},
	})
	if err != nil || !res.Handled || res.ChannelID != "qq:102000099" {
		t.Fatalf("proactive Deliver = (%+v, %v)", res, err)
	}
	out1 := waitMsg(t, ch2)
	if out1.Text != "morning reminder" || out1.PeerID != "peer-u1" || out1.ReplyToMsgID != "" {
		t.Fatalf("proactive outbound message = %+v", out1)
	}

	// 2b. 主动轮次走常规助手文本兜底 (EventRecord + EventTurnFinish) 也能命中恢复的绑定并主动发出。
	mgr2.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: restoredKey,
		RequestID:  "sched-req-2",
		Record: &api.Record{
			Type: api.RecMessage,
			Msg:  &api.Message{Role: "assistant", Content: "scheduled summary"},
		},
	})
	mgr2.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventTurnFinish,
		SessionKey: restoredKey,
		RequestID:  "sched-req-2",
		TurnFinish: &api.TurnFinish{},
	})
	out2 := waitMsg(t, ch2)
	if out2.Text != "scheduled summary" || out2.PeerID != "peer-u1" || out2.ReplyToMsgID != "" {
		t.Fatalf("proactive fallback message = %+v", out2)
	}
}

func TestLegacyBindingReuseAndNewSessionRotation(t *testing.T) {
	inboxDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)

	// 预置无随机后缀但符合强不变量 UserID 的会话记录，验证重启复用与 /new 旋转。
	store, err := OpenStore(StoreOptions{DBPath: dbPath})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	legacyNew := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	if err := store.UpsertSession(SessionRecord{
		AgentID:   "main",
		UserID:    "qq:102000099:c2c:peer-u1",
		SessionID: "qq:102000099:c2c:peer-u1",
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeC2C,
		PeerID:    "peer-u1",
		UpdatedAt: legacyNew,
	}); err != nil {
		t.Fatal(err)
	}

	var (
		rotMu     sync.Mutex
		rotCalls  [][2]api.SessionKey
		rotCount  = 2
		rotErr    error
		isRunning bool
		runningMu sync.Mutex
	)
	port := &fakePort{
		submitted: make(chan string, 8),
		runningFn: func(api.SessionKey) bool {
			runningMu.Lock()
			defer runningMu.Unlock()
			return isRunning
		},
	}
	ch := newFakeChannel("qq:102000099", api.IMPlatformQQ)
	mgr, err := NewManager(ManagerOptions{
		Port:         port,
		Bindings:     []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"peer-u1"}}},
		SessionStore: store,
		InboxDir:     inboxDir,
		OnSessionRotate: func(oldKey, newKey api.SessionKey) (int, error) {
			rotMu.Lock()
			defer rotMu.Unlock()
			if rotErr != nil {
				return 0, rotErr
			}
			rotCalls = append(rotCalls, [2]api.SessionKey{oldKey, newKey})
			return rotCount, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 1. 复用了已落库的 SessionID（不带随机后缀）。
	ch.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m1", Text: "hello"})
	<-port.submitted
	legacyKey := api.SessionKey{AgentID: "main", UserID: "qq:102000099:c2c:peer-u1", SessionID: "qq:102000099:c2c:peer-u1"}
	if got := port.lastKey(); got != legacyKey {
		t.Fatalf("legacy session key = %+v, want %+v", got, legacyKey)
	}

	// 2. /new 带多余参数：返回用法提示且不切换。
	ch.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m-usage", Text: "/new extra"})
	if reply := waitMsg(t, ch); !strings.Contains(reply.Text, "用法: /new") {
		t.Fatalf("/new extra reply = %q, want usage hint", reply.Text)
	}

	// 3. 运行中发 /new：提示先 /stop，不旋转会话也不调用 OnSessionRotate。
	runningMu.Lock()
	isRunning = true
	runningMu.Unlock()
	ch.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m-busy", Text: "/new"})
	if reply := waitMsg(t, ch); !strings.Contains(reply.Text, "/stop") {
		t.Fatalf("busy /new reply = %q, want /stop hint", reply.Text)
	}
	rotMu.Lock()
	if len(rotCalls) != 0 {
		t.Fatalf("busy /new must not call OnSessionRotate, got %d calls", len(rotCalls))
	}
	rotMu.Unlock()
	if !mgr.CanDeliver(legacyKey) {
		t.Fatal("busy /new must preserve legacyKey binding")
	}

	// 4. 空闲但 OnSessionRotate 报错：回滚并保留 legacyKey。
	runningMu.Lock()
	isRunning = false
	runningMu.Unlock()
	rotMu.Lock()
	rotErr = errors.New("disk full")
	rotMu.Unlock()
	ch.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m-fail", Text: "/new"})
	if reply := waitMsg(t, ch); !strings.Contains(reply.Text, "开启新会话失败") || !strings.Contains(reply.Text, "disk full") {
		t.Fatalf("failed /new reply = %q", reply.Text)
	}
	if !mgr.CanDeliver(legacyKey) {
		t.Fatal("failed /new must roll back and preserve legacyKey")
	}
	ch.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m-after-fail", Text: "still old"})
	<-port.submitted
	if got := port.lastKey(); got != legacyKey {
		t.Fatalf("after failed /new key = %+v, want %+v", got, legacyKey)
	}

	// 5. 空闲成功执行 /new：切换 SessionID，保留 UserID，摘除旧绑定，迁移计划任务并回复数量。
	rotMu.Lock()
	rotErr = nil
	rotMu.Unlock()
	ch.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m-new", Text: "/new"})
	newReply := waitMsg(t, ch)
	if !strings.Contains(newReply.Text, "已开启新会话") || !strings.Contains(newReply.Text, "2 个计划任务") {
		t.Fatalf("/new reply = %q", newReply.Text)
	}
	rotMu.Lock()
	if len(rotCalls) != 1 {
		t.Fatalf("rotCalls = %d, want 1", len(rotCalls))
	}
	gotOld, gotNew := rotCalls[0][0], rotCalls[0][1]
	rotMu.Unlock()
	if gotOld != legacyKey {
		t.Fatalf("rotate oldKey = %+v, want %+v", gotOld, legacyKey)
	}
	if gotNew.AgentID != legacyKey.AgentID || gotNew.UserID != legacyKey.UserID || gotNew.SessionID == legacyKey.SessionID {
		t.Fatalf("rotate newKey = %+v, want same agent/user and new sessionID", gotNew)
	}
	if !strings.HasPrefix(gotNew.SessionID, "qq:102000099:c2c:peer-u1:") {
		t.Fatalf("rotated SessionID = %q, want prefix qq:102000099:c2c:peer-u1:", gotNew.SessionID)
	}
	if mgr.CanDeliver(legacyKey) {
		t.Fatal("old legacyKey must be removed from deliveryRoutes after /new")
	}
	if !mgr.CanDeliver(gotNew) {
		t.Fatalf("newKey %+v must be deliverable after /new", gotNew)
	}

	ch.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m-next", Text: "fresh start"})
	<-port.submitted
	if got := port.lastKey(); got != gotNew {
		t.Fatalf("message after /new used key %+v, want %+v", got, gotNew)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("mgr exit: %v", err)
	}

	// 6. 检查 SQLite 仅保留新会话，且重启后直接恢复到新 SessionID。
	rows, err := store.ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SessionID != gotNew.SessionID {
		t.Fatalf("persisted sessions after /new = %+v, want single entry %q", rows, gotNew.SessionID)
	}

	portRestart := &fakePort{submitted: make(chan string, 4)}
	chRestart := newFakeChannel("qq:102000099", api.IMPlatformQQ)
	mgrRestart, err := NewManager(ManagerOptions{
		Port:         portRestart,
		Bindings:     []Binding{{Channel: chRestart, AgentID: "main", AllowUsers: []string{"peer-u1"}}},
		SessionStore: store,
		InboxDir:     inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager restart: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- mgrRestart.Run(ctx2) }()
	chRestart.push(InboundMessage{ChannelID: "qq:102000099", PeerID: "peer-u1", SenderID: "peer-u1", MessageID: "m-after-restart", Text: "hi"})
	<-portRestart.submitted
	if got := portRestart.lastKey(); got != gotNew {
		t.Fatalf("key after restart = %+v, want %+v", got, gotNew)
	}
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("mgrRestart exit: %v", err)
	}
}

func TestGroupChatSharedSessionAndInvalidUserIDSkip(t *testing.T) {
	inboxDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)

	// 预置不满足 UserID 强不变量的脏记录（缺少 :c2c:），验证加载时静默跳过。
	store, err := OpenStore(StoreOptions{DBPath: dbPath})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.UpsertSession(SessionRecord{
		AgentID:   "main",
		UserID:    "qq:102000099:peer-legacy",
		SessionID: "qq:102000099:peer-legacy:old",
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeC2C,
		PeerID:    "peer-legacy",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	var rotCalls [][2]api.SessionKey
	var rotMu sync.Mutex
	port := &fakePort{submitted: make(chan string, 8)}
	ch := newFakeGroupChannel("qq:102000099", api.IMPlatformQQ)
	mgr, err := NewManager(ManagerOptions{
		Port:         port,
		Bindings:     []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"*"}}},
		SessionStore: store,
		InboxDir:     inboxDir,
		OnSessionRotate: func(oldKey, newKey api.SessionKey) (int, error) {
			rotMu.Lock()
			rotCalls = append(rotCalls, [2]api.SessionKey{oldKey, newKey})
			rotMu.Unlock()
			return 1, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// 不合法 UserID 条目不得被加载。
	legacyV1Key := api.SessionKey{AgentID: "main", UserID: "qq:102000099:peer-legacy", SessionID: "qq:102000099:peer-legacy:old"}
	if mgr.CanDeliver(legacyV1Key) {
		t.Fatal("invalid binding missing :c2c: must be skipped on load")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 1. 同一群聊两位成员发消息：共享完全一致的 SessionKey，且 prompt 带发送者标签。
	ch.push(InboundMessage{
		ChannelID:  "qq:102000099",
		ChatType:   ChatTypeGroup,
		PeerID:     "grp-1",
		SenderID:   "alice",
		SenderName: "Alice",
		MessageID:  "g-m1",
		Text:       "hi team",
	})
	p1 := <-port.submitted
	aliceKey := port.lastKey()
	if aliceKey.UserID != "qq:102000099:group:grp-1" || !strings.HasPrefix(aliceKey.SessionID, "qq:102000099:group:grp-1:") {
		t.Fatalf("unexpected group aliceKey = %+v", aliceKey)
	}
	if !strings.Contains(p1, "from: Alice(alice)] hi team") {
		t.Fatalf("group prompt missing sender label: %q", p1)
	}

	ch.push(InboundMessage{
		ChannelID:  "qq:102000099",
		ChatType:   ChatTypeGroup,
		PeerID:     "grp-1",
		SenderID:   "bob",
		SenderName: "Bob",
		MessageID:  "g-m2",
		Text:       "follow up",
	})
	p2 := <-port.submitted
	bobKey := port.lastKey()
	if bobKey != aliceKey {
		t.Fatalf("group members must share exact SessionKey: alice=%+v bob=%+v", aliceKey, bobKey)
	}
	if !strings.Contains(p2, "from: Bob(bob)] follow up") {
		t.Fatalf("group prompt missing bob label: %q", p2)
	}

	// 2. 群内 /new 旋转共享会话并触发一次 OnSessionRotate（回执经 SendGroup 发送）。
	ch.push(InboundMessage{
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeGroup,
		PeerID:    "grp-1",
		SenderID:  "alice",
		MessageID: "g-new",
		Text:      "/new",
	})
	if reply := waitGroupMsg(t, ch); !strings.Contains(reply.Text, "已开启新会话") {
		t.Fatalf("group /new reply = %q", reply.Text)
	}
	rotMu.Lock()
	if len(rotCalls) != 1 || rotCalls[0][0] != aliceKey {
		t.Fatalf("unexpected group rotCalls = %+v", rotCalls)
	}
	rotatedGroupKey := rotCalls[0][1]
	rotMu.Unlock()
	if rotatedGroupKey.UserID != "qq:102000099:group:grp-1" || rotatedGroupKey.SessionID == aliceKey.SessionID {
		t.Fatalf("unexpected rotatedGroupKey = %+v", rotatedGroupKey)
	}

	// 3. legacy peer 新消息创建全新的单聊会话。
	ch.push(InboundMessage{
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeC2C,
		PeerID:    "peer-legacy",
		SenderID:  "peer-legacy",
		MessageID: "c-m1",
		Text:      "fresh c2c",
	})
	pLegacy := <-port.submitted
	freshLegacyKey := port.lastKey()
	if freshLegacyKey.UserID != "qq:102000099:c2c:peer-legacy" || !strings.HasPrefix(freshLegacyKey.SessionID, "qq:102000099:c2c:peer-legacy:") {
		t.Fatalf("freshLegacyKey = %+v, want qq:102000099:c2c:peer-legacy:<id>", freshLegacyKey)
	}
	if strings.Contains(pLegacy, "from:") {
		t.Fatalf("c2c prompt must not contain group sender tag: %q", pLegacy)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("mgr exit: %v", err)
	}

	// 4. 重启后群聊仅恢复一条共享路由（对应 rotatedGroupKey）。
	port2 := &fakePort{submitted: make(chan string, 4)}
	ch2 := newFakeGroupChannel("qq:102000099", api.IMPlatformQQ)
	mgr2, err := NewManager(ManagerOptions{
		Port:         port2,
		Bindings:     []Binding{{Channel: ch2, AgentID: "main", AllowUsers: []string{"*"}}},
		SessionStore: store,
		InboxDir:     inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager restart: %v", err)
	}
	if !mgr2.CanDeliver(rotatedGroupKey) || mgr2.CanDeliver(aliceKey) {
		t.Fatalf("after restart: rotated=%v old=%v", mgr2.CanDeliver(rotatedGroupKey), mgr2.CanDeliver(aliceKey))
	}
}

type failingSessionStore struct {
	mu       sync.Mutex
	failLeft int
	saved    map[string]SessionRecord
}

func (s *failingSessionStore) ListSessions() ([]SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SessionRecord, 0, len(s.saved))
	for _, r := range s.saved {
		out = append(out, r)
	}
	return out, nil
}

func (s *failingSessionStore) UpsertSession(rec SessionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failLeft > 0 {
		s.failLeft--
		return errors.New("simulated persist failure")
	}
	if s.saved == nil {
		s.saved = make(map[string]SessionRecord)
	}
	key := rec.ChannelID + ":" + rec.ChatType + ":" + rec.PeerID
	s.saved[key] = rec
	return nil
}

func TestReplyBindingStoreConcurrentRotate(t *testing.T) {
	ss := &failingSessionStore{}
	bs := newReplyBindingStore(ss)
	conv := ConversationKey{ChannelID: "qq:100", ChatType: ChatTypeC2C, PeerID: "u1"}
	initialKey, initialRoute, _ := bs.ResolveOrCreate("main", conv, "m0", time.Now().UTC())
	if err := bs.PersistConversation(conv); err != nil {
		t.Fatalf("initial PersistConversation: %v", err)
	}

	var (
		schedMu sync.Mutex
		sched   = initialKey
	)
	onRotate := func(oldKey, newKey api.SessionKey) (int, error) {
		time.Sleep(10 * time.Millisecond)
		schedMu.Lock()
		defer schedMu.Unlock()
		if sched != oldKey {
			t.Errorf("onRotate chain broken: schedule at %+v, got oldKey %+v", sched, oldKey)
			return 0, nil
		}
		sched = newKey
		return 1, nil
	}

	const n = 4
	ss.mu.Lock()
	ss.failLeft = 1
	ss.mu.Unlock()

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := bs.Rotate(initialKey, initialRoute, onRotate)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	okCount, failCount := 0, 0
	for err := range errs {
		if err != nil {
			failCount++
		} else {
			okCount++
		}
	}
	if okCount != n-1 || failCount != 1 {
		t.Fatalf("concurrent Rotate results: ok=%d fail=%d, want %d/%d", okCount, failCount, n-1, 1)
	}

	bs.mu.Lock()
	activeID := bs.activeSessions[conv]
	routesCount := len(bs.deliveryRoutes)
	_, hasActiveRoute := bs.deliveryRoutes[sched]
	bs.mu.Unlock()

	if routesCount != 1 || !hasActiveRoute || sched.SessionID != activeID {
		t.Fatalf("post-rotate invariant broken: routes=%d hasActive=%v sched=%+v activeID=%q",
			routesCount, hasActiveRoute, sched, activeID)
	}
	recs, _ := ss.ListSessions()
	if len(recs) != 1 || recs[0].SessionID != activeID {
		t.Fatalf("persisted session = %+v, want SessionID=%q", recs, activeID)
	}
}

func TestReplyBindingStoreC2CPeers(t *testing.T) {
	var nilStore *replyBindingStore
	if got := nilStore.C2CPeers("qq:100"); got != nil {
		t.Fatalf("nil store C2CPeers = %v, want nil", got)
	}

	bs := newReplyBindingStore(nil)
	if got := bs.C2CPeers("   "); got != nil {
		t.Fatalf("empty channelID C2CPeers = %v, want nil", got)
	}

	now := time.Now().UTC()
	bs.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:100", ChatType: ChatTypeC2C, PeerID: "u-b"}, "m1", now)
	bs.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:100", ChatType: ChatTypeC2C, PeerID: "u-a"}, "m2", now)
	bs.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:100", ChatType: ChatTypeC2C, PeerID: "u-a"}, "m3", now)
	bs.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:100", ChatType: ChatTypeGroup, PeerID: "grp-1"}, "m4", now)
	bs.ResolveOrCreate("ops", ConversationKey{ChannelID: "qq:200", ChatType: ChatTypeC2C, PeerID: "u-other"}, "m5", now)

	got := bs.C2CPeers(" qq:100 ")
	want := []string{"u-a", "u-b"}
	if !slices.Equal(got, want) {
		t.Fatalf("C2CPeers(qq:100) = %v, want %v", got, want)
	}
	if empty := bs.C2CPeers("qq:missing"); len(empty) != 0 {
		t.Fatalf("C2CPeers(qq:missing) = %v, want empty", empty)
	}
}
