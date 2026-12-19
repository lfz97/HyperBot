package qqbot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/gateway"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestTokenManagerFlexIntCachingAndInvalidation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"tok-1","expires_in":"7200"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok-2","expires_in":7200}`))
	}))
	defer srv.Close()

	tm := newTokenManager(srv.URL, "app1", "sec1", srv.Client())
	t1, err := tm.get(context.Background())
	if err != nil || t1 != "tok-1" {
		t.Fatalf("first token = (%q, %v)", t1, err)
	}
	t1b, err := tm.get(context.Background())
	if err != nil || t1b != "tok-1" || calls.Load() != 1 {
		t.Fatalf("expected cached token, got (%q, %v, calls=%d)", t1b, err, calls.Load())
	}
	tm.invalidate("tok-1")
	t2, err := tm.get(context.Background())
	if err != nil || t2 != "tok-2" || calls.Load() != 2 {
		t.Fatalf("expected refreshed token, got (%q, %v, calls=%d)", t2, err, calls.Load())
	}
}

func TestPassiveLimiterWindowAndLimit(t *testing.T) {
	l := newPassiveLimiter()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }

	l.observeInbound("m1", now)
	for want := 1; want <= 4; want++ {
		id, seq := l.allocate("m1")
		if id != "m1" || seq != want {
			t.Fatalf("allocate #%d = (%q, %d), want (m1, %d)", want, id, seq, want)
		}
	}
	if id, seq := l.allocate("m1"); id != "" || seq != 0 {
		t.Fatalf("5th allocate must be proactive, got (%q, %d)", id, seq)
	}

	l.observeInbound("m2", now)
	now = now.Add(61 * time.Minute)
	if id, seq := l.allocate("m2"); id != "" || seq != 0 {
		t.Fatalf("expired allocate must be proactive, got (%q, %d)", id, seq)
	}

	l.observeInbound("m3", now)
	l.markInvalid("m3")
	if id, seq := l.allocate("m3"); id != "" || seq != 0 {
		t.Fatalf("invalid allocate must be proactive, got (%q, %d)", id, seq)
	}
}

func TestSendTextChunkingMediaUploadTypingAndFallback(t *testing.T) {
	var mu sync.Mutex
	var tokCalls atomic.Int32
	var apiPaths []string
	var msgBodies []map[string]any
	var uploadBody map[string]any
	rejectOnce := true
	firstAuthFail := true

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app/getAppAccessToken":
			n := tokCalls.Add(1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"access_token":"tok-old","expires_in":7200}`))
			} else {
				_, _ = w.Write([]byte(`{"access_token":"tok-new","expires_in":"7200"}`))
			}
		case "/v2/users/u1/messages":
			if firstAuthFail && r.Header.Get("Authorization") == "QQBot tok-old" {
				firstAuthFail = false
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"expired"}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			apiPaths = append(apiPaths, r.URL.Path)
			msgBodies = append(msgBodies, body)
			shouldReject := rejectOnce && body["msg_id"] != nil
			if shouldReject {
				rejectOnce = false
			}
			mu.Unlock()
			if shouldReject {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"err_code":40034128,"message":"passive reply expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"msg-ok"}`))
		case "/v2/users/u1/files":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			uploadBody = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"file_uuid":"uuid-1","file_info":"fi-123","ttl":300}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ch, err := New(Config{ID: "qq:test", AppID: "123", AppSecret: "sec", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. 首次 401 自动刷 token + msg_id 被 40034128 拒绝后降级主动重发一次
	ch.limiter.observeInbound("in-1", time.Now())
	if _, err := ch.Send(context.Background(), gateway.OutboundMessage{
		ChatType:     gateway.ChatTypeC2C,
		PeerID:       "u1",
		ReplyToMsgID: "in-1",
		Text:         "hello",
	}); err != nil {
		t.Fatalf("Send with fallback: %v", err)
	}
	if id, _ := ch.limiter.allocate("in-1"); id != "" {
		t.Fatal("rejected msg_id must be marked invalid")
	}
	mu.Lock()
	firstBody := msgBodies[0]
	mu.Unlock()
	md, _ := firstBody["markdown"].(map[string]any)
	if firstBody["msg_type"] != float64(2) || md["content"] != "hello" {
		t.Fatalf("first text send = %+v, want msg_type=2 markdown.content=hello", firstBody)
	}
	if _, hasContent := firstBody["content"]; hasContent {
		t.Fatalf("msg_type=2 must not include top-level content: %+v", firstBody)
	}

	// 2. 长文本自动拆分
	longText := strings.Repeat("a", 1500) + "\n" + strings.Repeat("b", 1200)
	if _, err := ch.Send(context.Background(), gateway.OutboundMessage{ChatType: gateway.ChatTypeC2C, PeerID: "u1", Text: longText}); err != nil {
		t.Fatalf("Send long text: %v", err)
	}
	chunks := splitTextChunks(longText, MaxTextRunes)
	if len(chunks) != 2 {
		t.Fatalf("splitTextChunks = %d chunks, want 2", len(chunks))
	}

	// 3. 本地图片上传 + msg_type=7 发送
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "shot.png")
	rawImg := []byte("fake-png-bytes")
	if err := os.WriteFile(imgPath, rawImg, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Send(context.Background(), gateway.OutboundMessage{
		ChatType: gateway.ChatTypeC2C,
		PeerID:   "u1",
		FilePath: imgPath,
		Text:     "caption",
	}); err != nil {
		t.Fatalf("Send media: %v", err)
	}
	mu.Lock()
	gotFileData, _ := uploadBody["file_data"].(string)
	gotFileType, _ := uploadBody["file_type"].(float64)
	gotSrvSend, _ := uploadBody["srv_send_msg"].(bool)
	mu.Unlock()
	if gotFileType != 1 || gotSrvSend || gotFileData != base64.StdEncoding.EncodeToString(rawImg) {
		t.Fatalf("unexpected upload payload: type=%v srv_send=%v data=%q", gotFileType, gotSrvSend, gotFileData)
	}

	// 4. 超过 5MB 直接拒绝
	bigPath := filepath.Join(tmpDir, "big.bin")
	if err := os.WriteFile(bigPath, make([]byte, MaxDirectUploadBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Send(context.Background(), gateway.OutboundMessage{ChatType: gateway.ChatTypeC2C, PeerID: "u1", FilePath: bigPath}); err == nil {
		t.Fatal("expected error for >5MB direct upload")
	}

	// 5. NotifyTyping msg_type=6
	if err := ch.NotifyTyping(context.Background(), "u1", "", 60); err != nil {
		t.Fatalf("NotifyTyping: %v", err)
	}
	mu.Lock()
	last := msgBodies[len(msgBodies)-1]
	mu.Unlock()
	if last["msg_type"] != float64(6) {
		t.Fatalf("NotifyTyping msg_type = %v, want 6", last["msg_type"])
	}
	if len(apiPaths) == 0 {
		t.Fatal("expected API calls")
	}
}

func TestWebSocketLifecycleReconnectResumeAndFatal(t *testing.T) {
	var mu sync.Mutex
	var connCount int
	var ops []int
	var identifyIntent float64
	var gotHB atomic.Bool
	gotMsg := make(chan gateway.InboundMessage, 4)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/getAppAccessToken":
			_, _ = w.Write([]byte(`{"access_token":"tok-ws","expires_in":7200}`))
		case "/gateway/bot":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			_ = json.NewEncoder(w).Encode(map[string]any{"url": wsURL, "shards": 1})
		case "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()

			mu.Lock()
			connCount++
			n := connCount
			mu.Unlock()

			_ = wsjson.Write(r.Context(), conn, map[string]any{"op": 10, "d": map[string]int{"heartbeat_interval": 40}})
			var p wsPayload
			if err := wsjson.Read(r.Context(), conn, &p); err != nil {
				return
			}
			mu.Lock()
			ops = append(ops, p.Op)
			if p.Op == wsOpIdentify {
				var d map[string]any
				_ = json.Unmarshal(p.D, &d)
				identifyIntent, _ = d["intents"].(float64)
			}
			mu.Unlock()

			switch n {
			case 1:
				_ = wsjson.Write(r.Context(), conn, map[string]any{
					"op": 0, "s": 1, "t": "READY",
					"d": map[string]any{"version": 1, "session_id": "sess-1", "user": map[string]any{"id": "bot1", "username": "HyperBot", "bot": true}},
				})
				// 等至少一次心跳 op=1
				deadline := time.After(500 * time.Millisecond)
				for !gotHB.Load() {
					readCtx, cancel := context.WithTimeout(r.Context(), 200*time.Millisecond)
					var hb wsPayload
					err := wsjson.Read(readCtx, conn, &hb)
					cancel()
					if err == nil && hb.Op == wsOpHeartbeat {
						gotHB.Store(true)
						_ = wsjson.Write(r.Context(), conn, map[string]any{"op": 11})
						break
					}
					select {
					case <-deadline:
						return
					default:
					}
				}
				// 下发一条带附件与引用消息的 C2C_MESSAGE_CREATE
				_ = wsjson.Write(r.Context(), conn, map[string]any{
					"op": 0, "s": 2, "t": "C2C_MESSAGE_CREATE",
					"d": map[string]any{
						"id":           "m-quoted",
						"content":      "reply text",
						"timestamp":    "2026-12-19T10:00:00+08:00",
						"message_type": 103,
						"author":       map[string]any{"user_openid": "u-open"},
						"msg_elements": []map[string]any{{"content": "original quote"}},
						"attachments":  []map[string]any{{"url": "https://example.com/a.png", "filename": "a.png", "content_type": "image/png"}},
					},
				})
				time.Sleep(50 * time.Millisecond)
				_ = conn.Close(websocket.StatusCode(4009), "session expired")
			case 2:
				// 4009 后应走 Resume (op=6)；然后用 4006 关闭，下次应重新 Identify (op=2)
				_ = wsjson.Write(r.Context(), conn, map[string]any{"op": 0, "s": 3, "t": "RESUMED", "d": ""})
				time.Sleep(30 * time.Millisecond)
				_ = conn.Close(websocket.StatusCode(4006), "invalid session")
			case 3:
				// 4006 后应重新 Identify (op=2)；然后用 4014 终止
				_ = conn.Close(websocket.StatusCode(4014), "unauthorized intents")
			}
		}
	}))
	defer srv.Close()

	ch, err := New(Config{ID: "qq:ws", AppID: "123", AppSecret: "sec", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	startErr := ch.Start(ctx, func(_ context.Context, msg gateway.InboundMessage) {
		gotMsg <- msg
	})
	if startErr == nil || !strings.Contains(startErr.Error(), "4014") {
		t.Fatalf("expected fatal 4014 error, got %v", startErr)
	}
	if !gotHB.Load() {
		t.Fatal("expected heartbeat op=1")
	}
	if identifyIntent != float64(IntentGroupAndC2C) {
		t.Fatalf("identify intents = %v, want %d", identifyIntent, IntentGroupAndC2C)
	}
	mu.Lock()
	gotOps := append([]int(nil), ops...)
	mu.Unlock()
	if len(gotOps) != 3 || gotOps[0] != wsOpIdentify || gotOps[1] != wsOpResume || gotOps[2] != wsOpIdentify {
		t.Fatalf("handshake ops = %v, want [2 6 2]", gotOps)
	}
	select {
	case m := <-gotMsg:
		if m.PeerID != "u-open" || m.MessageID != "m-quoted" || !strings.Contains(m.Text, "[Quoted: original quote]") || !strings.Contains(m.Text, "reply text") || len(m.Attachments) != 1 {
			t.Fatalf("unexpected inbound message: %+v", m)
		}
	default:
		t.Fatal("expected C2C_MESSAGE_CREATE inbound message")
	}
}

func TestSyncCommandsCreateSkipAndUpdate(t *testing.T) {
	var mu sync.Mutex
	var reqLog []string
	var panels []qqPanelRecord
	var lastCreate map[string]any
	var lastUpdate map[string]any
	nextID := 1

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/app/getAppAccessToken" {
			_, _ = w.Write([]byte(`{"access_token":"tok-panel","expires_in":7200}`))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		reqLog = append(reqLog, r.Method+" "+r.URL.RequestURI())

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/panels":
			if got := r.URL.Query().Get("scope"); got != "c2c" {
				t.Errorf("GET /v2/panels scope = %q, want c2c", got)
			}
			cursor := r.URL.Query().Get("cursor")
			if cursor == "" {
				// 第一页放一个其他备注的面板，强制客户端翻到第二页。
				_ = json.NewEncoder(w).Encode(qqListPanelsResponse{
					Records: []qqPanelRecord{{
						PanelID:    "p-other",
						Scope:      "c2c",
						TargetType: "all",
						Panel:      qqPanel{Remark: "other:bot", Items: []qqPanelItem{{Type: "command", Name: "/other"}}},
						Version:    1,
					}},
					NextCursor: "cur-2",
					IsEnd:      false,
				})
				return
			}
			if cursor != "cur-2" {
				t.Errorf("unexpected cursor %q", cursor)
			}
			_ = json.NewEncoder(w).Encode(qqListPanelsResponse{
				Records:    append([]qqPanelRecord(nil), panels...),
				NextCursor: "",
				IsEnd:      true,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v2/panels":
			var body struct {
				Scope      string  `json:"scope"`
				TargetType string  `json:"target_type"`
				Panel      qqPanel `json:"panel"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode POST body: %v", err)
			}
			var raw map[string]any
			rawBytes, _ := json.Marshal(body)
			_ = json.Unmarshal(rawBytes, &raw)
			lastCreate = raw

			id := "p-hyperbot-" + string(rune('0'+nextID))
			nextID++
			panels = append(panels, qqPanelRecord{
				PanelID:    id,
				Scope:      body.Scope,
				TargetType: body.TargetType,
				Panel:      body.Panel,
				Version:    body.Panel.Version,
			})
			_ = json.NewEncoder(w).Encode(qqCreatePanelResponse{PanelID: id})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/panels/"):
			id := strings.TrimPrefix(r.URL.Path, "/v2/panels/")
			var body struct {
				Panel qqPanel `json:"panel"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode PUT body: %v", err)
			}
			rawBytes, _ := json.Marshal(body)
			_ = json.Unmarshal(rawBytes, &lastUpdate)
			found := false
			for i := range panels {
				if panels[i].PanelID == id {
					panels[i].Panel = body.Panel
					panels[i].Version = body.Panel.Version
					found = true
				}
			}
			if !found {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"err_code":40030001,"message":"panel not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))

		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ch, err := New(Config{ID: "qq:panel", AppID: "123", AppSecret: "sec", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 验证 CJK=2 / ASCII=1 宽度截断且不切坏 UTF-8 字符
	if got := truncateQQWidth("/reload all extra", 14); got != "/reload all ex" {
		t.Fatalf("truncateQQWidth ASCII = %q, want %q", got, "/reload all ex")
	}
	if got := truncateQQWidth("一二三四五六七八", 10); got != "一二三四五" {
		t.Fatalf("truncateQQWidth CJK = %q, want %q", got, "一二三四五")
	}
	if got := truncateQQWidth("a一二三四五", 6); got != "a一二" {
		t.Fatalf("truncateQQWidth mixed = %q, want %q", got, "a一二")
	}

	cmdsV1 := []gateway.IMCommand{
		{Command: "/stop", Description: "中断当前运行并清空排队"},
		{Command: "/reload", Description: "重载当前 Agent 配置"},
		{Command: "/reload all", Description: "重载全部 Agent 配置"},
		{Command: "/help", Description: "查看可用指令"},
	}

	// 1. 首次同步：翻页查询后未命中，调用 POST 创建且 version=1
	if err := ch.SyncCommands(context.Background(), cmdsV1); err != nil {
		t.Fatalf("first SyncCommands: %v", err)
	}
	mu.Lock()
	if len(reqLog) != 3 ||
		reqLog[0] != "GET /v2/panels?scope=c2c&limit=50" ||
		reqLog[1] != "GET /v2/panels?scope=c2c&limit=50&cursor=cur-2" ||
		reqLog[2] != "POST /v2/panels" {
		t.Fatalf("first sync reqLog = %v", reqLog)
	}
	if lastCreate["scope"] != "c2c" || lastCreate["target_type"] != "all" {
		t.Fatalf("unexpected create metadata: %+v", lastCreate)
	}
	createdPanel := lastCreate["panel"].(map[string]any)
	if createdPanel["remark"] != qqCommandPanelRemark || createdPanel["version"] != float64(1) {
		t.Fatalf("unexpected create panel: %+v", createdPanel)
	}
	reqLog = nil
	mu.Unlock()

	// 2. 内容一致再次同步：仅 GET 翻页，跳过 POST/PUT
	if err := ch.SyncCommands(context.Background(), cmdsV1); err != nil {
		t.Fatalf("second SyncCommands: %v", err)
	}
	mu.Lock()
	if len(reqLog) != 2 || reqLog[0] != "GET /v2/panels?scope=c2c&limit=50" || reqLog[1] != "GET /v2/panels?scope=c2c&limit=50&cursor=cur-2" {
		t.Fatalf("noop sync must only GET panels, got %v", reqLog)
	}
	reqLog = nil
	mu.Unlock()

	// 3. 指令变更后同步：调用 PUT /v2/panels/{panel_id} 并包裹 {"panel": ...} 且递增 version=2
	cmdsV2 := append(append([]gateway.IMCommand(nil), cmdsV1...), gateway.IMCommand{Command: "/ping", Description: "连通性测试"})
	if err := ch.SyncCommands(context.Background(), cmdsV2); err != nil {
		t.Fatalf("third SyncCommands: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqLog) != 3 || reqLog[2] != "PUT /v2/panels/p-hyperbot-1" {
		t.Fatalf("update sync reqLog = %v", reqLog)
	}
	updatedPanel := lastUpdate["panel"].(map[string]any)
	if updatedPanel["remark"] != qqCommandPanelRemark || updatedPanel["version"] != float64(2) {
		t.Fatalf("unexpected update panel: %+v", updatedPanel)
	}
	items := updatedPanel["items"].([]any)
	if len(items) != len(cmdsV2) {
		t.Fatalf("updated items len = %d, want %d", len(items), len(cmdsV2))
	}
}

func TestSendMarkdownFallbackAndFenceChunking(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	rejectMode := "none"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/app/getAppAccessToken" {
			_, _ = w.Write([]byte(`{"access_token":"tok-md","expires_in":7200}`))
			return
		}
		if r.URL.Path != "/v2/users/u-md/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mode := rejectMode
		mu.Unlock()

		if body["msg_type"] == float64(2) {
			switch mode {
			case "md_denied":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"err_code":50056,"message":"markdown not allowed"}`))
				return
			case "moderation":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"err_code":40034006,"message":"content blocked"}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"id":"msg-md-ok"}`))
	}))
	defer srv.Close()

	ch, err := New(Config{ID: "qq:md", AppID: "123", AppSecret: "sec", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. 正常发送走 msg_type=2 + markdown.content，且不包含顶层 content
	if _, err := ch.Send(context.Background(), gateway.OutboundMessage{
		ChatType: gateway.ChatTypeC2C,
		PeerID:   "u-md",
		Text:     "**bold** title",
	}); err != nil {
		t.Fatalf("normal markdown Send: %v", err)
	}
	mu.Lock()
	if len(bodies) != 1 || bodies[0]["msg_type"] != float64(2) {
		t.Fatalf("expected single msg_type=2 request, got %+v", bodies)
	}
	if _, hasContent := bodies[0]["content"]; hasContent {
		t.Fatalf("msg_type=2 must not include top-level content: %+v", bodies[0])
	}
	if md, _ := bodies[0]["markdown"].(map[string]any); md["content"] != "**bold** title" {
		t.Fatalf("unexpected markdown payload: %+v", bodies[0])
	}
	bodies = nil
	rejectMode = "md_denied"
	mu.Unlock()

	// 2. msg_type=2 被 50056 拒绝后自动降级为 msg_type=0 并递增 msg_seq (1 -> 2)
	ch.limiter.observeInbound("in-md-1", time.Now())
	if _, err := ch.Send(context.Background(), gateway.OutboundMessage{
		ChatType:     gateway.ChatTypeC2C,
		PeerID:       "u-md",
		ReplyToMsgID: "in-md-1",
		Text:         "# heading",
	}); err != nil {
		t.Fatalf("markdown fallback Send: %v", err)
	}
	mu.Lock()
	if len(bodies) != 2 {
		t.Fatalf("expected 2 requests (md + fallback), got %+v", bodies)
	}
	if bodies[0]["msg_type"] != float64(2) || bodies[0]["msg_seq"] != float64(1) {
		t.Fatalf("first attempt = %+v, want msg_type=2 msg_seq=1", bodies[0])
	}
	if bodies[1]["msg_type"] != float64(0) || bodies[1]["msg_seq"] != float64(2) || bodies[1]["content"] != "# heading" {
		t.Fatalf("fallback attempt = %+v, want msg_type=0 msg_seq=2 content=# heading", bodies[1])
	}
	if _, hasMD := bodies[1]["markdown"]; hasMD {
		t.Fatalf("msg_type=0 fallback must not include markdown: %+v", bodies[1])
	}
	bodies = nil
	rejectMode = "moderation"
	mu.Unlock()

	// 3. 非 markdown 错误（40034006 内容违规）不降级重试，直接返回错误
	if _, err := ch.Send(context.Background(), gateway.OutboundMessage{
		ChatType: gateway.ChatTypeC2C,
		PeerID:   "u-md",
		Text:     "blocked text",
	}); err == nil {
		t.Fatal("expected error for 40034006 moderation failure")
	}
	mu.Lock()
	if len(bodies) != 1 || bodies[0]["msg_type"] != float64(2) {
		t.Fatalf("non-markdown error must not retry as msg_type=0, got %+v", bodies)
	}
	mu.Unlock()

	// 4. 长 ```go 代码块拆分时自动闭合与重开围栏
	codeText := "```go\n" + strings.Repeat("fmt.Println(1)\n", 160) + "```"
	chunks := splitTextChunks(codeText, MaxTextRunes)
	if len(chunks) != 2 {
		t.Fatalf("splitTextChunks code block = %d chunks, want 2", len(chunks))
	}
	if !strings.HasPrefix(chunks[0], "```go\n") || !strings.HasSuffix(chunks[0], "\n```") {
		t.Fatalf("chunk[0] fence not balanced: start=%q end=%q", chunks[0][:min(20, len(chunks[0]))], chunks[0][max(0, len(chunks[0])-20):])
	}
	if !strings.HasPrefix(chunks[1], "```go\n") || !strings.HasSuffix(chunks[1], "\n```") {
		t.Fatalf("chunk[1] fence not balanced: start=%q end=%q", chunks[1][:min(20, len(chunks[1]))], chunks[1][max(0, len(chunks[1])-20):])
	}
}
