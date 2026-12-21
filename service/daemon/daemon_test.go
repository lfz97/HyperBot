package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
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

type fakeBackend struct {
	mu           sync.Mutex
	bootstrap    api.BootstrapState
	configState  api.ConfigState
	startup      map[string]api.StartupInfo
	skills       []api.SkillItem
	models       []api.ModelPreset
	modelFields  map[string]map[string]string
	imTypes      []api.IMTypeSpec
	imChannels   []api.IMChannelSummary
	imFields     map[string]map[string]string
	resumeItems  []api.ResumeItem
	globalNotice api.Notice
	rooms        map[api.SessionKey]*fakeRoom
	seq          uint64
	streams      map[uint64]chan api.GatewayEvent
	nextStreamID uint64
	goalErr      error
}

type fakeRoom struct {
	version uint64
	records []api.Record
	running bool
	notice  api.Notice
	todos   []api.TodoItem
	queued  []string
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		bootstrap: api.BootstrapState{
			State:  api.BootReady,
			Agents: []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: "gpt-test"}},
		},
		configState: api.ConfigState{
			State:  api.BootReady,
			Fields: map[string]string{api.ModelFieldPreset: "default", api.ModelFieldModel: "gpt-test"},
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
		streams:     make(map[uint64]chan api.GatewayEvent),
	}
}

func (b *fakeBackend) publishLocked(ev api.GatewayEvent) {
	b.seq++
	ev.Seq = b.seq
	for _, ch := range b.streams {
		select {
		case ch <- ev:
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

func (b *fakeBackend) SubscribeStream(buf int) (<-chan api.GatewayEvent, func()) {
	if buf <= 0 {
		buf = 64
	}
	ch := make(chan api.GatewayEvent, buf)
	b.mu.Lock()
	b.nextStreamID++
	id := b.nextStreamID
	b.streams[id] = ch
	b.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.mu.Lock()
			if c, ok := b.streams[id]; ok {
				delete(b.streams, id)
				close(c)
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
		return api.SessionSnapshot{Notice: b.globalNotice, GlobalNotice: b.globalNotice}
	}
	n := r.notice
	if b.globalNotice.SetAt.After(n.SetAt) {
		n = b.globalNotice
	}
	return api.SessionSnapshot{
		Version:      r.version,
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

func (b *fakeBackend) Version(key api.SessionKey) uint64 {
	return b.SessionSnapshot(key).Version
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
	r.version++
	rec := api.Record{Type: api.RecUser, Text: line}
	r.records = append(r.records, rec)
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: key,
		Version:    r.version,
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
	r.version++
	rec := api.Record{Type: api.RecMessage, Msg: &api.Message{Role: "assistant", Content: text}}
	r.records = append(r.records, rec)
	r.running = false
	b.publishLocked(api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: key,
		Version:    r.version,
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
	r.version++
	r.records = []api.Record{{Type: api.RecSlash, Cmd: "new"}}
	r.queued = nil
	r.notice = api.Notice{Kind: api.NoticeNewConversation, SetAt: time.Now()}
	n := r.notice
	b.publishLocked(api.GatewayEvent{Type: api.EventRoomState, SessionKey: key, Version: r.version, RoomState: &api.RoomState{Reset: true}})
	b.publishLocked(api.GatewayEvent{Type: api.EventNotice, SessionKey: key, Notice: &n})
	return true
}

func (b *fakeBackend) ClearRecords(key api.SessionKey) bool {
	key = key.Normalize()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roomLocked(key)
	r.version++
	r.records = nil
	r.notice = api.Notice{Kind: api.NoticeClear, SetAt: time.Now()}
	n := r.notice
	b.publishLocked(api.GatewayEvent{Type: api.EventRoomState, SessionKey: key, Version: r.version, RoomState: &api.RoomState{Reset: true}})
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
	r.version++
	r.records = []api.Record{{Type: api.RecUser, Text: "restored from history"}}
	r.todos = []api.TodoItem{{Content: "restored todo", Status: api.TodoPending}}
	r.notice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeResumed, SetAt: time.Now()}
	b.publishLocked(api.GatewayEvent{Type: api.EventRoomState, SessionKey: key, Version: r.version, RoomState: &api.RoomState{Reset: true}})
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

func (b *fakeBackend) ConfigState(string) api.ConfigState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.configState
}

func (b *fakeBackend) UpdateConfig(_ string, vals map[string]string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if vals[api.ModelFieldAPIKey] == "" {
		return errors.New("apikey is required")
	}
	b.bootstrap.State = api.BootReady
	b.configState.State = api.BootReady
	b.publishLocked(api.GatewayEvent{Type: api.EventCatalog})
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

func (b *fakeBackend) SaveModelPreset(_, preset string, vals map[string]string, _ bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.modelFields[preset] = vals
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
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeIMBound, Params: map[string]string{"agent": agentID, "name": name}, SetAt: time.Now()}
	return nil
}

func (b *fakeBackend) UnbindIMChannel(agentID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeIMUnbound, Params: map[string]string{"agent": agentID}, SetAt: time.Now()}
	return nil
}

func (b *fakeBackend) SaveIMChannel(_, name string, vals map[string]string, _ bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.imFields[name] = vals
	return nil
}

func (b *fakeBackend) DeleteIMChannel(name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.imFields, name)
	return nil
}

func (b *fakeBackend) Reload(agentID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.globalNotice = api.Notice{Kind: api.NoticeSuccess, Code: api.NoticeCodeAgentReloaded, Params: map[string]string{"id": agentID}, SetAt: time.Now()}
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

func TestDaemonInfoLifecycleAndDirectHTTPClient(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:7890")

	hc := NewDirectHTTPClient(time.Second)
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("NewDirectHTTPClient must set Transport.Proxy=nil to bypass proxy env vars")
	}

	token, err := GenerateToken()
	if err != nil || len(token) != 64 {
		t.Fatalf("GenerateToken = (%q, %v)", token, err)
	}

	path := filepath.Join(t.TempDir(), ".hyperbot", DefaultDaemonFile)
	want := DaemonInfo{
		PID:       4321,
		Addr:      "127.0.0.1:18789",
		Token:     token,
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
	if got.PID != want.PID || got.Addr != want.Addr || got.Token != want.Token {
		t.Fatalf("ReadDaemonInfo = %+v, want %+v", got, want)
	}

	// Token 不匹配时不删除。
	if err := RemoveDaemonInfoIfMatch(path, "wrong-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("mismatched token must not remove daemon.json: %v", err)
	}

	// Token 匹配时删除。
	if err := RemoveDaemonInfoIfMatch(path, token); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("matched token must remove daemon.json, stat err=%v", err)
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
	if err := c1.UpdateConfig("", map[string]string{}); err == nil || err.Error() != "apikey is required" {
		t.Fatalf("UpdateConfig error = %v", err)
	}
	if err := c1.UpdateConfig("", map[string]string{api.ModelFieldAPIKey: "sk-ok"}); err != nil {
		t.Fatalf("UpdateConfig valid: %v", err)
	}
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
	if cs := c1.ConfigState("main"); cs.State != api.BootReady {
		t.Fatalf("ConfigState = %+v", cs)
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
