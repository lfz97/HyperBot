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
