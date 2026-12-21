package daemon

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
	"time"

	"HyperBot/service/api"
)

const sseKeepaliveInterval = 15 * time.Second

// Backend 定义 Daemon HTTP+SSE 控制面所需的后端网关最小契约。
type Backend interface {
	api.Client
	SessionSnapshot(key api.SessionKey) api.SessionSnapshot
	SubscribeStream(buf int) (<-chan api.GatewayEvent, func())
}

// Server 将 Backend 暴露为带 Bearer 鉴权的本机 HTTP REST + SSE 控制面。
type Server struct {
	backend Backend
	token   string
}

// NewServer 构造 Daemon HTTP+SSE 服务器。
func NewServer(backend Backend, token string) *Server {
	return &Server{
		backend: backend,
		token:   strings.TrimSpace(token),
	}
}

// Handler 返回完整注册了鉴权与路由的 http.Handler。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/healthz", s.handleHealthz)
	mux.HandleFunc("GET /v1/events", s.handleEvents)
	mux.HandleFunc("GET /v1/bootstrap", s.handleBootstrap)
	mux.HandleFunc("GET /v1/startup-info", s.handleStartupInfo)
	mux.HandleFunc("GET /v1/skills", s.handleSkills)
	mux.HandleFunc("GET /v1/config", s.handleGetConfig)
	mux.HandleFunc("POST /v1/config", s.handleUpdateConfig)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /v1/model-fields", s.handleModelFields)
	mux.HandleFunc("POST /v1/models/switch", s.handleSwitchModel)
	mux.HandleFunc("POST /v1/models/save", s.handleSaveModelPreset)
	mux.HandleFunc("GET /v1/im/types", s.handleIMTypes)
	mux.HandleFunc("GET /v1/im/channels", s.handleIMChannels)
	mux.HandleFunc("GET /v1/im/channel-fields", s.handleIMChannelFields)
	mux.HandleFunc("POST /v1/im/bind", s.handleBindIMChannel)
	mux.HandleFunc("POST /v1/im/unbind", s.handleUnbindIMChannel)
	mux.HandleFunc("POST /v1/im/save", s.handleSaveIMChannel)
	mux.HandleFunc("POST /v1/im/delete", s.handleDeleteIMChannel)
	mux.HandleFunc("POST /v1/reload", s.handleReload)
	mux.HandleFunc("POST /v1/agents", s.handleCreateAgent)
	mux.HandleFunc("POST /v1/session/snapshot", s.handleSessionSnapshot)
	mux.HandleFunc("POST /v1/session/submit", s.handleSessionSubmit)
	mux.HandleFunc("POST /v1/session/queue/pop", s.handleQueuePop)
	mux.HandleFunc("POST /v1/session/queue/drain", s.handleQueueDrain)
	mux.HandleFunc("POST /v1/session/interrupt", s.handleInterrupt)
	mux.HandleFunc("POST /v1/session/new", s.handleNewSession)
	mux.HandleFunc("POST /v1/session/clear", s.handleClearRecords)
	mux.HandleFunc("POST /v1/session/resume-list", s.handleResumeList)
	mux.HandleFunc("POST /v1/session/checkout", s.handleCheckout)
	mux.HandleFunc("POST /v1/session/goal", s.handleStartGoal)
	return s.authMiddleware(mux)
}

// ListenAndServe 在指定地址（默认 DefaultServeAddr）同步监听并在后台运行 HTTP 服务，直到 ctx 取消。
func (s *Server) ListenAndServe(ctx context.Context, addr string) (string, <-chan error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = DefaultServeAddr
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}

	httpSrv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
		close(errCh)
	}()
	return ln.Addr().String(), errCh, nil
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			const prefix = "Bearer "
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, prefix) {
				writeError(w, http.StatusUnauthorized, fmt.Errorf("unauthorized"))
				return
			}
			got := auth[len(prefix):]
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				writeError(w, http.StatusUnauthorized, fmt.Errorf("unauthorized"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	ch, unsub := s.backend.SubscribeStream(512)
	defer unsub()

	ticker := time.NewTicker(sseKeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleBootstrap(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.backend.Bootstrap())
}

func (s *Server) handleStartupInfo(w http.ResponseWriter, r *http.Request) {
	agentID := r.URL.Query().Get("agentId")
	sessionID := r.URL.Query().Get("sessionId")
	info, ready := s.backend.StartupInfo(agentID, sessionID)
	writeJSON(w, http.StatusOK, startupInfoResponse{Ready: ready, Info: info})
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	items := s.backend.SkillItems(r.URL.Query().Get("agentId"))
	writeJSON(w, http.StatusOK, skillsResponse{Items: items})
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.backend.ConfigState(r.URL.Query().Get("agentId")))
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var req agentValsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.UpdateConfig(req.AgentID, req.Vals); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	models := s.backend.Models(r.URL.Query().Get("agentId"))
	writeJSON(w, http.StatusOK, modelsResponse{Models: models})
}

func (s *Server) handleModelFields(w http.ResponseWriter, r *http.Request) {
	fields, found := s.backend.ModelPresetFields(r.URL.Query().Get("preset"))
	writeJSON(w, http.StatusOK, fieldsResponse{Found: found, Fields: fields})
}

func (s *Server) handleSwitchModel(w http.ResponseWriter, r *http.Request) {
	var req agentPresetRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.SwitchModel(req.AgentID, req.Preset); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSaveModelPreset(w http.ResponseWriter, r *http.Request) {
	var req savePresetRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.SaveModelPreset(req.AgentID, req.Preset, req.Vals, req.IsNew); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleIMTypes(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, imTypesResponse{Types: s.backend.IMTypes()})
}

func (s *Server) handleIMChannels(w http.ResponseWriter, r *http.Request) {
	channels := s.backend.IMChannels(r.URL.Query().Get("agentId"))
	writeJSON(w, http.StatusOK, imChannelsResponse{Channels: channels})
}

func (s *Server) handleIMChannelFields(w http.ResponseWriter, r *http.Request) {
	fields, found := s.backend.IMChannelFields(r.URL.Query().Get("name"))
	writeJSON(w, http.StatusOK, fieldsResponse{Found: found, Fields: fields})
}

func (s *Server) handleBindIMChannel(w http.ResponseWriter, r *http.Request) {
	var req agentNameRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.BindIMChannel(req.AgentID, req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleUnbindIMChannel(w http.ResponseWriter, r *http.Request) {
	var req agentRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.UnbindIMChannel(req.AgentID); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSaveIMChannel(w http.ResponseWriter, r *http.Request) {
	var req saveNamedValsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.SaveIMChannel(req.AgentID, req.Name, req.Vals, req.IsNew); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteIMChannel(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.DeleteIMChannel(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	var req agentRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.Reload(req.AgentID); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	var req nameRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	id, err := s.backend.CreateAgent(req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, createAgentResponse{ID: id})
}

func (s *Server) handleSessionSnapshot(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, s.backend.SessionSnapshot(req.Key))
}

func (s *Server) handleSessionSubmit(w http.ResponseWriter, r *http.Request) {
	var req submitRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ok := s.backend.SubmitInput(req.Key, req.Line)
	writeJSON(w, http.StatusOK, okResponse{OK: ok})
}

func (s *Server) handleQueuePop(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	text, ok := s.backend.PopLastQueued(req.Key)
	writeJSON(w, http.StatusOK, popQueueResponse{Text: text, OK: ok})
}

func (s *Server) handleQueueDrain(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	items := s.backend.DrainQueued(req.Key)
	writeJSON(w, http.StatusOK, itemsResponse{Items: items})
}

func (s *Server) handleInterrupt(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	recalled, interrupted := s.backend.InterruptAndDrainQueued(req.Key)
	writeJSON(w, http.StatusOK, interruptResponse{Recalled: recalled, Interrupted: interrupted})
}

func (s *Server) handleNewSession(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ok := s.backend.NewSession(req.Key)
	writeJSON(w, http.StatusOK, okResponse{OK: ok})
}

func (s *Server) handleClearRecords(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ok := s.backend.ClearRecords(req.Key)
	writeJSON(w, http.StatusOK, okResponse{OK: ok})
}

func (s *Server) handleResumeList(w http.ResponseWriter, r *http.Request) {
	var req resumeListRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	items := s.backend.ListResumeItems(req.Key, req.AllWorkspaces)
	notice := s.backend.Notice(req.Key)
	writeJSON(w, http.StatusOK, resumeListResponse{Items: items, Notice: notice})
}

func (s *Server) handleCheckout(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.CheckoutSession(req.Key); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleStartGoal(w http.ResponseWriter, r *http.Request) {
	var req goalRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.backend.StartGoal(req.Key, req.Objective); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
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

type nameRequest struct {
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

type agentValsRequest struct {
	AgentID string            `json:"agentId"`
	Vals    map[string]string `json:"vals"`
}

type savePresetRequest struct {
	AgentID string            `json:"agentId"`
	Preset  string            `json:"preset"`
	Vals    map[string]string `json:"vals"`
	IsNew   bool              `json:"isNew"`
}

type saveNamedValsRequest struct {
	AgentID string            `json:"agentId"`
	Name    string            `json:"name"`
	Vals    map[string]string `json:"vals"`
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

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	msg := "unknown error"
	if err != nil {
		msg = err.Error()
	}
	writeJSON(w, status, errorResponse{Error: msg})
}
