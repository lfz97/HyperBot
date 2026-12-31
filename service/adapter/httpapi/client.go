package httpapi

import (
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
	"time"

	"HyperBot/service/api"
)

const (
	defaultRequestTimeout   = 15 * time.Second
	bootstrapCacheTTL       = 250 * time.Millisecond
	defaultMaxResponseBytes = 8 << 20
)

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
			c.sseLivenessTimeout = d
		}
	}
}

// RemoteClient 通过 HTTP REST + SSE 实现 api.Client，供纯客户端 TUI 连接常驻 Daemon。
// TUI 30ms 高频轮询的房间只读方法全部命中内存镜像缓存；SSE 流按 userID 过滤并按单调 Seq 实时推送增量事件，
// 断线重连、心跳超时或收到服务端缓冲溢出触发的 EventResync 时自动标记重水合，消除丢包与旧快照回写竞态。
type RemoteClient struct {
	baseURL            string
	token              string
	userID             string
	sseLivenessTimeout time.Duration
	httpClient         *http.Client
	streamClient       *http.Client

	mu               sync.Mutex
	rooms            map[api.SessionKey]*cachedRoom
	globalNotice     api.Notice
	globalSeq        uint64
	globalHydrated   bool
	globalRetryAfter time.Time
	resyncSeq        uint64
	bootstrap        api.BootstrapState
	bootstrapAt      time.Time
	bootstrapValid   bool
	bootstrapGen     uint64
	streamReady      chan struct{}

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

// Close 停止后台 SSE 同步协程并等待退出。
func (c *RemoteClient) Close() {
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		c.wg.Wait()
	})
}

func (c *RemoteClient) Bootstrap() api.BootstrapState {
	c.mu.Lock()
	if c.bootstrapValid && time.Since(c.bootstrapAt) < bootstrapCacheTTL {
		bs := c.bootstrap
		c.mu.Unlock()
		return bs
	}
	gen := c.bootstrapGen
	c.mu.Unlock()

	var bs api.BootstrapState
	if err := c.doJSON(http.MethodGet, "/v1/bootstrap", nil, &bs); err != nil {
		c.mu.Lock()
		cached := c.bootstrap
		c.mu.Unlock()
		return cached
	}
	c.mu.Lock()
	if c.bootstrapGen == gen {
		c.bootstrap = bs
		c.bootstrapAt = time.Now()
		c.bootstrapValid = true
	}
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

func (c *RemoteClient) DeferredCount(key api.SessionKey) int {
	if c.ensureRoom(key) == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rooms[key.Normalize()]; r != nil {
		return r.deferred
	}
	return 0
}

func (c *RemoteClient) RoomStatus(key api.SessionKey) api.RoomBufferStatus {
	key = key.Normalize()
	var status api.RoomBufferStatus
	if err := c.doJSON(http.MethodPost, "/v1/session/status", keyRequest{Key: key}, &status); err == nil {
		if !status.SessionKey.Valid() {
			status.SessionKey = key
		}
		return status
	}
	// 传输异常时优雅退回本地镜像缓存快照，避免 /status 弹窗空白。
	status.SessionKey = key
	status.ActivePhase = api.TurnPhaseIdle
	c.mu.Lock()
	if r := c.rooms[key]; r != nil {
		status.Running = r.running
		if r.running {
			status.ActivePhase = api.TurnPhaseWaitingModel
		}
		status.Queued = slices.Clone(r.queued)
		if r.deferred > 0 {
			status.Deferred = make([]string, r.deferred)
			for i := range status.Deferred {
				status.Deferred[i] = "(cached pending)"
			}
		}
	}
	c.mu.Unlock()
	return status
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

func (c *RemoteClient) SaveModelPreset(agentID, preset string, fields map[string]string, isNew bool) error {
	err := c.doJSON(http.MethodPost, "/v1/models/save", savePresetRequest{
		AgentID: agentID,
		Preset:  preset,
		Fields:  fields,
		IsNew:   isNew,
	}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) DeleteModelPreset(preset string) error {
	err := c.doJSON(http.MethodPost, "/v1/models/delete", deleteModelPresetRequest{Preset: preset}, nil)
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

func (c *RemoteClient) SaveIMChannel(agentID, name string, fields map[string]string, isNew bool) error {
	err := c.doJSON(http.MethodPost, "/v1/im/save", saveIMChannelRequest{
		AgentID: agentID,
		Name:    name,
		Fields:  fields,
		IsNew:   isNew,
	}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) DeleteIMChannel(name string) error {
	err := c.doJSON(http.MethodPost, "/v1/im/delete", deleteIMChannelRequest{Name: name}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) IMRoutes() []api.IMRoute {
	var resp imRoutesResponse
	if err := c.doJSON(http.MethodGet, "/v1/im/routes", nil, &resp); err != nil {
		return nil
	}
	return resp.Routes
}

func (c *RemoteClient) SaveIMRoute(route api.IMRoute) error {
	err := c.doJSON(http.MethodPost, "/v1/im/routes/save", route, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) DeleteIMRoute(channel, chatType, peerID string) error {
	err := c.doJSON(http.MethodPost, "/v1/im/routes/delete", deleteIMRouteRequest{
		Channel:  channel,
		ChatType: chatType,
		PeerID:   peerID,
	}, nil)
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
	if err := c.doJSON(http.MethodPost, "/v1/agents", createAgentRequest{Name: name}, &resp); err != nil {
		c.refreshGlobalNotice()
		return "", err
	}
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return resp.ID, nil
}

func (c *RemoteClient) DeleteAgent(agentID string) error {
	err := c.doJSON(http.MethodPost, "/v1/agents/delete", agentRequest{AgentID: agentID}, nil)
	c.invalidateBootstrap()
	c.refreshGlobalNotice()
	return err
}

func (c *RemoteClient) doJSON(method, path string, reqBody, respBody any) error {
	return c.doJSONLimit(method, path, reqBody, respBody, defaultMaxResponseBytes)
}

func (c *RemoteClient) doJSONLimit(method, path string, reqBody, respBody any, maxBytes int64) error {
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

	var rawResp []byte
	if maxBytes > 0 {
		rawResp, err = io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err == nil && int64(len(rawResp)) > maxBytes {
			return fmt.Errorf("response body exceeded %d-byte limit for %s", maxBytes, path)
		}
	} else {
		rawResp, err = io.ReadAll(resp.Body)
	}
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
