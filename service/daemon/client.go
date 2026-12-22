package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

const (
	defaultRequestTimeout     = 15 * time.Second
	defaultSSELivenessTimeout = 3 * sseKeepaliveInterval // 45s：超过 3 个服务端心跳周期无任何数据即判定半开断链并重连
	bootstrapCacheTTL         = 250 * time.Millisecond
	sseReconnectInitDelay     = 100 * time.Millisecond
	sseReconnectMaxDelay      = 2 * time.Second
	maxHydrateAttempts        = 3
)

type cachedRoom struct {
	hydrated   bool
	seq        uint64 // 已完整反映到本房间所有字段的最新事件/快照序列号
	maxSeenSeq uint64 // SSE 上针对本房间观察到的最大 Seq（含未水合窗口），用于检测快照落后
	records    []api.Record
	running    bool
	notice     api.Notice
	todos      []api.TodoItem
	queued     []string
}

// ClientOption 配置 RemoteClient。
type ClientOption func(*RemoteClient)

// WithHTTPClient 注入自定义 HTTP 客户端（用于测试中直接绑定内存 RoundTripper）。
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *RemoteClient) {
		if hc != nil {
			c.httpClient = hc
			copied := *hc
			copied.Timeout = 0
			c.streamClient = &copied
		}
	}
}

// WithUserID 绑定客户端用户标识，使服务端 SSE 事件流仅推送全局事件与该 userID 归属会话的事件。
func WithUserID(userID string) ClientOption {
	return func(c *RemoteClient) {
		c.userID = strings.TrimSpace(userID)
	}
}

// WithSSELivenessTimeout 设置 SSE 流活性看门狗超时（超过该时长未收到任何事件或心跳即主动断开重连）。
func WithSSELivenessTimeout(d time.Duration) ClientOption {
	return func(c *RemoteClient) {
		if d > 0 {
			c.sseReadTimeout = d
		}
	}
}

// RemoteClient 通过 HTTP REST + SSE 实现 api.Client，供纯客户端 TUI 连接常驻 Daemon。
// TUI 30ms 高频轮询的房间只读方法全部命中内存镜像缓存；SSE 流按 userID 过滤并按单调 Seq 实时推送增量事件，
// 断线重连、心跳超时或收到服务端缓冲溢出触发的 EventResync 时自动标记重水合，消除丢包与旧快照回写竞态。
type RemoteClient struct {
	baseURL        string
	token          string
	userID         string
	sseReadTimeout time.Duration
	httpClient     *http.Client
	streamClient   *http.Client

	mu             sync.Mutex
	rooms          map[api.SessionKey]*cachedRoom
	globalNotice   api.Notice
	globalSeq      uint64
	globalHydrated bool
	resyncSeq      uint64
	bootstrap      api.BootstrapState
	bootstrapAt    time.Time
	bootstrapValid bool
	streamReady    chan struct{}

	startOnce sync.Once
	closeOnce sync.Once
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

var _ api.Client = (*RemoteClient)(nil)

// NewRemoteClient 构造连接指定地址与令牌的远程 api.Client。
func NewRemoteClient(addr, token string, opts ...ClientOption) *RemoteClient {
	c := &RemoteClient{
		baseURL:      normalizeBaseURL(addr),
		token:        strings.TrimSpace(token),
		httpClient:   NewDirectHTTPClient(defaultRequestTimeout),
		streamClient: NewDirectHTTPClient(0),
		rooms:        make(map[api.SessionKey]*cachedRoom),
		streamReady:  make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Start 启动后台 SSE 事件同步协程。可安全在未调用 Start 的单步测试中仅走按需 HTTP 快照。
func (c *RemoteClient) Start(ctx context.Context) {
	c.startOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		runCtx, cancel := context.WithCancel(ctx)
		c.cancel = cancel
		c.wg.Add(1)
		go c.runEventLoop(runCtx)
	})
}

// WaitStreamReady 等待后台 SSE 流首次连通（主要用于测试同步）。
func (c *RemoteClient) WaitStreamReady(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-c.streamReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close 停止后台 SSE 同步协程并等待退出。
func (c *RemoteClient) Close() {
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		c.wg.Wait()
	})
}

func (c *RemoteClient) signalStreamReady() {
	c.mu.Lock()
	select {
	case <-c.streamReady:
	default:
		close(c.streamReady)
	}
	c.mu.Unlock()
}

func (c *RemoteClient) runEventLoop(ctx context.Context) {
	defer c.wg.Done()
	delay := sseReconnectInitDelay
	firstAttempt := true

	for {
		if ctx.Err() != nil {
			return
		}
		connected, err := c.consumeSSE(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			delay = sseReconnectInitDelay
			// 断线重连后清空水合标记，保证后续读取重新拉取最新快照，不丢失断线期间的事件。
			c.markAllUnhydrated()
			logx.TUI().Warnf("sse disconnected (will reconnect in %s): addr=%s err=%v", delay, c.baseURL, err)
		} else {
			if firstAttempt {
				firstAttempt = false
			}
			logx.TUI().Warnf("sse connect failed (retry in %s): addr=%s err=%v", delay, c.baseURL, err)
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay *= 2
		if delay > sseReconnectMaxDelay {
			delay = sseReconnectMaxDelay
		}
	}
}

func (c *RemoteClient) consumeSSE(ctx context.Context) (bool, error) {
	eventsURL := c.baseURL + "/v1/events"
	if c.userID != "" {
		q := url.Values{}
		q.Set("userId", c.userID)
		eventsURL += "?" + q.Encode()
	}

	timeout := c.sseReadTimeout
	if timeout <= 0 {
		timeout = defaultSSELivenessTimeout
	}
	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()

	handshakeTimer := time.AfterFunc(timeout, reqCancel)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, eventsURL, nil)
	if err != nil {
		handshakeTimer.Stop()
		return false, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.streamClient.Do(req)
	handshakeTimer.Stop()
	if err != nil {
		return false, err
	}
	var closeBodyOnce sync.Once
	closeBody := func() {
		closeBodyOnce.Do(func() { _ = resp.Body.Close() })
	}
	defer closeBody()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("SSE HTTP %d", resp.StatusCode)
	}
	logx.TUI().Infof("sse connected: addr=%s user=%q", c.baseURL, c.userID)
	c.signalStreamReady()

	var timedOut atomic.Bool
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	watchDone := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-reqCtx.Done():
				return
			case <-timer.C:
				idle := time.Since(time.Unix(0, lastActivity.Load()))
				if idle >= timeout {
					timedOut.Store(true)
					reqCancel()
					closeBody()
					return
				}
				timer.Reset(timeout - idle)
			}
		}
	}()
	defer func() {
		close(watchDone)
		<-watchExited
	}()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var dataLines []string
	flushEvent := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var ev api.GatewayEvent
		if err := json.Unmarshal([]byte(payload), &ev); err == nil {
			c.applyEvent(ev)
		}
	}

	for scanner.Scan() {
		lastActivity.Store(time.Now().UnixNano())
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			flushEvent()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flushEvent()
	if timedOut.Load() {
		return true, errors.New("SSE heartbeat timeout")
	}
	return true, scanner.Err()
}

func (c *RemoteClient) markAllUnhydratedLocked() {
	for _, r := range c.rooms {
		r.hydrated = false
		r.seq = 0
		r.maxSeenSeq = 0
	}
	c.globalHydrated = false
	c.globalSeq = 0
	c.bootstrapValid = false
}

func (c *RemoteClient) markAllUnhydrated() {
	c.mu.Lock()
	c.markAllUnhydratedLocked()
	c.resyncSeq = 0
	c.mu.Unlock()
}

func (c *RemoteClient) invalidateBootstrap() {
	c.mu.Lock()
	c.bootstrapValid = false
	c.mu.Unlock()
}

func (c *RemoteClient) getOrCreateRoomLocked(key api.SessionKey) *cachedRoom {
	r := c.rooms[key]
	if r == nil {
		r = &cachedRoom{}
		c.rooms[key] = r
	}
	return r
}

func (c *RemoteClient) applyEvent(ev api.GatewayEvent) {
	if ev.Type == api.EventResync {
		logx.TUI().Warnf("sse received EventResync: seq=%d", ev.Seq)
	}
	key := ev.SessionKey.Normalize()

	c.mu.Lock()
	defer c.mu.Unlock()

	switch ev.Type {
	case api.EventResync:
		// 服务端该连接缓冲溢出并已排空旧事件：作废全部房间与全局水合标记以触发快照自愈，
		// 同时记录 resyncSeq 防止并发在途的旧快照在 EventResync 后错误置位 hydrated。
		c.markAllUnhydratedLocked()
		if ev.Seq > c.resyncSeq {
			c.resyncSeq = ev.Seq
		}
		return

	case api.EventCatalog:
		c.bootstrapValid = false

	case api.EventNotice:
		if ev.Notice == nil {
			return
		}
		n := *ev.Notice
		if key.SessionID == "" {
			if ev.Seq == 0 || ev.Seq > c.globalSeq {
				c.globalNotice = n
				if ev.Seq > c.globalSeq {
					c.globalSeq = ev.Seq
				}
			}
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.notice = n
		if r.hydrated && ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventRecord:
		if key.SessionID == "" || ev.Record == nil {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if !r.hydrated {
			return
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.records, _ = api.AppendRecord(r.records, *ev.Record)
		if ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventDiscardDeltas:
		if key.SessionID == "" {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if !r.hydrated {
			return
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.records, _ = api.DiscardTrailingDeltas(r.records)
		if ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventTodo:
		if key.SessionID == "" {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if !r.hydrated {
			return
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.todos = slices.Clone(ev.Todos)
		if ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventRoomState:
		if key.SessionID == "" || ev.RoomState == nil {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		if ev.RoomState.Reset {
			// 重置/恢复会改写整份记录列表，标记待重新水合以确保与服务端一致。
			r.hydrated = false
		}
		if r.running != ev.RoomState.Running {
			c.bootstrapValid = false
		}
		r.running = ev.RoomState.Running
		r.queued = slices.Clone(ev.RoomState.Queued)
		if r.hydrated && ev.Seq > r.seq {
			r.seq = ev.Seq
		}
	}
}

func (c *RemoteClient) ensureRoom(key api.SessionKey) *cachedRoom {
	key = key.Normalize()
	if !key.Valid() {
		return nil
	}
	c.mu.Lock()
	r := c.rooms[key]
	hydrated := r != nil && r.hydrated
	c.mu.Unlock()
	if hydrated {
		return r
	}
	return c.refreshRoomSnapshot(key)
}

func (c *RemoteClient) refreshRoomSnapshot(key api.SessionKey) *cachedRoom {
	key = key.Normalize()
	if !key.Valid() {
		return nil
	}
	var lastRoom *cachedRoom
	for attempt := 0; attempt < maxHydrateAttempts; attempt++ {
		var snap api.SessionSnapshot
		if err := c.doJSON(http.MethodPost, "/v1/session/snapshot", keyRequest{Key: key}, &snap); err != nil {
			return lastRoom
		}

		c.mu.Lock()
		if snap.Seq > c.globalSeq || (snap.Seq == c.globalSeq && snap.GlobalNotice.SetAt.After(c.globalNotice.SetAt)) {
			c.globalNotice = snap.GlobalNotice
			if snap.Seq > c.globalSeq {
				c.globalSeq = snap.Seq
			}
		}
		if snap.Seq >= c.resyncSeq {
			c.globalHydrated = true
		}

		r := c.getOrCreateRoomLocked(key)
		lastRoom = r
		// 已水合且本地已应用相同或更新 Seq 的 SSE 状态时，丢弃旧快照以防覆盖最新的 running/queued/todos。
		if r.hydrated && snap.Seq > 0 && snap.Seq <= r.seq {
			c.mu.Unlock()
			return r
		}
		minRequiredSeq := r.maxSeenSeq
		if c.resyncSeq > minRequiredSeq {
			minRequiredSeq = c.resyncSeq
		}
		// 若未水合窗口内已观察到更新的 SSE 事件或 EventResync，先应用较新快照但不置 hydrated，重试拉取对齐。
		missedNewerSSE := !r.hydrated && minRequiredSeq > snap.Seq
		if !missedNewerSSE || snap.Seq >= r.seq {
			r.records = slices.Clone(snap.Records)
			r.seq = snap.Seq
			r.running = snap.RunState.Running
			r.notice = snap.Notice
			r.todos = slices.Clone(snap.Todos)
			r.queued = slices.Clone(snap.Queued)
		}
		if !missedNewerSSE {
			r.hydrated = true
			c.mu.Unlock()
			return r
		}
		c.mu.Unlock()
	}
	return lastRoom
}

func (c *RemoteClient) refreshGlobalNotice() {
	var snap api.SessionSnapshot
	if err := c.doJSON(http.MethodPost, "/v1/session/snapshot", keyRequest{}, &snap); err != nil {
		return
	}
	c.mu.Lock()
	if snap.Seq > c.globalSeq || (snap.Seq == c.globalSeq && snap.GlobalNotice.SetAt.After(c.globalNotice.SetAt)) {
		c.globalNotice = snap.GlobalNotice
		if snap.Seq > c.globalSeq {
			c.globalSeq = snap.Seq
		}
	}
	if snap.Seq >= c.resyncSeq {
		c.globalHydrated = true
	}
	c.mu.Unlock()
}

func (c *RemoteClient) ensureGlobalNotice() {
	c.mu.Lock()
	hydrated := c.globalHydrated
	c.mu.Unlock()
	if !hydrated {
		c.refreshGlobalNotice()
	}
}

func (c *RemoteClient) Bootstrap() api.BootstrapState {
	c.mu.Lock()
	if c.bootstrapValid && time.Since(c.bootstrapAt) < bootstrapCacheTTL {
		bs := c.bootstrap
		c.mu.Unlock()
		return bs
	}
	c.mu.Unlock()

	var bs api.BootstrapState
	if err := c.doJSON(http.MethodGet, "/v1/bootstrap", nil, &bs); err != nil {
		c.mu.Lock()
		cached := c.bootstrap
		c.mu.Unlock()
		return cached
	}
	c.mu.Lock()
	c.bootstrap = bs
	c.bootstrapAt = time.Now()
	c.bootstrapValid = true
	c.mu.Unlock()
	return bs
}

func (c *RemoteClient) Records(key api.SessionKey) []api.Record {
	if c.ensureRoom(key) == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rooms[key.Normalize()]; r != nil {
		return slices.Clone(r.records)
	}
	return nil
}

func (c *RemoteClient) RunState(key api.SessionKey) api.RunState {
	if c.ensureRoom(key) == nil {
		return api.RunState{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rooms[key.Normalize()]; r != nil {
		return api.RunState{Running: r.running}
	}
	return api.RunState{}
}

func (c *RemoteClient) Notice(key api.SessionKey) api.Notice {
	key = key.Normalize()
	if key.Valid() {
		c.ensureRoom(key)
	} else {
		c.ensureGlobalNotice()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var n api.Notice
	if r := c.rooms[key]; r != nil {
		n = r.notice
	}
	if c.globalNotice.SetAt.After(n.SetAt) {
		n = c.globalNotice
	}
	return n
}

func (c *RemoteClient) Todo(key api.SessionKey) []api.TodoItem {
	if c.ensureRoom(key) == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rooms[key.Normalize()]; r != nil {
		return slices.Clone(r.todos)
	}
	return nil
}

func (c *RemoteClient) Queued(key api.SessionKey) []string {
	if c.ensureRoom(key) == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rooms[key.Normalize()]; r != nil {
		return slices.Clone(r.queued)
	}
	return nil
}

func (c *RemoteClient) StartupInfo(agentID, sessionID string) (api.StartupInfo, bool) {
	q := url.Values{}
	q.Set("agentId", agentID)
	q.Set("sessionId", sessionID)
	var resp startupInfoResponse
	if err := c.doJSON(http.MethodGet, "/v1/startup-info?"+q.Encode(), nil, &resp); err != nil {
		return api.StartupInfo{}, false
	}
	return resp.Info, resp.Ready
}

func (c *RemoteClient) SkillItems(agentID string) []api.SkillItem {
	q := url.Values{}
	q.Set("agentId", agentID)
	var resp skillsResponse
	if err := c.doJSON(http.MethodGet, "/v1/skills?"+q.Encode(), nil, &resp); err != nil {
		return nil
	}
	return resp.Items
}

func (c *RemoteClient) SubmitInput(key api.SessionKey, line string) bool {
	var resp okResponse
	if err := c.doJSON(http.MethodPost, "/v1/session/submit", submitRequest{Key: key, Line: line}, &resp); err != nil {
		return false
	}
	c.refreshRoomSnapshot(key)
	c.invalidateBootstrap()
	return resp.OK
}

func (c *RemoteClient) PopLastQueued(key api.SessionKey) (string, bool) {
	var resp popQueueResponse
	if err := c.doJSON(http.MethodPost, "/v1/session/queue/pop", keyRequest{Key: key}, &resp); err != nil {
		return "", false
	}
	c.refreshRoomSnapshot(key)
	return resp.Text, resp.OK
}

func (c *RemoteClient) DrainQueued(key api.SessionKey) []string {
	var resp itemsResponse
	if err := c.doJSON(http.MethodPost, "/v1/session/queue/drain", keyRequest{Key: key}, &resp); err != nil {
		return nil
	}
	if len(resp.Items) > 0 {
		c.refreshRoomSnapshot(key)
	}
	return resp.Items
}

func (c *RemoteClient) InterruptAndDrainQueued(key api.SessionKey) ([]string, bool) {
	var resp interruptResponse
	if err := c.doJSON(http.MethodPost, "/v1/session/interrupt", keyRequest{Key: key}, &resp); err != nil {
		return nil, false
	}
	c.refreshRoomSnapshot(key)
	c.invalidateBootstrap()
	return resp.Recalled, resp.Interrupted
}

func (c *RemoteClient) NewSession(key api.SessionKey) bool {
	var resp okResponse
	if err := c.doJSON(http.MethodPost, "/v1/session/new", keyRequest{Key: key}, &resp); err != nil {
		return false
	}
	c.refreshRoomSnapshot(key)
	return resp.OK
}

func (c *RemoteClient) ClearRecords(key api.SessionKey) bool {
	var resp okResponse
	if err := c.doJSON(http.MethodPost, "/v1/session/clear", keyRequest{Key: key}, &resp); err != nil {
		return false
	}
	c.refreshRoomSnapshot(key)
	return resp.OK
}

func (c *RemoteClient) ListResumeItems(key api.SessionKey, allWorkspaces bool) []api.ResumeItem {
	var resp resumeListResponse
	if err := c.doJSON(http.MethodPost, "/v1/session/resume-list", resumeListRequest{
		Key:           key,
		AllWorkspaces: allWorkspaces,
	}, &resp); err != nil {
		return nil
	}
	if resp.Notice.Kind != "" && resp.Notice.Kind != api.NoticeNone {
		norm := key.Normalize()
		c.mu.Lock()
		if norm.SessionID == "" {
			if resp.Notice.SetAt.After(c.globalNotice.SetAt) {
				c.globalNotice = resp.Notice
			}
		} else {
			r := c.getOrCreateRoomLocked(norm)
			if resp.Notice.SetAt.After(r.notice.SetAt) {
				r.notice = resp.Notice
			}
		}
		c.mu.Unlock()
	}
	return resp.Items
}

func (c *RemoteClient) CheckoutSession(key api.SessionKey) error {
	err := c.doJSON(http.MethodPost, "/v1/session/checkout", keyRequest{Key: key}, nil)
	if key.Normalize().Valid() {
		c.refreshRoomSnapshot(key)
	} else {
		c.refreshGlobalNotice()
	}
	return err
}

func (c *RemoteClient) StartGoal(key api.SessionKey, objective string) error {
	err := c.doJSON(http.MethodPost, "/v1/session/goal", goalRequest{Key: key, Objective: objective}, nil)
	if key.Normalize().Valid() {
		c.refreshRoomSnapshot(key)
	} else {
		c.refreshGlobalNotice()
	}
	return err
}

func (c *RemoteClient) ConfigState(agentID string) api.ConfigState {
	q := url.Values{}
	q.Set("agentId", agentID)
	var cs api.ConfigState
	_ = c.doJSON(http.MethodGet, "/v1/config?"+q.Encode(), nil, &cs)
	return cs
}

func (c *RemoteClient) UpdateConfig(agentID string, vals map[string]string) error {
	err := c.doJSON(http.MethodPost, "/v1/config", agentValsRequest{AgentID: agentID, Vals: vals}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) Models(agentID string) []api.ModelPreset {
	q := url.Values{}
	q.Set("agentId", agentID)
	var resp modelsResponse
	if err := c.doJSON(http.MethodGet, "/v1/models?"+q.Encode(), nil, &resp); err != nil {
		return nil
	}
	return resp.Models
}

func (c *RemoteClient) ModelPresetFields(preset string) (map[string]string, bool) {
	q := url.Values{}
	q.Set("preset", preset)
	var resp fieldsResponse
	if err := c.doJSON(http.MethodGet, "/v1/model-fields?"+q.Encode(), nil, &resp); err != nil {
		return nil, false
	}
	return resp.Fields, resp.Found
}

func (c *RemoteClient) SwitchModel(agentID, preset string) error {
	err := c.doJSON(http.MethodPost, "/v1/models/switch", agentPresetRequest{AgentID: agentID, Preset: preset}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) SaveModelPreset(agentID, preset string, vals map[string]string, isNew bool) error {
	err := c.doJSON(http.MethodPost, "/v1/models/save", savePresetRequest{
		AgentID: agentID,
		Preset:  preset,
		Vals:    vals,
		IsNew:   isNew,
	}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) IMTypes() []api.IMTypeSpec {
	var resp imTypesResponse
	if err := c.doJSON(http.MethodGet, "/v1/im/types", nil, &resp); err != nil {
		return nil
	}
	return resp.Types
}

func (c *RemoteClient) IMChannels(agentID string) []api.IMChannelSummary {
	q := url.Values{}
	q.Set("agentId", agentID)
	var resp imChannelsResponse
	if err := c.doJSON(http.MethodGet, "/v1/im/channels?"+q.Encode(), nil, &resp); err != nil {
		return nil
	}
	return resp.Channels
}

func (c *RemoteClient) IMChannelFields(name string) (map[string]string, bool) {
	q := url.Values{}
	q.Set("name", name)
	var resp fieldsResponse
	if err := c.doJSON(http.MethodGet, "/v1/im/channel-fields?"+q.Encode(), nil, &resp); err != nil {
		return nil, false
	}
	return resp.Fields, resp.Found
}

func (c *RemoteClient) BindIMChannel(agentID, name string) error {
	err := c.doJSON(http.MethodPost, "/v1/im/bind", agentNameRequest{AgentID: agentID, Name: name}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) UnbindIMChannel(agentID string) error {
	err := c.doJSON(http.MethodPost, "/v1/im/unbind", agentRequest{AgentID: agentID}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) SaveIMChannel(agentID, name string, vals map[string]string, isNew bool) error {
	err := c.doJSON(http.MethodPost, "/v1/im/save", saveNamedValsRequest{
		AgentID: agentID,
		Name:    name,
		Vals:    vals,
		IsNew:   isNew,
	}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) DeleteIMChannel(name string) error {
	err := c.doJSON(http.MethodPost, "/v1/im/delete", nameRequest{Name: name}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) Reload(agentID string) error {
	err := c.doJSON(http.MethodPost, "/v1/reload", agentRequest{AgentID: agentID}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) CreateAgent(name string) (string, error) {
	var resp createAgentResponse
	if err := c.doJSON(http.MethodPost, "/v1/agents", nameRequest{Name: name}, &resp); err != nil {
		c.refreshGlobalNotice()
		return "", err
	}
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return resp.ID, nil
}

func (c *RemoteClient) doJSON(method, path string, reqBody, respBody any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		var errDoc errorResponse
		if json.Unmarshal(rawResp, &errDoc) == nil && strings.TrimSpace(errDoc.Error) != "" {
			return errors.New(strings.TrimSpace(errDoc.Error))
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	if respBody != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respBody); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}
