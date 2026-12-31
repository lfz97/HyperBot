package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/layout"
)

type sseResponseWriter struct {
	header      http.Header
	status      int
	pw          *io.PipeWriter
	headerOnce  sync.Once
	headerReady chan struct{}
}

func newSSEResponseWriter(pw *io.PipeWriter) *sseResponseWriter {
	return &sseResponseWriter{
		header:      make(http.Header),
		status:      http.StatusOK,
		pw:          pw,
		headerReady: make(chan struct{}),
	}
}

func (w *sseResponseWriter) Header() http.Header { return w.header }

func (w *sseResponseWriter) WriteHeader(code int) {
	w.headerOnce.Do(func() {
		w.status = code
		close(w.headerReady)
	})
}

func (w *sseResponseWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(p)
}

func (w *sseResponseWriter) Flush() {
	w.WriteHeader(http.StatusOK)
}

type handlerRoundTripper struct {
	handler http.Handler
}

func (rt *handlerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/v1/events" {
		pr, pw := io.Pipe()
		w := newSSEResponseWriter(pw)
		go func() {
			defer pw.Close()
			rt.handler.ServeHTTP(w, r)
		}()
		go func() {
			<-r.Context().Done()
			_ = pr.Close()
			_ = pw.Close()
		}()
		select {
		case <-w.headerReady:
			return &http.Response{
				StatusCode: w.status,
				Status:     http.StatusText(w.status),
				Header:     w.header.Clone(),
				Body:       pr,
				Request:    r,
			}, nil
		case <-r.Context().Done():
			_ = pr.Close()
			return nil, r.Context().Err()
		}
	}

	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

func newInMemoryHTTPClient(h http.Handler) *http.Client {
	return &http.Client{Transport: &handlerRoundTripper{handler: h}}
}

type fakeStreamSub struct {
	ch     chan api.GatewayEvent
	userID string
}

type fakeBackend struct {
	mu           sync.Mutex
	bootstrap    api.BootstrapState
	startup      map[string]api.StartupInfo
	skills       []api.SkillItem
	models       []api.ModelPreset
	modelFields  map[string]map[string]string
	imTypes      []api.IMTypeSpec
	imChannels   []api.IMChannelSummary
	imFields     map[string]map[string]string
	imRoutes     []api.IMRoute
	resumeItems  []api.ResumeItem
	globalNotice api.Notice
	rooms        map[api.SessionKey]*fakeRoom
	seq          uint64
	streams      map[uint64]*fakeStreamSub
	nextStreamID uint64
	goalErr      error
}

type fakeRoom struct {
	records  []api.Record
	running  bool
	notice   api.Notice
	todos    []api.TodoItem
	queued   []string
	deferred int
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		bootstrap: api.BootstrapState{
			Ready:     true,
			HasModels: true,
			Agents:    []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: "gpt-test"}},
		},
		startup: map[string]api.StartupInfo{
			"main": {Agent: "main", Model: "gpt-test", ContextWindow: 128000, CWD: "/ws"},
		},
		skills:      []api.SkillItem{{Cmd: "review", Desc: "Code review"}},
		models:      []api.ModelPreset{{Preset: "default", Model: "gpt-test", Current: true}},
		modelFields: map[string]map[string]string{"default": {api.ModelFieldModel: "gpt-test"}},
		imTypes:     []api.IMTypeSpec{{Type: api.IMPlatformQQ, DisplayName: "QQ Bot"}},
		imChannels:  []api.IMChannelSummary{{Name: "qq-main", Type: api.IMPlatformQQ, Enabled: true, BoundAgent: "main", Current: true}},
		imFields:    map[string]map[string]string{"qq-main": {api.IMFieldType: api.IMPlatformQQ, api.IMFieldAppID: "1001"}},
		resumeItems: []api.ResumeItem{{ID: "old-1", Title: "Previous chat", UpdatedAt: "12-21 10:00"}},
		rooms:       make(map[api.SessionKey]*fakeRoom),
		streams:     make(map[uint64]*fakeStreamSub),
	}
}

func (b *fakeBackend) publishLocked(ev api.GatewayEvent) {
	b.seq++
	ev.Seq = b.seq
	evUser := strings.TrimSpace(ev.SessionKey.UserID)
	for _, sub := range b.streams {
		if sub.userID != "" && evUser != "" && evUser != sub.userID {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
		}
	}
}

func (b *fakeBackend) roomLocked(key api.SessionKey) *fakeRoom {
	key = key.Normalize()
	r := b.rooms[key]
	if r == nil {
		r = &fakeRoom{}
		b.rooms[key] = r
	}
	return r
}

func (b *fakeBackend) SubscribeStream(userID string, buf int) (<-chan api.GatewayEvent, func()) {
	if buf <= 0 {
		buf = 64
	}
	ch := make(chan api.GatewayEvent, buf)
	b.mu.Lock()
	b.nextStreamID++
	id := b.nextStreamID
	b.streams[id] = &fakeStreamSub{
		ch:     ch,
		userID: strings.TrimSpace(userID),
	}
	b.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.mu.Lock()
			if sub, ok := b.streams[id]; ok {
				delete(b.streams, id)
				close(sub.ch)
			}
			b.mu.Unlock()
		})
	}
}

func (b *fakeBackend) SessionSnapshot(key api.SessionKey) api.SessionSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.rooms[key.Normalize()]
	if r == nil {
		return api.SessionSnapshot{Seq: b.seq, Notice: b.globalNotice, GlobalNotice: b.globalNotice}
	}
	n := r.notice
	if b.globalNotice.SetAt.After(n.SetAt) {
		n = b.globalNotice
	}
	return api.SessionSnapshot{
		Seq:          b.seq,
		Records:      append([]api.Record(nil), r.records...),
		RunState:     api.RunState{Running: r.running},
		Notice:       n,
		GlobalNotice: b.globalNotice,
		Todos:        append([]api.TodoItem(nil), r.todos...),
		Queued:       append([]string(nil), r.queued...),
	}
}

func (b *fakeBackend) Bootstrap() api.BootstrapState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bootstrap
}

func (b *fakeBackend) Records(key api.SessionKey) []api.Record {
	return b.SessionSnapshot(key).Records
}

func (b *fakeBackend) RunState(key api.SessionKey) api.RunState {
	return b.SessionSnapshot(key).RunState
}

func (b *fakeBackend) Notice(key api.SessionKey) api.Notice {
	return b.SessionSnapshot(key).Notice
}

func (b *fakeBackend) StartupInfo(agentID, sessionID string) (api.StartupInfo, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	info, ok := b.startup[agentID]
	if ok {
		info.Session = sessionID
	}
	return info, ok
}

func (b *fakeBackend) SkillItems(string) []api.SkillItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]api.SkillItem(nil), b.skills...)
}

func (b *fakeBackend) Todo(key api.SessionKey) []api.TodoItem {
	return b.SessionSnapshot(key).Todos
}

func (b *fakeBackend) Queued(key api.SessionKey) []string {
	return b.SessionSnapshot(key).Queued
}

func (b *fakeBackend) DeferredCount(key api.SessionKey) int {
	return b.SessionSnapshot(key).Deferred
}

func (b *fakeBackend) RoomStatus(key api.SessionKey) api.RoomBufferStatus {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	st := api.RoomBufferStatus{
		SessionKey:  key,
		Running:     r.running,
		Queued:      append([]string(nil), r.queued...),
		QueuedMax:   3,
		WorkerMax:   16,
		DeferredMax: 16,
	}
	if r.deferred > 0 {
		st.Deferred = make([]string, r.deferred)
		for i := range st.Deferred {
			st.Deferred[i] = "sched-job"
		}
	}
	return st
}

func (b *fakeBackend) SubmitInput(key api.SessionKey, line string) bool {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	if r.running {
		r.queued = append(r.queued, line)
		b.publishLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RoomState:  &api.RoomState{Running: true, Queued: append([]string(nil), r.queued...)},
		})
		return true
	}
	r.running = true
	rec := api.Record{Type: api.RecUser, Text: line}
	r.records = append(r.records, rec)
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: key,
		Record:     &rec,
	})
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RoomState:  &api.RoomState{Running: true},
	})
	return true
}

func (b *fakeBackend) emitAssistantAndFinish(key api.SessionKey, text string) {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	rec := api.Record{Type: api.RecMessage, Msg: &api.Message{Role: "assistant", Content: text}}
	r.records = append(r.records, rec)
	r.running = false
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: key,
		Record:     &rec,
	})
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RoomState:  &api.RoomState{Running: false, Queued: append([]string(nil), r.queued...)},
	})
}

func (b *fakeBackend) PopLastQueued(key api.SessionKey) (string, bool) {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	if len(r.queued) == 0 {
		return "", false
	}
	last := r.queued[len(r.queued)-1]
	r.queued = r.queued[:len(r.queued)-1]
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RoomState:  &api.RoomState{Running: r.running, Queued: append([]string(nil), r.queued...)},
	})
	return last, true
}

func (b *fakeBackend) DrainQueued(key api.SessionKey) []string {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	out := append([]string(nil), r.queued...)
	r.queued = nil
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: key,
		RoomState:  &api.RoomState{Running: r.running},
	})
	return out
}

func (b *fakeBackend) InterruptAndDrainQueued(key api.SessionKey) ([]string, bool) {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	recalled := append([]string(nil), r.queued...)
	r.queued = nil
	wasRunning := r.running
	r.running = false
	r.notice = api.Notice{Kind: api.NoticeCancelled, SetAt: time.Now()}
	n := r.notice
	b.publishLocked(api.GatewayEvent{Type: api.EventNotice, SessionKey: key, Notice: &n})
	b.publishLocked(api.GatewayEvent{Type: api.EventRoomState, SessionKey: key, RoomState: &api.RoomState{Running: false}})
	return recalled, wasRunning
}

func (b *fakeBackend) NewSession(key api.SessionKey) bool {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	r.records = []api.Record{{Type: api.RecSlash, Cmd: "new"}}
	r.queued = nil
	r.notice = api.Notice{Kind: api.NoticeNewConversation, SetAt: time.Now()}
	n := r.notice
	b.publishLocked(api.GatewayEvent{Type: api.EventRoomState, SessionKey: key, RoomState: &api.RoomState{Reset: true}})
	b.publishLocked(api.GatewayEvent{Type: api.EventNotice, SessionKey: key, Notice: &n})
	return true
}

func (b *fakeBackend) ClearRecords(key api.SessionKey) bool {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	r.records = nil
	r.notice = api.Notice{Kind: api.NoticeCleared, SetAt: time.Now()}
	n := r.notice
	b.publishLocked(api.GatewayEvent{Type: api.EventRoomState, SessionKey: key, RoomState: &api.RoomState{Reset: true}})
	b.publishLocked(api.GatewayEvent{Type: api.EventNotice, SessionKey: key, Notice: &n})
	return true
}

func (b *fakeBackend) ListResumeItems(key api.SessionKey, all bool) []api.ResumeItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !all && len(b.resumeItems) == 0 {
		r := b.roomLocked(key)
		r.notice = api.Notice{Kind: api.NoticeWarning, Code: api.NoticeCodeResumeEmpty, SetAt: time.Now()}
		return nil
	}
	return append([]api.ResumeItem(nil), b.resumeItems...)
}

func (b *fakeBackend) CheckoutSession(key api.SessionKey) error {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	r.records = []api.Record{{Type: api.RecUser, Text: "restored from history"}}
	r.todos = []api.TodoItem{{Content: "restored todo", Status: api.TodoPending}}
	r.notice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeResumed, SetAt: time.Now()}
	b.publishLocked(api.GatewayEvent{Type: api.EventRoomState, SessionKey: key, RoomState: &api.RoomState{Reset: true}})
	return nil
}

func (b *fakeBackend) StartGoal(_ api.SessionKey, objective string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.goalErr != nil {
		return b.goalErr
	}
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeGoalStarted, Params: map[string]string{"obj": objective}, SetAt: time.Now()}
	return nil
}

func (b *fakeBackend) Models(string) []api.ModelPreset {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]api.ModelPreset(nil), b.models...)
}

func (b *fakeBackend) ModelPresetFields(preset string) (map[string]string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f, ok := b.modelFields[preset]
	return f, ok
}

func (b *fakeBackend) SwitchModel(_, preset string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeModelSwitched, Params: map[string]string{"preset": preset}, SetAt: time.Now()}
	return nil
}

func (b *fakeBackend) SaveModelPreset(_, preset string, fields map[string]string, _ bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.modelFields[preset] = fields
	return nil
}

func (b *fakeBackend) DeleteModelPreset(preset string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.modelFields[preset]; !ok {
		return fmt.Errorf("model preset %q not found", preset)
	}
	delete(b.modelFields, preset)
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeModelDeleted, Params: map[string]string{"preset": preset}, SetAt: time.Now()}
	return nil
}

func (b *fakeBackend) IMTypes() []api.IMTypeSpec {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]api.IMTypeSpec(nil), b.imTypes...)
}

func (b *fakeBackend) IMChannels(string) []api.IMChannelSummary {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]api.IMChannelSummary(nil), b.imChannels...)
}

func (b *fakeBackend) IMChannelFields(name string) (map[string]string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f, ok := b.imFields[name]
	return f, ok
}

func (b *fakeBackend) BindIMChannel(agentID, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeIMBound, Params: map[string]string{api.NoticeParamAgentID: agentID, "name": name}, SetAt: time.Now()}
	return nil
}

func (b *fakeBackend) UnbindIMChannel(agentID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeIMUnbound, Params: map[string]string{api.NoticeParamAgentID: agentID}, SetAt: time.Now()}
	return nil
}

func (b *fakeBackend) SaveIMChannel(_, name string, fields map[string]string, _ bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.imFields[name] = fields
	return nil
}

func (b *fakeBackend) DeleteIMChannel(name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.imFields, name)
	return nil
}

func (b *fakeBackend) IMRoutes() []api.IMRoute {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]api.IMRoute(nil), b.imRoutes...)
}

func (b *fakeBackend) SaveIMRoute(route api.IMRoute) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, existing := range b.imRoutes {
		if existing.Channel == route.Channel && existing.ChatType == route.ChatType && existing.PeerID == route.PeerID {
			b.imRoutes[i] = route
			return nil
		}
	}
	b.imRoutes = append(b.imRoutes, route)
	return nil
}

func (b *fakeBackend) DeleteIMRoute(channel, chatType, peerID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, existing := range b.imRoutes {
		if existing.Channel == channel && existing.ChatType == chatType && existing.PeerID == peerID {
			b.imRoutes = append(b.imRoutes[:i], b.imRoutes[i+1:]...)
			return nil
		}
	}
	return nil
}

func (b *fakeBackend) Reload(agentID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeAgentReloaded, Params: map[string]string{api.NoticeParamAgentID: agentID}, SetAt: time.Now()}
	b.publishLocked(api.GatewayEvent{Type: api.EventCatalog})
	return nil
}

func (b *fakeBackend) CreateAgent(name string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bootstrap.Agents = append(b.bootstrap.Agents, api.AgentSummary{ID: "worker-x", Name: name, Model: "gpt-test"})
	b.publishLocked(api.GatewayEvent{Type: api.EventCatalog})
	return "worker-x", nil
}

func (b *fakeBackend) DeleteAgent(agentID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.bootstrap.Agents) <= 1 {
		return fmt.Errorf("cannot delete the last remaining agent %q", agentID)
	}
	for i, ag := range b.bootstrap.Agents {
		if ag.ID == agentID {
			b.bootstrap.Agents = append(b.bootstrap.Agents[:i], b.bootstrap.Agents[i+1:]...)
			b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeAgentDeleted, Params: map[string]string{api.NoticeParamAgentID: agentID}, SetAt: time.Now()}
			b.publishLocked(api.GatewayEvent{Type: api.EventCatalog})
			return nil
		}
	}
	return fmt.Errorf("agent %q not found", agentID)
}

func TestDaemonInfoLifecycleAndDirectHTTPClient(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:7890")

	hc := NewDirectHTTPClient(time.Second)
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("NewDirectHTTPClient must set Transport.Proxy=nil to bypass proxy env vars")
	}

	token := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	path := layout.NewHome(filepath.Join(t.TempDir(), layout.HomeFolder)).DaemonState()
	want := DaemonInfo{
		PID:       4321,
		Addr:      "127.0.0.1:18789",
		Token:     token,
		Version:   "v5.0.0",
		Commit:    "abc1234",
		StartedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := WriteDaemonInfo(path, want); err != nil {
		t.Fatalf("WriteDaemonInfo: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("daemon.json perm = %o, want 0600", perm)
	}

	got, err := ReadDaemonInfo(path)
	if err != nil {
		t.Fatalf("ReadDaemonInfo: %v", err)
	}
	if got.PID != want.PID || got.Addr != want.Addr || got.Token != want.Token || got.Version != want.Version || got.Commit != want.Commit {
		t.Fatalf("ReadDaemonInfo = %+v, want %+v", got, want)
	}

	// Token 不匹配时不删除。
	if err := RemoveDaemonInfoIfMatch(path, want.PID, "wrong-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("mismatched token must not remove daemon.json: %v", err)
	}

	// 固定 Token 相同但 PID 不匹配时不删除（防止旧进程退出误删新实例的 daemon.json）。
	if err := RemoveDaemonInfoIfMatch(path, want.PID+1, token); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("mismatched pid with same fixed token must not remove daemon.json: %v", err)
	}

	// PID 与 Token 均匹配时删除。
	if err := RemoveDaemonInfoIfMatch(path, want.PID, token); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("matched pid and token must remove daemon.json, stat err=%v", err)
	}
}

func TestLocalConnectAddr(t *testing.T) {
	// LocalConnectAddr 仅把通配监听地址转换为本机可拨号回环地址，其余原样保留。
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"0.0.0.0:18789", "127.0.0.1:18789"},
		{"[::]:18789", "[::1]:18789"},
		{"127.0.0.1:18789", "127.0.0.1:18789"},
		{"[::1]:18789", "[::1]:18789"},
		{"192.168.1.5:18789", "192.168.1.5:18789"},
	} {
		if got := LocalConnectAddr(tc.in); got != tc.want {
			t.Errorf("LocalConnectAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDaemonServerAuthAndDualRemoteClientSSESync(t *testing.T) {
	backend := newFakeBackend()
	const token = "secret-daemon-token"
	srv := NewServer(backend, token)
	hc := newInMemoryHTTPClient(srv.Handler())

	// 1. 鉴权守卫：无 token 或错误 token 均返回 401；合法 token ProbeHealth 通过。
	if err := ProbeHealth(context.Background(), DaemonInfo{Addr: "127.0.0.1:9999", Token: "bad"}, hc); err == nil {
		t.Fatal("expected bad token ProbeHealth to fail")
	}
	if err := ProbeHealth(context.Background(), DaemonInfo{Addr: "127.0.0.1:9999", Token: token}, hc); err != nil {
		t.Fatalf("valid ProbeHealth failed: %v", err)
	}
	reqHealth, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9999/v1/healthz", nil)
	reqHealth.Header.Set("Authorization", "Bearer "+token)
	respHealth, err := hc.Do(reqHealth)
	if err != nil {
		t.Fatal(err)
	}
	var healthBody struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	err = json.NewDecoder(respHealth.Body).Decode(&healthBody)
	_ = respHealth.Body.Close()
	if err != nil || !healthBody.OK || strings.TrimSpace(healthBody.Version) == "" {
		t.Fatalf("healthz body = %+v, err=%v", healthBody, err)
	}
	reqNoAuth, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9999/v1/bootstrap", nil)
	respNoAuth, err := hc.Do(reqNoAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", respNoAuth.StatusCode)
	}

	// 2. 启动两个并发附着终端客户端，共享同一个 Backend 状态并实时接收 SSE。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c1 := NewRemoteClient("127.0.0.1:9999", token, WithHTTPClient(hc))
	c2 := NewRemoteClient("127.0.0.1:9999", token, WithHTTPClient(hc))
	c1.Start(ctx)
	c2.Start(ctx)
	defer c1.Close()
	defer c2.Close()

	if err := c1.WaitStreamReady(ctx); err != nil {
		t.Fatalf("c1 WaitStreamReady: %v", err)
	}
	if err := c2.WaitStreamReady(ctx); err != nil {
		t.Fatalf("c2 WaitStreamReady: %v", err)
	}

	key := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-shared"}
	// 让 c2 先水合房间，验证随后 c1 提交的消息会经 SSE 实时同步到 c2。
	if recs := c2.Records(key); len(recs) != 0 {
		t.Fatalf("initial records = %+v", recs)
	}

	if !c1.SubmitInput(key, "hello from term 1") {
		t.Fatal("c1 SubmitInput failed")
	}

	// 验证 c2 通过 SSE 看到用户消息与运行中状态。
	waitCond(t, "c2 sees user record and running=true", func() bool {
		recs := c2.Records(key)
		return len(recs) == 1 && recs[0].Text == "hello from term 1" && c2.RunState(key).Running
	})

	// 在运行中由 c2 入队消息，验证 c1 通过 SSE 看到排队列表，随后 Pop/Drain 同步。
	if !c2.SubmitInput(key, "queued from term 2") {
		t.Fatal("c2 queued submit failed")
	}
	waitCond(t, "c1 sees queued item", func() bool {
		q := c1.Queued(key)
		return len(q) == 1 && q[0] == "queued from term 2"
	})
	if popped, ok := c1.PopLastQueued(key); !ok || popped != "queued from term 2" {
		t.Fatalf("PopLastQueued = (%q, %v)", popped, ok)
	}
	waitCond(t, "c2 sees queue popped", func() bool {
		return len(c2.Queued(key)) == 0
	})

	// 服务端发射助手消息并结束本轮 -> 两个客户端均立刻呈现 RecMessage 与 Running=false。
	backend.emitAssistantAndFinish(key, "progress update from agent")
	waitCond(t, "both clients see assistant message and idle", func() bool {
		r1 := c1.Records(key)
		r2 := c2.Records(key)
		return len(r1) == 2 && r1[1].Type == api.RecMessage && r1[1].Msg != nil && r1[1].Msg.Content == "progress update from agent" && !c1.RunState(key).Running &&
			len(r2) == 2 && r2[1].Type == api.RecMessage && r2[1].Msg != nil && r2[1].Msg.Content == "progress update from agent" && !c2.RunState(key).Running
	})

	// CheckoutSession 触发 Reset 后，c2 自动重新水合历史与待办。
	if err := c1.CheckoutSession(key); err != nil {
		t.Fatalf("CheckoutSession: %v", err)
	}
	waitCond(t, "c2 re-hydrates after CheckoutSession reset", func() bool {
		r2 := c2.Records(key)
		todos := c2.Todo(key)
		return len(r2) == 1 && r2[0].Text == "restored from history" && len(todos) == 1
	})

	// 覆盖剩余 api.Client 方法与错误透传。
	if id, err := c1.CreateAgent("Coder"); err != nil || id != "worker-x" {
		t.Fatalf("CreateAgent = (%q, %v)", id, err)
	}
	waitCond(t, "c2 sees newly created agent in Bootstrap", func() bool {
		return len(c2.Bootstrap().Agents) == 2
	})
	if info, ok := c1.StartupInfo("main", "s-shared"); !ok || info.Session != "s-shared" {
		t.Fatalf("StartupInfo = (%+v, %v)", info, ok)
	}
	if items := c1.SkillItems("main"); len(items) != 1 || items[0].Cmd != "review" {
		t.Fatalf("SkillItems = %+v", items)
	}
	if mdls := c1.Models("main"); len(mdls) != 1 || mdls[0].Preset != "default" {
		t.Fatalf("Models = %+v", mdls)
	}
	if f, ok := c1.ModelPresetFields("default"); !ok || f[api.ModelFieldModel] != "gpt-test" {
		t.Fatalf("ModelPresetFields = (%+v, %v)", f, ok)
	}
	if err := c1.SwitchModel("main", "default"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if err := c1.SaveModelPreset("main", "fast", map[string]string{api.ModelFieldModel: "gpt-fast"}, true); err != nil {
		t.Fatalf("SaveModelPreset: %v", err)
	}
	if types := c1.IMTypes(); len(types) != 1 || types[0].Type != api.IMPlatformQQ {
		t.Fatalf("IMTypes = %+v", types)
	}
	if chans := c1.IMChannels("main"); len(chans) != 1 || chans[0].Name != "qq-main" {
		t.Fatalf("IMChannels = %+v", chans)
	}
	if f, ok := c1.IMChannelFields("qq-main"); !ok || f[api.IMFieldAppID] != "1001" {
		t.Fatalf("IMChannelFields = (%+v, %v)", f, ok)
	}
	if err := c1.BindIMChannel("main", "qq-main"); err != nil {
		t.Fatalf("BindIMChannel: %v", err)
	}
	if err := c1.UnbindIMChannel("main"); err != nil {
		t.Fatalf("UnbindIMChannel: %v", err)
	}
	if err := c1.SaveIMChannel("main", "qq-new", map[string]string{api.IMFieldAppID: "1002"}, true); err != nil {
		t.Fatalf("SaveIMChannel: %v", err)
	}
	if err := c1.DeleteIMChannel("qq-new"); err != nil {
		t.Fatalf("DeleteIMChannel: %v", err)
	}
	if err := c1.SaveIMRoute(api.IMRoute{Channel: "qq-main", ChatType: "c2c", PeerID: "u1", AgentID: "main"}); err != nil {
		t.Fatalf("SaveIMRoute: %v", err)
	}
	if routes := c1.IMRoutes(); len(routes) != 1 || routes[0].Channel != "qq-main" || routes[0].PeerID != "u1" || routes[0].AgentID != "main" {
		t.Fatalf("IMRoutes = %+v", routes)
	}
	if err := c1.DeleteIMRoute("qq-main", "c2c", "u1"); err != nil {
		t.Fatalf("DeleteIMRoute: %v", err)
	}
	if routes := c1.IMRoutes(); len(routes) != 0 {
		t.Fatalf("IMRoutes after delete = %+v, want empty", routes)
	}
	if err := c1.StartGoal(key, "watch logs"); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	if n := c1.Notice(key); n.Code != api.NoticeCodeGoalStarted {
		t.Fatalf("Notice after StartGoal = %+v", n)
	}
	if items := c1.ListResumeItems(key, false); len(items) != 1 || items[0].ID != "old-1" {
		t.Fatalf("ListResumeItems = %+v", items)
	}
	if !c1.NewSession(key) {
		t.Fatal("NewSession failed")
	}
	if recs := c1.Records(key); len(recs) != 1 || recs[0].Cmd != "new" {
		t.Fatalf("Records after NewSession = %+v", recs)
	}
	if !c1.ClearRecords(key) {
		t.Fatal("ClearRecords failed")
	}
	if recs := c1.Records(key); len(recs) != 0 {
		t.Fatalf("Records after ClearRecords = %+v", recs)
	}
	if err := c1.Reload("main"); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if n := c1.Notice(api.SessionKey{}); n.Code != api.NoticeCodeAgentReloaded {
		t.Fatalf("global notice after Reload = %+v", n)
	}
	// 空列表 ListResumeItems 的通知应同步到本地。
	backend.mu.Lock()
	backend.resumeItems = nil
	backend.mu.Unlock()
	if items := c1.ListResumeItems(key, false); len(items) != 0 {
		t.Fatalf("expected empty resume items, got %+v", items)
	}
	if n := c1.Notice(key); n.Code != api.NoticeCodeResumeEmpty {
		t.Fatalf("Notice after empty resume = %+v", n)
	}

	// 验证 InterruptAndDrainQueued / DrainQueued。
	c1.SubmitInput(key, "run-now")
	c1.SubmitInput(key, "q-item")
	recalled, interrupted := c1.InterruptAndDrainQueued(key)
	if !interrupted || len(recalled) != 1 || recalled[0] != "q-item" {
		t.Fatalf("InterruptAndDrainQueued = (%v, %v)", recalled, interrupted)
	}
	// 确认 json.Marshal 对 GatewayEvent 兼容。
	if _, err := json.Marshal(api.GatewayEvent{Type: api.EventCatalog}); err != nil {
		t.Fatal(err)
	}
}

type guardTestBackend struct {
	*fakeBackend
	bootstrapCalled bool
	panicBootstrap  bool
}

func (b *guardTestBackend) Bootstrap() api.BootstrapState {
	b.bootstrapCalled = true
	if b.panicBootstrap {
		panic("boom")
	}
	return b.fakeBackend.Bootstrap()
}

func TestGinServerMiddlewareValidationAndRecovery(t *testing.T) {
	const token = "secret-daemon-token"
	backend := &guardTestBackend{fakeBackend: newFakeBackend()}
	h := NewServer(backend, token).Handler()

	// 1. 未授权请求返回 401 且在进入 backend 前中止。
	req := httptest.NewRequest(http.MethodGet, "/v1/bootstrap", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want 401", rec.Code)
	}
	var errResp errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode 401 JSON: %v", err)
	}
	if errResp.Error != "unauthorized" {
		t.Fatalf("unauthorized error = %q, want %q", errResp.Error, "unauthorized")
	}
	if backend.bootstrapCalled {
		t.Fatal("unauthorized request must abort before hitting backend")
	}

	// 2. 畸形 JSON POST 返回 400。
	req = httptest.NewRequest(http.MethodPost, "/v1/session/submit", strings.NewReader("{bad"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON status = %d, want 400", rec.Code)
	}
	errResp = errorResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode 400 malformed JSON: %v", err)
	}
	if !strings.HasPrefix(errResp.Error, "invalid JSON request: ") {
		t.Fatalf("malformed JSON error = %q, want prefix %q", errResp.Error, "invalid JSON request: ")
	}

	// 3. 超过 4 MiB 的 JSON POST 返回 400。
	oversized := bytes.NewBufferString(`{"line":"`)
	oversized.Grow((4 << 20) + 32)
	oversized.Write(bytes.Repeat([]byte("a"), 4<<20))
	oversized.WriteString(`"}`)
	req = httptest.NewRequest(http.MethodPost, "/v1/session/submit", oversized)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized JSON status = %d, want 400", rec.Code)
	}
	errResp = errorResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode 400 oversized JSON: %v", err)
	}
	if !strings.HasPrefix(errResp.Error, "invalid JSON request: ") {
		t.Fatalf("oversized JSON error = %q, want prefix %q", errResp.Error, "invalid JSON request: ")
	}

	// 4. 未知路径返回 404。
	req = httptest.NewRequest(http.MethodGet, "/v1/does-not-exist", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", rec.Code)
	}

	// 5. Backend panic 被 Gin recovery 中间件捕获并返回 500 JSON，不崩溃。
	backend.panicBootstrap = true
	req = httptest.NewRequest(http.MethodGet, "/v1/bootstrap", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d, want 500", rec.Code)
	}
	errResp = errorResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode 500 JSON: %v", err)
	}
	if errResp.Error != "internal server error" {
		t.Fatalf("panic error = %q, want %q", errResp.Error, "internal server error")
	}
}

func TestRemoteClientSeqSyncResyncAndRaceGuards(t *testing.T) {
	key := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-seq"}

	// 1. 已水合房间上，旧快照不得覆盖 SSE 已推入的更新 running/queued/todos；旧 Seq 的 discard_deltas 也不得误删新 delta。
	backend := newFakeBackend()
	srv := NewServer(backend, "tok")
	hc := newInMemoryHTTPClient(srv.Handler())
	c := NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(hc))

	// 先人工水合房间到 seq=5 (running=true, queued=["q1"])，随后 SSE 推入 seq=6 (running=false, queued=nil) 与 seq=7 (新 delta)。
	c.applyEvent(api.GatewayEvent{Seq: 1, Type: api.EventCatalog})
	c.mu.Lock()
	c.rooms[key] = &cachedRoom{
		hydrated:   true,
		seq:        5,
		maxSeenSeq: 5,
		running:    true,
		queued:     []string{"q1"},
	}
	c.mu.Unlock()

	c.applyEvent(api.GatewayEvent{
		Seq:        6,
		Type:       api.EventRoomState,
		SessionKey: key,
		RoomState:  &api.RoomState{Running: false, Queued: nil},
	})
	deltaRec := api.Record{Type: api.RecDelta, Msg: &api.Message{Role: "assistant", Content: "fresh-delta"}}
	c.applyEvent(api.GatewayEvent{
		Seq:        7,
		Type:       api.EventRecord,
		SessionKey: key,
		Record:     &deltaRec,
	})
	// 迟到的旧 Seq EventDiscardDeltas(seq=4) 不得裁切 seq=7 的新 delta。
	c.applyEvent(api.GatewayEvent{
		Seq:        4,
		Type:       api.EventDiscardDeltas,
		SessionKey: key,
	})
	if recs := c.Records(key); len(recs) != 1 || recs[0].Msg.Content != "fresh-delta" {
		t.Fatalf("stale discard_deltas stripped newer delta: %+v", recs)
	}

	// 让服务端仍停留在更旧的 seq=5 (running=true, queued=["q1"])，触发 refreshRoomSnapshot 不得回写旧状态。
	backend.mu.Lock()
	backend.seq = 5
	backend.rooms[key] = &fakeRoom{running: true, queued: []string{"q1"}}
	backend.mu.Unlock()
	c.refreshRoomSnapshot(key)
	if c.RunState(key).Running || len(c.Queued(key)) != 0 {
		t.Fatalf("stale snapshot clobbered newer SSE state: running=%v queued=%v", c.RunState(key).Running, c.Queued(key))
	}

	// 2. 按 userID 过滤后收到的非连续全局 Seq（例如中间 seq 8..14 属于其他用户）属正常情况，不得误触发重水合；
	// 同时定稿 RecMessage 到达时应自动压平前面 seq=7 的 RecDelta。
	msg15 := api.Record{Type: api.RecMessage, Msg: &api.Message{Role: "assistant", Content: "after-other-user"}}
	c.applyEvent(api.GatewayEvent{
		Seq:        15,
		Type:       api.EventRecord,
		SessionKey: key,
		Record:     &msg15,
	})
	if recs := c.Records(key); len(recs) != 1 || recs[0].Type != api.RecMessage || recs[0].Msg.Content != "after-other-user" {
		t.Fatalf("non-consecutive filtered Seq must apply incrementally and compact prior delta, got %+v", recs)
	}

	// 3. 收到服务端缓冲溢出投递的显式 EventResync：自动清空水合标记，下次读取从服务端重新拉齐最新快照。
	backend.mu.Lock()
	backend.seq = 20
	backend.rooms[key] = &fakeRoom{
		records: []api.Record{{Type: api.RecUser, Text: "recovered-after-resync"}},
		running: false,
	}
	backend.mu.Unlock()

	c.applyEvent(api.GatewayEvent{
		Seq:  20,
		Type: api.EventResync,
	})
	recs := c.Records(key)
	if len(recs) != 1 || recs[0].Text != "recovered-after-resync" {
		t.Fatalf("EventResync must self-heal via snapshot re-hydration, got %+v", recs)
	}

	// 4. 未水合窗口竞态：首次快照在途时 SSE 先到了更新 Seq 事件或 EventResync，refreshRoomSnapshot 必须重试对齐不丢事件。
	keyRace := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-race"}
	var snapCalls int
	var raceClient *RemoteClient
	raceHC := &http.Client{Transport: &roundTripFuncAdapter{fn: func(r *http.Request) (*http.Response, error) {
		snapCalls++
		var snap api.SessionSnapshot
		switch snapCalls {
		case 1:
			// 第 1 次快照拍到 seq=10（空记录），但在响应返回前 SSE 推来了 seq=11 的记录。
			snap = api.SessionSnapshot{Seq: 10}
			rec11 := api.Record{Type: api.RecUser, Text: "arrived-mid-hydrate"}
			raceClient.applyEvent(api.GatewayEvent{
				Seq:        11,
				Type:       api.EventRecord,
				SessionKey: keyRace,
				Record:     &rec11,
			})
		case 2:
			// 第 2 次快照拍到 seq=11，但返回前又收到更新的 EventResync(seq=15)，仍必须重试。
			snap = api.SessionSnapshot{
				Seq:     11,
				Records: []api.Record{{Type: api.RecUser, Text: "arrived-mid-hydrate"}},
			}
			raceClient.applyEvent(api.GatewayEvent{
				Seq:  15,
				Type: api.EventResync,
			})
		default:
			// 第 3 次重试拉到 seq=15 的最新快照，完成对齐。
			snap = api.SessionSnapshot{
				Seq:     15,
				Records: []api.Record{{Type: api.RecUser, Text: "aligned-after-resync"}},
			}
		}
		raw, _ := json.Marshal(snap)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(raw)),
			Request:    r,
		}, nil
	}}}
	raceClient = NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(raceHC))
	gotRecs := raceClient.Records(keyRace)
	if snapCalls != 3 || len(gotRecs) != 1 || gotRecs[0].Text != "aligned-after-resync" {
		t.Fatalf("unhydrated window retry = (calls=%d, recs=%+v), want 3 calls aligned after EventResync", snapCalls, gotRecs)
	}
}

func TestRemoteClientSnapshotAllowsLargePayloadAndCoolsDown(t *testing.T) {
	// 1. > 8 MiB 快照（约 9 MiB JSON）必须完整解码水合，不得在 8 MiB 处静默截断。
	keyLarge := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-large"}
	bigText := strings.Repeat("x", 9<<20)
	largeSnap := api.SessionSnapshot{
		Seq:     1,
		Records: []api.Record{{Type: api.RecUser, Text: bigText}},
	}
	largeRaw, err := json.Marshal(largeSnap)
	if err != nil {
		t.Fatalf("marshal large snapshot: %v", err)
	}
	if len(largeRaw) <= defaultMaxResponseBytes {
		t.Fatalf("fixture size %d must exceed default 8 MiB limit", len(largeRaw))
	}
	largeHC := &http.Client{Transport: &roundTripFuncAdapter{fn: func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(largeRaw)),
			Request:    r,
		}, nil
	}}}
	largeClient := NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(largeHC))
	recs := largeClient.Records(keyLarge)
	if len(recs) != 1 || len(recs[0].Text) != len(bigText) {
		t.Fatalf("large snapshot hydration failed: got %d records", len(recs))
	}

	// 2. 快照解码失败后进入冷却期，避免 30ms × 6 方法狂刷服务端。
	keyFail := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-fail"}
	var failCalls int
	failHC := &http.Client{Transport: &roundTripFuncAdapter{fn: func(r *http.Request) (*http.Response, error) {
		failCalls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"seq":1,"records":[`)),
			Request:    r,
		}, nil
	}}}
	failClient := NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(failHC))
	_ = failClient.RunState(keyFail)
	_ = failClient.Records(keyFail)
	_ = failClient.Notice(keyFail)
	_ = failClient.Todo(keyFail)
	_ = failClient.Queued(keyFail)
	_ = failClient.DeferredCount(keyFail)
	if failCalls != 1 {
		t.Fatalf("expected cooldown to suppress duplicate snapshot calls after failure, got %d calls", failCalls)
	}

	// 3. 持续高速流式导致每次快照仍落后于 maxSeenSeq：完成 maxHydrateAttempts 次重试后仍应展示最新快照内容，且冷却期内不再刷接口。
	keyStream := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-stream"}
	var streamCalls int
	var streamClient *RemoteClient
	streamHC := &http.Client{Transport: &roundTripFuncAdapter{fn: func(r *http.Request) (*http.Response, error) {
		streamCalls++
		snap := api.SessionSnapshot{
			Seq:     uint64(100 + streamCalls - 1),
			Records: []api.Record{{Type: api.RecUser, Text: "snap-" + time.Duration(streamCalls).String()}},
		}
		rec := api.Record{Type: api.RecUser, Text: "ahead"}
		streamClient.applyEvent(api.GatewayEvent{
			Seq:        snap.Seq + 1,
			Type:       api.EventRecord,
			SessionKey: keyStream,
			Record:     &rec,
		})
		raw, _ := json.Marshal(snap)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(raw)),
			Request:    r,
		}, nil
	}}}
	streamClient = NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(streamHC))
	streamRecs := streamClient.Records(keyStream)
	if streamCalls != maxHydrateAttempts {
		t.Fatalf("expected %d attempts under continuous streaming, got %d", maxHydrateAttempts, streamCalls)
	}
	if len(streamRecs) != 1 || streamRecs[0].Text != "snap-3ns" {
		t.Fatalf("expected latest snapshot record after retries, got %+v", streamRecs)
	}
	_ = streamClient.RunState(keyStream)
	_ = streamClient.Records(keyStream)
	_ = streamClient.Notice(keyStream)
	if streamCalls != maxHydrateAttempts {
		t.Fatalf("expected cooldown to suppress extra snapshot calls during active streaming, got %d", streamCalls)
	}
}

func TestDaemonSSEUserIDFilteringIsolation(t *testing.T) {
	backend := newFakeBackend()
	const token = "filter-token"
	srv := NewServer(backend, token)
	hc := newInMemoryHTTPClient(srv.Handler())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 同用户双终端 c1a/c1b 与另一用户 c2 同时连接。
	c1a := NewRemoteClient("127.0.0.1:9999", token, WithHTTPClient(hc), WithUserID("u1"))
	c1b := NewRemoteClient("127.0.0.1:9999", token, WithHTTPClient(hc), WithUserID("u1"))
	c2 := NewRemoteClient("127.0.0.1:9999", token, WithHTTPClient(hc), WithUserID("u2"))
	c1a.Start(ctx)
	c1b.Start(ctx)
	c2.Start(ctx)
	defer c1a.Close()
	defer c1b.Close()
	defer c2.Close()

	for _, c := range []*RemoteClient{c1a, c1b, c2} {
		if err := c.WaitStreamReady(ctx); err != nil {
			t.Fatalf("WaitStreamReady: %v", err)
		}
	}

	keyU1 := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-u1"}
	keyU2 := api.SessionKey{AgentID: "main", UserID: "u2", SessionID: "s-u2"}
	_ = c1b.Records(keyU1)
	_ = c2.Records(keyU2)

	// 1. u2 产生事件时，u2 正常收到，但绝不能进入 u1 客户端的房间缓存。
	if !c2.SubmitInput(keyU2, "secret from u2") {
		t.Fatal("c2 SubmitInput failed")
	}
	backend.emitAssistantAndFinish(keyU2, "reply for u2")
	waitCond(t, "c2 sees u2 reply", func() bool {
		r := c2.Records(keyU2)
		return len(r) == 2 && !c2.RunState(keyU2).Running
	})

	// 2. 同用户 u1 双终端仍通过过滤后的 SSE 实时同步（且跳过 u2 占用的 Seq 号不受影响）。
	if !c1a.SubmitInput(keyU1, "hello from u1") {
		t.Fatal("c1a SubmitInput failed")
	}
	backend.emitAssistantAndFinish(keyU1, "reply for u1")
	waitCond(t, "c1b sees u1 reply via filtered SSE", func() bool {
		r := c1b.Records(keyU1)
		return len(r) == 2 && r[1].Msg != nil && r[1].Msg.Content == "reply for u1" && !c1b.RunState(keyU1).Running
	})

	// 3. 验证双方内存缓存完全隔离：c1a/c1b 不存在 keyU2，c2 不存在 keyU1。
	for name, c := range map[string]*RemoteClient{"c1a": c1a, "c1b": c1b} {
		c.mu.Lock()
		_, leaked := c.rooms[keyU2]
		c.mu.Unlock()
		if leaked {
			t.Fatalf("%s received u2's room event into local cache", name)
		}
	}
	c2.mu.Lock()
	_, leakedToU2 := c2.rooms[keyU1]
	c2.mu.Unlock()
	if leakedToU2 {
		t.Fatal("c2 received u1's room event into local cache")
	}

	// 4. 全局 EventCatalog 仍必须广播给所有按 userID 过滤的客户端。
	if _, err := c1a.CreateAgent("Worker2"); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	waitCond(t, "c2 receives global EventCatalog and refreshes Bootstrap", func() bool {
		return len(c2.Bootstrap().Agents) == 2
	})
}

type roundTripFuncAdapter struct {
	fn func(*http.Request) (*http.Response, error)
}

func (a *roundTripFuncAdapter) RoundTrip(r *http.Request) (*http.Response, error) {
	return a.fn(r)
}

func TestServerSSEBaseContextCancelsPromptlyOnShutdown(t *testing.T) {
	backend := newFakeBackend()
	srv := NewServer(backend, "tok-shut")
	if srv.Name() != "http" {
		t.Fatalf("Server.Name() = %q, want http", srv.Name())
	}

	// 验证 Bind 后未调用 Run 直接 Close 能干净释放监听且幂等。
	unused := NewServer(backend, "tok-shut")
	if _, err := unused.Bind("127.0.0.1:0"); err != nil {
		t.Fatalf("unused.Bind: %v", err)
	}
	if err := unused.Close(); err != nil {
		t.Fatalf("unused.Close: %v", err)
	}
	if err := unused.Close(); err != nil {
		t.Fatalf("unused.Close(idempotent): %v", err)
	}

	addr, err := srv.Bind("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- adapter.RunAll(ctx, srv)
	}()

	sseClient := NewDirectHTTPClient(0)
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok-shut")
	resp, err := sseClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache, no-transform" {
		t.Fatalf("Cache-Control = %q, want no-cache, no-transform", got)
	}

	// 验证 SSE 响应头返回时服务端已经完成 SubscribeStream 注册且缓冲大小为 4096。
	backend.mu.Lock()
	subCount := len(backend.streams)
	var subCap int
	for _, sub := range backend.streams {
		subCap = cap(sub.ch)
	}
	backend.mu.Unlock()
	if subCount != 1 || subCap != sseStreamBufferSize {
		t.Fatalf("SSE subscriber = (count=%d, cap=%d), want (1, %d)", subCount, subCap, sseStreamBufferSize)
	}

	// 取消 RunAll ctx 后，即便未手动关闭 backend stream，SSE 请求也应迅速退出而不卡满 3s 超时。
	start := time.Now()
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("adapter.RunAll exit err = %v", err)
	}
	readDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		close(readDone)
	}()
	select {
	case <-readDone:
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("SSE shutdown took %v, expected immediate BaseContext cancellation", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SSE connection did not close promptly on server shutdown")
	}
}

func TestRemoteClientSSELivenessWatchdogReconnectsOnStall(t *testing.T) {
	key := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s-stall"}
	var mu sync.Mutex
	sseAttempts := 0
	snapSeq := uint64(1)
	snapText := "before-stall"

	hc := &http.Client{Transport: &roundTripFuncAdapter{fn: func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/events" {
			mu.Lock()
			sseAttempts++
			attempt := sseAttempts
			if attempt >= 2 {
				snapSeq = 2
				snapText = "after-watchdog-reconnect"
			}
			mu.Unlock()

			pr, pw := io.Pipe()
			go func() {
				defer pw.Close()
				// 首帧发送 : connected 后刻意静默不发任何心跳，模拟半开 TCP 假死。
				_, _ = io.WriteString(pw, ": connected\n\n")
				<-r.Context().Done()
			}()
			go func() {
				<-r.Context().Done()
				_ = pr.Close()
			}()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       pr,
				Request:    r,
			}, nil
		}
		if r.URL.Path == "/v1/session/snapshot" {
			mu.Lock()
			snap := api.SessionSnapshot{
				Seq:     snapSeq,
				Records: []api.Record{{Type: api.RecUser, Text: snapText}},
			}
			mu.Unlock()
			raw, _ := json.Marshal(snap)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
				Request:    r,
			}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	}}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(hc), WithSSELivenessTimeout(80*time.Millisecond))
	c.Start(ctx)
	defer c.Close()

	if err := c.WaitStreamReady(ctx); err != nil {
		t.Fatalf("WaitStreamReady: %v", err)
	}
	if recs := c.Records(key); len(recs) != 1 || recs[0].Text != "before-stall" {
		t.Fatalf("initial hydrated records = %+v", recs)
	}

	// 看门狗在 80ms 无心跳后自动断开并触发重连与水合失效，客户端读取应自愈拉到最新快照。
	waitCond(t, "watchdog reconnects and re-hydrates after silent SSE stall", func() bool {
		mu.Lock()
		attempts := sseAttempts
		mu.Unlock()
		if attempts < 2 {
			return false
		}
		recs := c.Records(key)
		return len(recs) == 1 && recs[0].Text == "after-watchdog-reconnect"
	})
}

func TestSaveEndpointsUseFieldsJSONKey(t *testing.T) {
	backend := newFakeBackend()
	const token = "fields-token"
	srv := NewServer(backend, token)

	var (
		mu       sync.Mutex
		captured = make(map[string]map[string]any)
	)
	baseRT := &handlerRoundTripper{handler: srv.Handler()}
	hc := &http.Client{Transport: &roundTripFuncAdapter{fn: func(r *http.Request) (*http.Response, error) {
		if r.Body != nil && (r.URL.Path == "/v1/models/save" || r.URL.Path == "/v1/im/save") {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return nil, err
			}
			mu.Lock()
			captured[r.URL.Path] = decoded
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		return baseRT.RoundTrip(r)
	}}}

	c := NewRemoteClient("127.0.0.1:9999", token, WithHTTPClient(hc))
	if err := c.SaveModelPreset("main", "fast", map[string]string{api.ModelFieldModel: "gpt-fast"}, true); err != nil {
		t.Fatalf("SaveModelPreset: %v", err)
	}
	if err := c.SaveIMChannel("main", "qq-new", map[string]string{api.IMFieldAppID: "1002"}, true); err != nil {
		t.Fatalf("SaveIMChannel: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{"/v1/models/save", "/v1/im/save"} {
		body, ok := captured[path]
		if !ok {
			t.Fatalf("missing captured request for %s", path)
		}
		if _, hasVals := body["vals"]; hasVals {
			t.Fatalf("%s unexpectedly sent legacy \"vals\" key: %+v", path, body)
		}
		fieldsMap, ok := body["fields"].(map[string]any)
		if !ok || len(fieldsMap) == 0 {
			t.Fatalf("%s missing non-empty \"fields\" object: %+v", path, body)
		}
	}

	if got, ok := c.ModelPresetFields("fast"); !ok || got[api.ModelFieldModel] != "gpt-fast" {
		t.Fatalf("ModelPresetFields(fast) = (%+v, %v)", got, ok)
	}
	if got, ok := c.IMChannelFields("qq-new"); !ok || got[api.IMFieldAppID] != "1002" {
		t.Fatalf("IMChannelFields(qq-new) = (%+v, %v)", got, ok)
	}
}

func TestSessionStatusEndpointAndRemoteClient(t *testing.T) {
	backend := newFakeBackend()
	key := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "sess-stat"}
	backend.mu.Lock()
	r := backend.roomLocked(key)
	r.running = true
	r.queued = []string{"steer-1"}
	r.deferred = 2
	backend.mu.Unlock()

	expected := api.RoomBufferStatus{
		SessionKey:     key,
		Running:        true,
		ActiveReqID:    "req-1",
		ActiveSource:   api.TurnSourceUser,
		ActiveTask:     "fix race condition",
		ActiveElapsed:  "12s",
		ActivePhase:    api.TurnPhaseToolRunning,
		ActiveTools:    []string{"exec", "read_file"},
		ActiveGoal:     "zero test flakes",
		TodoProgress:   &api.RoomTodoProgress{Total: 4, Completed: 2, InProgress: "running tests"},
		Queued:         []string{"steer-1"},
		QueuedMax:      3,
		RunningWorkers: []api.RoomRunningWorker{{RunID: "wrk-1", AgentName: "Worker", Status: "running", Elapsed: "5s", Task: "scan logs"}},
		WorkerMax:      16,
		Deferred:       []string{"sched-job", "sched-job"},
		DeferredMax:    16,
	}
	srv := NewServer(statusOverrideBackend{fakeBackend: backend, status: expected}, "tok")
	hc := &http.Client{Transport: &handlerRoundTripper{handler: srv.Handler()}}
	client := NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(hc))

	st := client.RoomStatus(key)
	if !st.Running || len(st.Queued) != 1 || st.Queued[0] != "steer-1" || len(st.Deferred) != 2 || st.QueuedMax != 3 {
		t.Fatalf("unexpected base RoomStatus from RemoteClient: %+v", st)
	}
	if st.ActiveSource != api.TurnSourceUser || st.ActiveTask != "fix race condition" || st.ActiveElapsed != "12s" ||
		st.ActivePhase != api.TurnPhaseToolRunning || len(st.ActiveTools) != 2 || st.ActiveTools[0] != "exec" ||
		st.ActiveGoal != "zero test flakes" || st.TodoProgress == nil || st.TodoProgress.Completed != 2 ||
		st.TodoProgress.Total != 4 || st.TodoProgress.InProgress != "running tests" ||
		len(st.RunningWorkers) != 1 || st.RunningWorkers[0].Task != "scan logs" {
		t.Fatalf("unexpected extended RoomStatus round-trip: %+v", st)
	}
}

func TestDeleteModelPresetAndDeleteAgentEndpoints(t *testing.T) {
	backend := newFakeBackend()
	backend.mu.Lock()
	backend.modelFields["unused"] = map[string]string{api.ModelFieldModel: "unused-model"}
	backend.bootstrap.Agents = append(backend.bootstrap.Agents, api.AgentSummary{ID: "ops", Name: "Ops", Model: "gpt-test"})
	backend.mu.Unlock()

	srv := NewServer(backend, "tok")
	hc := &http.Client{Transport: &handlerRoundTripper{handler: srv.Handler()}}
	client := NewRemoteClient("127.0.0.1:9999", "tok", WithHTTPClient(hc))

	if err := client.DeleteModelPreset("unused"); err != nil {
		t.Fatalf("DeleteModelPreset(unused): %v", err)
	}
	if _, found := client.ModelPresetFields("unused"); found {
		t.Fatal("expected unused preset to be deleted")
	}
	if err := client.DeleteModelPreset("missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("DeleteModelPreset(missing) err = %v, want not found", err)
	}
	if n := client.Notice(api.SessionKey{}); n.Code != api.NoticeCodeModelDeleted || n.Params["preset"] != "unused" {
		t.Fatalf("global notice after DeleteModelPreset = %+v", n)
	}

	if err := client.DeleteAgent("ops"); err != nil {
		t.Fatalf("DeleteAgent(ops): %v", err)
	}
	if len(client.Bootstrap().Agents) != 1 || client.Bootstrap().Agents[0].ID != "main" {
		t.Fatalf("agents after DeleteAgent(ops) = %+v", client.Bootstrap().Agents)
	}
	if n := client.Notice(api.SessionKey{}); n.Code != api.NoticeCodeAgentDeleted || n.Params[api.NoticeParamAgentID] != "ops" {
		t.Fatalf("global notice after DeleteAgent = %+v", n)
	}
	if err := client.DeleteAgent("main"); err == nil || !strings.Contains(err.Error(), "last remaining") {
		t.Fatalf("DeleteAgent(main) err = %v, want last remaining error", err)
	}
}

type statusOverrideBackend struct {
	*fakeBackend
	status api.RoomBufferStatus
}

func (b statusOverrideBackend) RoomStatus(api.SessionKey) api.RoomBufferStatus {
	return b.status
}

func waitCond(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRemoteClientBootstrapInvalidationPreventsStaleOverwrite(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	calls := 0

	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/bootstrap" {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header), Request: r}, nil
			}
			mu.Lock()
			calls++
			callNum := calls
			mu.Unlock()
			body := `{"ready":true,"hasModels":true,"agents":[{"id":"new","name":"New","model":"default"}]}`
			if callNum == 1 {
				body = `{"ready":true,"hasModels":true,"agents":[{"id":"stale","name":"Stale","model":"default"}]}`
				close(firstStarted)
				<-releaseFirst
			}
			hdr := make(http.Header)
			hdr.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		}),
	}

	c := NewRemoteClient("127.0.0.1:19999", "tok", WithHTTPClient(hc))
	firstRes := make(chan api.BootstrapState, 1)
	go func() {
		firstRes <- c.Bootstrap()
	}()
	<-firstStarted

	c.invalidateBootstrap()
	close(releaseFirst)
	got1 := <-firstRes
	if len(got1.Agents) != 1 || got1.Agents[0].ID != "stale" {
		t.Fatalf("first Bootstrap() = %+v, want stale", got1)
	}

	c.mu.Lock()
	valid := c.bootstrapValid
	c.mu.Unlock()
	if valid {
		t.Fatal("stale in-flight Bootstrap() must not set bootstrapValid=true after invalidateBootstrap()")
	}

	got2 := c.Bootstrap()
	if len(got2.Agents) != 1 || got2.Agents[0].ID != "new" {
		t.Fatalf("second Bootstrap() = %+v, want fresh 'new' agent", got2)
	}

	// Verify EventRoomState running flip also bumps bootstrapGen and blocks stale write-back.
	firstStarted = make(chan struct{})
	releaseFirst = make(chan struct{})
	mu.Lock()
	calls = 0
	mu.Unlock()
	c.invalidateBootstrap()
	go func() {
		firstRes <- c.Bootstrap()
	}()
	<-firstStarted
	c.applyEvent(api.GatewayEvent{
		Type:       api.EventRoomState,
		SessionKey: api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s1"},
		RoomState:  &api.RoomState{Running: true},
	})
	close(releaseFirst)
	<-firstRes
	c.mu.Lock()
	valid = c.bootstrapValid
	c.mu.Unlock()
	if valid {
		t.Fatal("stale in-flight Bootstrap() must not set bootstrapValid=true after EventRoomState running flip")
	}
}
