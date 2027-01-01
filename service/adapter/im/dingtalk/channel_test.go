package dingtalk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/adapter/im"
	"github.com/gorilla/websocket"
	dtpayload "github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
)

func TestStreamLifecyclePingDisconnectAndInboundTypes(t *testing.T) {
	var (
		openCount atomic.Int32
		wsMu      sync.Mutex
		acks      []dtpayload.DataFrameResponse
		ackCh     = make(chan dtpayload.DataFrameResponse, 16)
		upgrader  = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/gateway/connections/open":
			n := openCount.Add(1)
			wsEndpoint := "ws" + strings.TrimPrefix(srv.URL, "http") + "/connect"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"endpoint": wsEndpoint,
				"ticket":   "ticket-" + string(rune('0'+n)),
			})
		case "/connect":
			ticket := r.URL.Query().Get("ticket")
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade ws: %v", err)
				return
			}
			defer conn.Close()

			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				for {
					var resp dtpayload.DataFrameResponse
					if err := conn.ReadJSON(&resp); err != nil {
						return
					}
					wsMu.Lock()
					acks = append(acks, resp)
					wsMu.Unlock()
					ackCh <- resp
				}
			}()

			if ticket == "ticket-1" {
				// 1. SYSTEM ping 必须原样回显 data。
				_ = conn.WriteJSON(dtpayload.DataFrame{
					Type:    "SYSTEM",
					Headers: dtpayload.DataFrameHeader{dtpayload.DataFrameHeaderKMessageId: "ping-1", dtpayload.DataFrameHeaderKTopic: "ping"},
					Data:    `{"opaque":"abc-123"}`,
				})
				// 2. CALLBACK C2C 消息立即 ACK 并分发。
				cbData, _ := json.Marshal(map[string]any{
					"conversationType":          "1",
					"conversationId":            "cid-c2c",
					"msgId":                     "m-c2c",
					"msgtype":                   "text",
					"senderStaffId":             "staff-1",
					"senderId":                  "raw-1",
					"senderNick":                "Alice",
					"sessionWebhook":            srv.URL + "/webhook/c2c",
					"sessionWebhookExpiredTime": time.Now().Add(time.Hour).UnixMilli(),
					"text":                      map[string]string{"content": "hello dm"},
				})
				_ = conn.WriteJSON(dtpayload.DataFrame{
					Type:    "CALLBACK",
					Headers: dtpayload.DataFrameHeader{dtpayload.DataFrameHeaderKMessageId: "cb-1", dtpayload.DataFrameHeaderKTopic: dtpayload.BotMessageCallbackTopic},
					Data:    string(cbData),
				})
				// 3. SYSTEM disconnect 触发官方 SDK 自动重连并换新 ticket（带 3s+jitter 退避）。
				time.Sleep(30 * time.Millisecond)
				_ = conn.WriteJSON(dtpayload.DataFrame{
					Type:    "SYSTEM",
					Headers: dtpayload.DataFrameHeader{dtpayload.DataFrameHeaderKMessageId: "disc-1", dtpayload.DataFrameHeaderKTopic: "disconnect"},
					Data:    `{"reason":"expired"}`,
				})
				<-readDone
				return
			}

			// 第二条连接：发一条群聊消息验证重连成功。
			cbGroup, _ := json.Marshal(map[string]any{
				"conversationType": "2",
				"conversationId":   "conv-grp-1",
				"msgId":            "m-grp",
				"msgtype":          "text",
				"senderId":         "raw-bob",
				"senderNick":       "Bob",
				"text":             map[string]string{"content": "hi group"},
			})
			_ = conn.WriteJSON(dtpayload.DataFrame{
				Type:    "CALLBACK",
				Headers: dtpayload.DataFrameHeader{dtpayload.DataFrameHeaderKMessageId: "cb-2", dtpayload.DataFrameHeaderKTopic: dtpayload.BotMessageCallbackTopic},
				Data:    string(cbGroup),
			})
			<-readDone
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logMu sync.Mutex
	var logs []string
	onReadyCh := make(chan string, 1)
	ch, err := New(Config{
		ID:           "dingtalk:ding-test",
		ClientID:     "ding-test",
		ClientSecret: "super-secret-xyz",
		RobotCode:    "robot-test",
		APIBaseURL:   srv.URL,
		OAPIBaseURL:  srv.URL,
		OnReady: func(clientID string) {
			select {
			case onReadyCh <- clientID:
			default:
			}
		},
		Logger: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hookReadyCh := make(chan struct{}, 2)
	ch.SetOnReady(func() {
		select {
		case hookReadyCh <- struct{}{}:
		default:
		}
	})
	if ch.SenderIDLabel() != "staff_id" || ch.Platform() != PlatformName {
		t.Fatalf("unexpected identity: label=%q platform=%q", ch.SenderIDLabel(), ch.Platform())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inboundCh := make(chan im.InboundMessage, 8)
	done := make(chan error, 1)
	go func() {
		done <- ch.Start(ctx, func(_ context.Context, msg im.InboundMessage) {
			inboundCh <- msg
		})
	}()

	select {
	case got := <-onReadyCh:
		if got != "ding-test" {
			t.Fatalf("OnReady clientID = %q, want ding-test", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for OnReady")
	}
	select {
	case <-hookReadyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for SetOnReady hook")
	}

	waitInbound := func() im.InboundMessage {
		select {
		case msg := <-inboundCh:
			return msg
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for inbound message")
			return im.InboundMessage{}
		}
	}
	got1 := waitInbound()
	got2 := waitInbound()
	if got1.ChatType != im.ChatTypeC2C || got1.PeerID != "staff-1" || got1.SenderID != "staff-1" || got1.SenderName != "Alice" || got1.Text != "hello dm" {
		t.Fatalf("unexpected c2c inbound: %+v", got1)
	}
	if got2.ChatType != im.ChatTypeGroup || got2.PeerID != "conv-grp-1" || got2.SenderID != "raw-bob" || got2.SenderName != "Bob" || got2.Text != "hi group" {
		t.Fatalf("unexpected group inbound: %+v", got2)
	}
	if openCount.Load() < 2 {
		t.Fatalf("expected reconnect on disconnect, openCount=%d", openCount.Load())
	}

	// 显式等待服务端收到 ping 回显与两条 callback ACK，避免收到 inbound 后立即 cancel 产生竞态。
	var sawPing, sawCB1, sawCB2 bool
	deadline := time.After(10 * time.Second)
	for !(sawPing && sawCB1 && sawCB2) {
		select {
		case a := <-ackCh:
			switch a.Headers[dtpayload.DataFrameHeaderKMessageId] {
			case "ping-1":
				sawPing = a.Code == 200 && a.Data == `{"opaque":"abc-123"}`
			case "cb-1":
				sawCB1 = a.Code == 200 && a.Data == "{}"
			case "cb-2":
				sawCB2 = a.Code == 200 && a.Data == "{}"
			}
		case <-deadline:
			wsMu.Lock()
			t.Fatalf("timed out waiting for expected ACKs: ping=%v cb1=%v cb2=%v acks=%+v", sawPing, sawCB1, sawCB2, acks)
			wsMu.Unlock()
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start exit err: %v", err)
	}
	logMu.Lock()
	defer logMu.Unlock()
	for _, entry := range logs {
		if strings.Contains(entry, "super-secret-xyz") {
			t.Fatalf("client_secret leaked in log format: %q", entry)
		}
	}
}

func TestParseCallbackMediaAndQuotes(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// 1. picture
	picRaw := `{"conversationType":"1","senderStaffId":"u1","msgId":"m1","msgtype":"picture","content":{"downloadCode":"dc-img"}}`
	pic, _, ok := parseCallbackMessage("dingtalk:d1", []byte(picRaw), now)
	if !ok || len(pic.Attachments) != 1 || pic.Attachments[0].FileID != "dc-img" || pic.Attachments[0].ContentType != "image/jpeg" {
		t.Fatalf("picture parse = (%+v, %v)", pic, ok)
	}

	// 2. file
	fileRaw := `{"conversationType":"1","senderStaffId":"u1","msgId":"m2","msgtype":"file","content":{"downloadCode":"dc-pdf","fileName":"report.pdf"}}`
	fileMsg, _, ok := parseCallbackMessage("dingtalk:d1", []byte(fileRaw), now)
	if !ok || len(fileMsg.Attachments) != 1 || fileMsg.Attachments[0].FileID != "dc-pdf" || fileMsg.Attachments[0].Filename != "report.pdf" {
		t.Fatalf("file parse = (%+v, %v)", fileMsg, ok)
	}

	// 3. audio with ASR recognition
	audioRaw := `{"conversationType":"1","senderStaffId":"u1","msgId":"m3","msgtype":"audio","content":{"downloadCode":"dc-aud","recognition":"hello voice"}}`
	audioMsg, _, ok := parseCallbackMessage("dingtalk:d1", []byte(audioRaw), now)
	if !ok || len(audioMsg.Attachments) != 1 || audioMsg.Attachments[0].ASRReferText != "hello voice" {
		t.Fatalf("audio parse = (%+v, %v)", audioMsg, ok)
	}

	// 4. video
	videoRaw := `{"conversationType":"1","senderStaffId":"u1","msgId":"m4","msgtype":"video","content":{"downloadCode":"dc-vid","videoType":"mp4"}}`
	videoMsg, _, ok := parseCallbackMessage("dingtalk:d1", []byte(videoRaw), now)
	if !ok || len(videoMsg.Attachments) != 1 || videoMsg.Attachments[0].Filename != "video.mp4" {
		t.Fatalf("video parse = (%+v, %v)", videoMsg, ok)
	}

	// 5. richText mixed text + image
	richRaw := `{"conversationType":"2","conversationId":"grp-1","senderStaffId":"u1","msgId":"m5","msgtype":"richText","content":{"richText":[{"text":"see:"},{"pictureDownloadCode":"dc-rt"}]}}`
	richMsg, _, ok := parseCallbackMessage("dingtalk:d1", []byte(richRaw), now)
	if !ok || richMsg.ChatType != im.ChatTypeGroup || richMsg.Text != "see:" || len(richMsg.Attachments) != 1 || richMsg.Attachments[0].FileID != "dc-rt" {
		t.Fatalf("richText parse = (%+v, %v)", richMsg, ok)
	}

	// 6. quoted picture via isReplyMsg + repliedMsg
	quotePicRaw := `{"conversationType":"2","conversationId":"grp-1","senderStaffId":"u1","msgId":"m6","msgtype":"text","text":{"content":"explain"},"isReplyMsg":true,"repliedMsg":{"msgId":"q1","msgType":"picture","content":{"downloadCode":"dc-q"}}}`
	quotePic, _, ok := parseCallbackMessage("dingtalk:d1", []byte(quotePicRaw), now)
	if !ok || quotePic.Quote == nil || quotePic.Quote.RefID != "q1" || len(quotePic.Quote.Attachments) != 1 || quotePic.Quote.Attachments[0].FileID != "dc-q" {
		t.Fatalf("quote picture parse = (%+v, %v)", quotePic, ok)
	}

	// 7. quoted text nested under content.repliedMsg
	quoteTextRaw := `{"conversationType":"1","senderStaffId":"u1","msgId":"m7","msgtype":"text","text":{"content":"ok"},"content":{"repliedMsg":{"msgId":"q2","msgType":"text","content":{"text":"orig line"}}}}`
	quoteText, _, ok := parseCallbackMessage("dingtalk:d1", []byte(quoteTextRaw), now)
	if !ok || quoteText.Quote == nil || quoteText.Quote.Text != "orig line" {
		t.Fatalf("quote text parse = (%+v, %v)", quoteText, ok)
	}
}

func TestSendWebhookFallbackOpenAPIAndMediaUpload(t *testing.T) {
	var (
		mu            sync.Mutex
		tokenCalls    int
		webhookHits   int
		webhookFail   bool
		oToCalls      []map[string]any
		groupCalls    []map[string]any
		uploadTypes   []string
		failNextImage bool
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/oauth2/accessToken":
			mu.Lock()
			tokenCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": "tok-secret-value",
				"expireIn":    7200,
			})
		case "/webhook/ok":
			mu.Lock()
			webhookHits++
			fail := webhookFail
			mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"expired"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "errmsg": "ok"})
		case "/v1.0/robot/oToMessages/batchSend":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			oToCalls = append(oToCalls, body)
			rejectImg := failNextImage && body["msgKey"] == "sampleImageMsg"
			if rejectImg {
				failNextImage = false
			}
			mu.Unlock()
			if rejectImg {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "invalidImage", "message": "bad image"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"processQueryKey": "pqk-c2c"})
		case "/v1.0/robot/groupMessages/send":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			groupCalls = append(groupCalls, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"processQueryKey": "pqk-grp"})
		case "/media/upload":
			dtType := r.URL.Query().Get("type")
			mu.Lock()
			uploadTypes = append(uploadTypes, dtType)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "errmsg": "ok", "media_id": "mid-" + dtType})
		case "/v1.0/robot/messageFiles/download":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["robotCode"] != "robot-1" {
				t.Errorf("messageFiles/download robotCode = %q, want robot-1", body["robotCode"])
			}
			if body["downloadCode"] == "bad-404" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "NotFound", "message": "expired"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"downloadUrl": srv.URL + "/files/hello.bin"})
		case "/files/hello.bin":
			_, _ = w.Write([]byte("downloaded-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	ch, err := New(Config{
		ID:           "dingtalk:ding-1",
		ClientID:     "ding-1",
		ClientSecret: "sec-12345",
		RobotCode:    "robot-1",
		APIBaseURL:   srv.URL,
		OAPIBaseURL:  srv.URL,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 命中未过期 sessionWebhook。
	ch.cacheSessionWebhook(webhookKey{chatType: im.ChatTypeC2C, peerID: "u1"}, sessionWebhookEntry{
		URL:       srv.URL + "/webhook/ok",
		ExpiresAt: now.Add(5 * time.Minute),
	})
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "u1", Text: "# Title\nhello"}); err != nil {
		t.Fatalf("SendC2C via webhook: %v", err)
	}

	// 2. sessionWebhook 失败 -> 驱逐并回退 OpenAPI oToMessages/batchSend。
	mu.Lock()
	webhookFail = true
	mu.Unlock()
	res, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "u1", Text: "fallback msg"})
	if err != nil || res.MessageID != "pqk-c2c" {
		t.Fatalf("webhook fallback SendC2C = (%+v, %v)", res, err)
	}

	// 3. 群聊主动发送（无缓存 webhook）且超长文本按 3800 rune 分片。
	longText := strings.Repeat("a", 3000) + "\n" + strings.Repeat("b", 1200)
	resGrp, err := ch.SendGroup(context.Background(), im.OutboundMessage{PeerID: "conv-1", Text: longText})
	if err != nil || resGrp.MessageID != "pqk-grp" {
		t.Fatalf("group SendGroup = (%+v, %v)", resGrp, err)
	}

	// 4. 图片上传（首次 400 回退 sampleFile）与普通文件上传。
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "pic.png")
	if err := os.WriteFile(imgPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	failNextImage = true
	mu.Unlock()
	imgRes, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "u2", FilePath: imgPath})
	if err != nil || imgRes.MediaRefID != "pqk-c2c" {
		t.Fatalf("image fallback SendC2C = (%+v, %v)", imgRes, err)
	}

	docPath := filepath.Join(tmpDir, "doc.pdf")
	if err := os.WriteFile(docPath, []byte("pdf-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "u2", FilePath: docPath}); err != nil {
		t.Fatalf("file SendC2C: %v", err)
	}

	// 5. FetchAttachment：复用 token 缓存 + 404 标记 ErrPermanentDownload。
	rc, size, err := ch.FetchAttachment(context.Background(), im.InboundAttachment{FileID: "ok-code"})
	if err != nil {
		t.Fatalf("FetchAttachment: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotBytes) != "downloaded-bytes" || size != int64(len("downloaded-bytes")) {
		t.Fatalf("downloaded = (%q, %d)", string(gotBytes), size)
	}
	if _, _, err := ch.FetchAttachment(context.Background(), im.InboundAttachment{FileID: "bad-404"}); !errors.Is(err, im.ErrPermanentDownload) {
		t.Fatalf("expected ErrPermanentDownload for 404, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if webhookHits != 2 {
		t.Fatalf("webhookHits = %d, want 2", webhookHits)
	}
	if len(groupCalls) != 2 {
		t.Fatalf("groupCalls = %d, want 2 chunks", len(groupCalls))
	}
	if tokenCalls != 1 {
		t.Fatalf("expected cached access token reuse (1 call), got %d", tokenCalls)
	}
	if len(uploadTypes) != 3 || uploadTypes[0] != "image" || uploadTypes[1] != "file" || uploadTypes[2] != "file" {
		t.Fatalf("uploadTypes = %v, want [image file file]", uploadTypes)
	}
	if len(oToCalls) != 4 {
		t.Fatalf("oToCalls = %d, want 4 (fallback text + rejected image + fallback file + pdf file)", len(oToCalls))
	}
	for i, call := range groupCalls {
		if call["robotCode"] != "robot-1" {
			t.Fatalf("groupCalls[%d].robotCode = %v, want robot-1", i, call["robotCode"])
		}
	}
	for i, call := range oToCalls {
		if call["robotCode"] != "robot-1" {
			t.Fatalf("oToCalls[%d].robotCode = %v, want robot-1", i, call["robotCode"])
		}
	}
}

func TestStartFatalAuthAndRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"code":    "InvalidClientSecret",
			"message": "bad secret very-secret-token",
		})
	}))
	defer srv.Close()

	var logMu sync.Mutex
	var logs []string
	ch, err := New(Config{
		ID:           "dingtalk:d1",
		ClientID:     "d1",
		ClientSecret: "very-secret-token",
		RobotCode:    "robot-1",
		APIBaseURL:   srv.URL,
		OAPIBaseURL:  srv.URL,
		Logger: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	startErr := ch.Start(context.Background(), nil)
	if startErr == nil {
		t.Fatal("expected fatal auth error")
	}
	if strings.Contains(startErr.Error(), "very-secret-token") {
		t.Fatalf("client_secret leaked in error: %v", startErr)
	}
	logMu.Lock()
	defer logMu.Unlock()
	for _, entry := range logs {
		if strings.Contains(entry, "very-secret-token") {
			t.Fatalf("client_secret leaked in log: %q", entry)
		}
	}
}

func TestNewValidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		robotCode string
		wantErr   string
	}{
		{name: "empty robot_code", robotCode: "", wantErr: "robot_code"},
		{name: "blank robot_code", robotCode: "   ", wantErr: "robot_code"},
		{name: "whitespace robot_code", robotCode: "bad code", wantErr: "robot_code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Config{
				ID:           "dingtalk:d1",
				ClientID:     "d1",
				ClientSecret: "sec-1",
				RobotCode:    tc.robotCode,
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("New() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
