package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/logx"
)

const (
	sseKeepaliveInterval   = 15 * time.Second
	sseStreamBufferSize    = 4096
	slowHTTPRequestLatency = 500 * time.Millisecond
)

func init() {
	gin.SetMode(gin.ReleaseMode)
}

// Backend 定义 HTTP+SSE 适配器所需的后端控制面最小契约。
type Backend interface {
	api.Client
	SessionSnapshot(key api.SessionKey) api.SessionSnapshot
	SubscribeStream(userID string, buf int) (<-chan api.GatewayEvent, func())
}

// Server 将 Backend 暴露为带 Bearer 鉴权的本机 HTTP REST + SSE 适配器，并实现 adapter.Adapter。
type Server struct {
	backend Backend
	token   string

	mu   sync.Mutex
	addr string
	ln   net.Listener
}

var _ adapter.Adapter = (*Server)(nil)

// NewServer 构造 HTTP+SSE 适配器服务端。
func NewServer(backend Backend, token string) *Server {
	return &Server{
		backend: backend,
		token:   strings.TrimSpace(token),
	}
}

// Name 返回适配器名称。
func (s *Server) Name() string { return "http" }

// Handler 返回完整注册了鉴权与路由的 http.Handler。
func (s *Server) Handler() http.Handler {
	r := gin.New()
	r.Use(s.accessLogMiddleware())
	r.Use(gin.CustomRecoveryWithWriter(logx.RecoveryWriter(), func(c *gin.Context, recovered any) {
		logx.Daemon().Errorf("http panic recovered: method=%s path=%s remote=%s panic=%v",
			c.Request.Method, c.Request.URL.Path, c.ClientIP(), recovered)
		c.AbortWithStatusJSON(http.StatusInternalServerError, errorResponse{Error: "internal server error"})
	}))

	v1 := r.Group("/v1", s.authMiddleware())
	v1.GET("/healthz", s.handleHealthz)
	v1.GET("/events", s.handleEvents)
	v1.GET("/bootstrap", s.handleBootstrap)
	v1.GET("/startup-info", s.handleStartupInfo)
	v1.GET("/skills", s.handleSkills)
	v1.GET("/models", s.handleModels)
	v1.GET("/model-fields", s.handleModelFields)
	v1.POST("/models/switch", s.handleSwitchModel)
	v1.POST("/models/save", s.handleSaveModelPreset)
	v1.POST("/models/delete", s.handleDeleteModelPreset)
	v1.GET("/im/types", s.handleIMTypes)
	v1.GET("/im/channels", s.handleIMChannels)
	v1.GET("/im/channel-fields", s.handleIMChannelFields)
	v1.POST("/im/bind", s.handleBindIMChannel)
	v1.POST("/im/unbind", s.handleUnbindIMChannel)
	v1.POST("/im/save", s.handleSaveIMChannel)
	v1.POST("/im/delete", s.handleDeleteIMChannel)
	v1.GET("/im/routes", s.handleIMRoutes)
	v1.POST("/im/routes/save", s.handleSaveIMRoute)
	v1.POST("/im/routes/delete", s.handleDeleteIMRoute)
	v1.POST("/reload", s.handleReload)
	v1.POST("/agents", s.handleCreateAgent)
	v1.POST("/agents/delete", s.handleDeleteAgent)
	v1.POST("/session/snapshot", s.handleSessionSnapshot)
	v1.POST("/session/status", s.handleSessionStatus)
	v1.POST("/session/submit", s.handleSessionSubmit)
	v1.POST("/session/queue/pop", s.handleQueuePop)
	v1.POST("/session/queue/drain", s.handleQueueDrain)
	v1.POST("/session/interrupt", s.handleInterrupt)
	v1.POST("/session/new", s.handleNewSession)
	v1.POST("/session/clear", s.handleClearRecords)
	v1.POST("/session/resume-list", s.handleResumeList)
	v1.POST("/session/checkout", s.handleCheckout)
	v1.POST("/session/goal", s.handleStartGoal)
	return r
}

func (s *Server) accessLogMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if path == "/v1/events" {
			c.Next()
			return
		}
		start := time.Now()
		c.Next()
		status := c.Writer.Status()
		latency := time.Since(start)
		method := c.Request.Method
		switch {
		case status >= http.StatusInternalServerError:
			logx.Daemon().Errorf("http %s %s status=%d latency=%s remote=%s", method, path, status, latency.Round(time.Millisecond), c.ClientIP())
		case status >= http.StatusBadRequest:
			logx.Daemon().Warnf("http %s %s status=%d latency=%s remote=%s", method, path, status, latency.Round(time.Millisecond), c.ClientIP())
		case latency >= slowHTTPRequestLatency:
			logx.Daemon().Warnf("http slow %s %s status=%d latency=%s remote=%s", method, path, status, latency.Round(time.Millisecond), c.ClientIP())
		case method != http.MethodGet && path != "/v1/session/snapshot":
			logx.Daemon().Infof("http %s %s status=%d latency=%s remote=%s", method, path, status, latency.Round(time.Millisecond), c.ClientIP())
		}
	}
}

// Bind 在指定地址（默认 adapter.DefaultHTTPAddr）同步打开 TCP 监听，返回实际绑定地址（支持 :0 随机端口），
// 供启动编排在调用 adapter.RunAll 之前完成端口冲突检查与 daemon.json 落盘。
func (s *Server) Bind(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = adapter.DefaultHTTPAddr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return s.ln.Addr().String(), nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	s.ln = ln
	s.addr = ln.Addr().String()
	return s.addr, nil
}

// Close 释放已通过 Bind 预绑定但尚未交给 Run 的监听器（可安全重复调用）。
func (s *Server) Close() error {
	s.mu.Lock()
	ln := s.ln
	s.ln = nil
	s.mu.Unlock()
	if ln == nil {
		return nil
	}
	return ln.Close()
}

// Run 作为 adapter.Adapter 阻塞运行 HTTP/SSE 服务直至 ctx 取消或监听异常退出。
// 若此前已调用 Bind，则直接复用预绑定监听器；否则按默认地址现场监听。
func (s *Server) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	ln := s.ln
	s.ln = nil
	addr := s.addr
	s.mu.Unlock()

	if ln == nil {
		if addr == "" {
			addr = adapter.DefaultHTTPAddr
		}
		var err error
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			return err
		}
	}

	httpSrv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}

	stopWatcher := make(chan struct{})
	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := httpSrv.Shutdown(shutCtx); err != nil {
				_ = httpSrv.Close()
			}
		case <-stopWatcher:
		}
	}()

	err := httpSrv.Serve(ln)
	close(stopWatcher)
	<-shutDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.token != "" {
			const prefix = "Bearer "
			auth := c.GetHeader("Authorization")
			if !strings.HasPrefix(auth, prefix) {
				c.AbortWithStatusJSON(http.StatusUnauthorized, errorResponse{Error: "unauthorized"})
				return
			}
			got := auth[len(prefix):]
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				c.AbortWithStatusJSON(http.StatusUnauthorized, errorResponse{Error: "unauthorized"})
				return
			}
		}
		c.Next()
	}
}

func (s *Server) handleHealthz(c *gin.Context) {
	bi := api.CurrentBuildInfo()
	resp := gin.H{
		"ok":      true,
		"version": bi.Version,
	}
	if bi.Commit != "" {
		resp["commit"] = bi.Commit
	}
	c.JSON(http.StatusOK, resp)
}

func (s *Server) handleEvents(c *gin.Context) {
	// 必须在写出响应头与 : connected 之前完成订阅，避免客户端连通后立即发起的事件丢失。
	// userId 为空时接收全部事件，非空时仅接收全局事件与该 userId 归属会话的事件。
	userID := strings.TrimSpace(c.Query("userId"))
	remote := c.ClientIP()
	started := time.Now()
	ch, unsub := s.backend.SubscribeStream(userID, sseStreamBufferSize)
	defer unsub()

	logx.Daemon().Infof("sse connected: user=%q remote=%s", userID, remote)
	reason := "done"
	defer func() {
		logx.Daemon().Infof("sse disconnected: user=%q remote=%s duration=%s reason=%s",
			userID, remote, time.Since(started).Round(time.Millisecond), reason)
	}()

	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	c.Writer.WriteHeaderNow()

	rc := http.NewResponseController(c.Writer)
	setWriteDeadline := func() {
		if err := rc.SetWriteDeadline(time.Now().Add(sseKeepaliveInterval)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			logx.Daemon().Warnf("sse set write deadline failed: user=%q remote=%s err=%v", userID, remote, err)
		}
	}

	setWriteDeadline()
	_, _ = io.WriteString(c.Writer, ": connected\n\n")
	c.Writer.Flush()

	ticker := time.NewTicker(sseKeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.Request.Context().Done():
			reason = "client_closed"
			return
		case ev, open := <-ch:
			if !open {
				reason = "bus_closed"
				return
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			setWriteDeadline()
			if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", data); err != nil {
				reason = fmt.Sprintf("write_err:%v", err)
				return
			}
			c.Writer.Flush()
		case <-ticker.C:
			setWriteDeadline()
			if _, err := io.WriteString(c.Writer, ": ping\n\n"); err != nil {
				reason = fmt.Sprintf("ping_err:%v", err)
				return
			}
			c.Writer.Flush()
		}
	}
}

func (s *Server) handleBootstrap(c *gin.Context) {
	c.JSON(http.StatusOK, s.backend.Bootstrap())
}

func (s *Server) handleStartupInfo(c *gin.Context) {
	agentID := c.Query("agentId")
	sessionID := c.Query("sessionId")
	info, ready := s.backend.StartupInfo(agentID, sessionID)
	c.JSON(http.StatusOK, startupInfoResponse{Ready: ready, Info: info})
}

func (s *Server) handleSkills(c *gin.Context) {
	items := s.backend.SkillItems(c.Query("agentId"))
	c.JSON(http.StatusOK, skillsResponse{Items: items})
}

func (s *Server) handleModels(c *gin.Context) {
	models := s.backend.Models(c.Query("agentId"))
	c.JSON(http.StatusOK, modelsResponse{Models: models})
}

func (s *Server) handleModelFields(c *gin.Context) {
	fields, found := s.backend.ModelPresetFields(c.Query("preset"))
	c.JSON(http.StatusOK, fieldsResponse{Found: found, Fields: fields})
}

func (s *Server) handleSwitchModel(c *gin.Context) {
	var req agentPresetRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.SwitchModel(req.AgentID, req.Preset); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleSaveModelPreset(c *gin.Context) {
	var req savePresetRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.SaveModelPreset(req.AgentID, req.Preset, req.Fields, req.IsNew); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleDeleteModelPreset(c *gin.Context) {
	var req deleteModelPresetRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.DeleteModelPreset(req.Preset); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleIMTypes(c *gin.Context) {
	c.JSON(http.StatusOK, imTypesResponse{Types: s.backend.IMTypes()})
}

func (s *Server) handleIMChannels(c *gin.Context) {
	channels := s.backend.IMChannels(c.Query("agentId"))
	c.JSON(http.StatusOK, imChannelsResponse{Channels: channels})
}

func (s *Server) handleIMChannelFields(c *gin.Context) {
	fields, found := s.backend.IMChannelFields(c.Query("name"))
	c.JSON(http.StatusOK, fieldsResponse{Found: found, Fields: fields})
}

func (s *Server) handleBindIMChannel(c *gin.Context) {
	var req agentNameRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.BindIMChannel(req.AgentID, req.Name); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleUnbindIMChannel(c *gin.Context) {
	var req agentRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.UnbindIMChannel(req.AgentID); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleSaveIMChannel(c *gin.Context) {
	var req saveIMChannelRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.SaveIMChannel(req.AgentID, req.Name, req.Fields, req.IsNew); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleDeleteIMChannel(c *gin.Context) {
	var req deleteIMChannelRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.DeleteIMChannel(req.Name); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleIMRoutes(c *gin.Context) {
	c.JSON(http.StatusOK, imRoutesResponse{Routes: s.backend.IMRoutes()})
}

func (s *Server) handleSaveIMRoute(c *gin.Context) {
	var req api.IMRoute
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.SaveIMRoute(req); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleDeleteIMRoute(c *gin.Context) {
	var req deleteIMRouteRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.DeleteIMRoute(req.Channel, req.ChatType, req.PeerID); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleReload(c *gin.Context) {
	var req agentRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.Reload(req.AgentID); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleCreateAgent(c *gin.Context) {
	var req createAgentRequest
	if !bindJSON(c, &req) {
		return
	}
	id, err := s.backend.CreateAgent(req.Name)
	if err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, createAgentResponse{ID: id})
}

func (s *Server) handleDeleteAgent(c *gin.Context) {
	var req agentRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.DeleteAgent(req.AgentID); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleSessionSnapshot(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	c.JSON(http.StatusOK, s.backend.SessionSnapshot(req.Key))
}

func (s *Server) handleSessionStatus(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	c.JSON(http.StatusOK, s.backend.RoomStatus(req.Key))
}

func (s *Server) handleSessionSubmit(c *gin.Context) {
	var req submitRequest
	if !bindJSON(c, &req) {
		return
	}
	ok := s.backend.SubmitInput(req.Key, req.Line)
	c.JSON(http.StatusOK, okResponse{OK: ok})
}

func (s *Server) handleQueuePop(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	text, ok := s.backend.PopLastQueued(req.Key)
	c.JSON(http.StatusOK, popQueueResponse{Text: text, OK: ok})
}

func (s *Server) handleQueueDrain(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	items := s.backend.DrainQueued(req.Key)
	c.JSON(http.StatusOK, itemsResponse{Items: items})
}

func (s *Server) handleInterrupt(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	recalled, interrupted := s.backend.InterruptAndDrainQueued(req.Key)
	c.JSON(http.StatusOK, interruptResponse{Recalled: recalled, Interrupted: interrupted})
}

func (s *Server) handleNewSession(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	ok := s.backend.NewSession(req.Key)
	c.JSON(http.StatusOK, okResponse{OK: ok})
}

func (s *Server) handleClearRecords(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	ok := s.backend.ClearRecords(req.Key)
	c.JSON(http.StatusOK, okResponse{OK: ok})
}

func (s *Server) handleResumeList(c *gin.Context) {
	var req resumeListRequest
	if !bindJSON(c, &req) {
		return
	}
	items := s.backend.ListResumeItems(req.Key, req.AllWorkspaces)
	notice := s.backend.Notice(req.Key)
	c.JSON(http.StatusOK, resumeListResponse{Items: items, Notice: notice})
}

func (s *Server) handleCheckout(c *gin.Context) {
	var req keyRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.CheckoutSession(req.Key); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleStartGoal(c *gin.Context) {
	var req goalRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.backend.StartGoal(req.Key, req.Objective); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, okResponse{OK: true})
}

type errorResponse struct {
	Error string `json:"error"`
}

type okResponse struct {
	OK bool `json:"ok"`
}

type keyRequest struct {
	Key api.SessionKey `json:"key"`
}

type submitRequest struct {
	Key  api.SessionKey `json:"key"`
	Line string         `json:"line"`
}

type goalRequest struct {
	Key       api.SessionKey `json:"key"`
	Objective string         `json:"objective"`
}

type resumeListRequest struct {
	Key           api.SessionKey `json:"key"`
	AllWorkspaces bool           `json:"allWorkspaces"`
}

type resumeListResponse struct {
	Items  []api.ResumeItem `json:"items"`
	Notice api.Notice       `json:"notice"`
}

type popQueueResponse struct {
	Text string `json:"text"`
	OK   bool   `json:"ok"`
}

type itemsResponse struct {
	Items []string `json:"items"`
}

type interruptResponse struct {
	Recalled    []string `json:"recalled"`
	Interrupted bool     `json:"interrupted"`
}

type startupInfoResponse struct {
	Ready bool            `json:"ready"`
	Info  api.StartupInfo `json:"info"`
}

type skillsResponse struct {
	Items []api.SkillItem `json:"items"`
}

type agentRequest struct {
	AgentID string `json:"agentId"`
}

type deleteIMChannelRequest struct {
	Name string `json:"name"`
}

type createAgentRequest struct {
	Name string `json:"name"`
}

type createAgentResponse struct {
	ID string `json:"id"`
}

type agentNameRequest struct {
	AgentID string `json:"agentId"`
	Name    string `json:"name"`
}

type agentPresetRequest struct {
	AgentID string `json:"agentId"`
	Preset  string `json:"preset"`
}

type savePresetRequest struct {
	AgentID string            `json:"agentId"`
	Preset  string            `json:"preset"`
	Fields  map[string]string `json:"fields"`
	IsNew   bool              `json:"isNew"`
}

type deleteModelPresetRequest struct {
	Preset string `json:"preset"`
}

type saveIMChannelRequest struct {
	AgentID string            `json:"agentId"`
	Name    string            `json:"name"`
	Fields  map[string]string `json:"fields"`
	IsNew   bool              `json:"isNew"`
}

type modelsResponse struct {
	Models []api.ModelPreset `json:"models"`
}

type fieldsResponse struct {
	Found  bool              `json:"found"`
	Fields map[string]string `json:"fields"`
}

type imTypesResponse struct {
	Types []api.IMTypeSpec `json:"types"`
}

type imChannelsResponse struct {
	Channels []api.IMChannelSummary `json:"channels"`
}

type deleteIMRouteRequest struct {
	Channel  string `json:"channel"`
	ChatType string `json:"chatType"`
	PeerID   string `json:"peerId"`
}

type imRoutesResponse struct {
	Routes []api.IMRoute `json:"routes"`
}

func bindJSON(c *gin.Context, dst any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20)
	if err := c.ShouldBindJSON(dst); err != nil {
		writeError(c, http.StatusBadRequest, fmt.Errorf("invalid JSON request: %w", err))
		return false
	}
	return true
}

func writeError(c *gin.Context, status int, err error) {
	msg := "unknown error"
	if err != nil {
		msg = err.Error()
	}
	c.JSON(status, errorResponse{Error: msg})
}
