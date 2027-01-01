package qqbot

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/adapter/im"

	qqrobot "github.com/ProgramCX/GoQQBot/pkg/api/robot"
	qqconfig "github.com/ProgramCX/GoQQBot/pkg/config"
	qqmsg "github.com/ProgramCX/GoQQBot/pkg/message"
)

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
	var prepareBody map[string]any
	var partFinishBodies []map[string]any
	var mergeBody map[string]any
	var legacyUploadBody map[string]any
	var uploadedParts = make(map[string][]byte)
	var storageAuthHeaders []string

	rejectMsgIDOnce := true
	firstAuthFail := true
	prepareReturn404 := false
	msgSeqResp := 0

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/app/getAppAccessToken":
			n := tokCalls.Add(1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"access_token":"tok-old","expires_in":7200}`))
			} else {
				_, _ = w.Write([]byte(`{"access_token":"tok-new","expires_in":"7200"}`))
			}
		case r.URL.Path == "/v2/users/u1/messages":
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
			shouldRejectMsgID := rejectMsgIDOnce && body["msg_id"] != nil
			if shouldRejectMsgID {
				rejectMsgIDOnce = false
			}
			msgSeqResp++
			respSeq := msgSeqResp
			mu.Unlock()

			if shouldRejectMsgID {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"err_code":40034128,"message":"passive reply expired"}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"msg-%d","ext_info":{"ref_idx":"ref-out-%d"}}`, respSeq, respSeq)
		case r.URL.Path == "/v2/users/u1/upload_prepare":
			mu.Lock()
			use404 := prepareReturn404
			mu.Unlock()
			if use404 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"not found"}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			size, _ := strconv.ParseInt(fmt.Sprint(body["file_size"]), 10, 64)
			const blockSize = 4 * 1024 * 1024
			var parts []map[string]any
			for offset, idx := int64(0), 0; offset < size; offset, idx = offset+blockSize, idx+1 {
				partLen := min(int64(blockSize), size-offset)
				parts = append(parts, map[string]any{
					"index":         idx,
					"presigned_url": fmt.Sprintf("%s/storage/part/%d?sig=test", srv.URL, idx),
					"block_size":    strconv.FormatInt(partLen, 10),
				})
			}
			mu.Lock()
			prepareBody = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"upload_id":  "up-6mb",
				"block_size": strconv.Itoa(blockSize),
				"parts":      parts,
			})
		case strings.HasPrefix(r.URL.Path, "/storage/part/"):
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			storageAuthHeaders = append(storageAuthHeaders, r.Header.Get("Authorization"))
			uploadedParts[r.URL.Path] = data
			mu.Unlock()
			w.Header().Set("ETag", `"etag-ok"`)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/users/u1/upload_part_finish":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			partFinishBodies = append(partFinishBodies, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/v2/users/u1/files":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if body["upload_id"] != nil {
				mergeBody = body
			} else {
				legacyUploadBody = body
			}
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
	if _, ok := any(ch).(im.GroupChannel); ok {
		t.Fatal("qqbot.Channel must not implement im.GroupChannel yet")
	}

	// 1. 首次 401 自动刷 token + msg_id 被 40034128 拒绝后降级主动重发一次
	ch.limiter.observeInbound("in-1", time.Now())
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID:       "u1",
		ReplyToMsgID: "in-1",
		Text:         "hello",
	}); err != nil {
		t.Fatalf("SendC2C with fallback: %v", err)
	}
	if tokCalls.Load() != 2 {
		t.Fatalf("expected token refresh after 401, got %d token calls", tokCalls.Load())
	}
	if id, _ := ch.limiter.allocate("in-1"); id != "" {
		t.Fatal("rejected msg_id must be marked invalid")
	}
	mu.Lock()
	firstBody := msgBodies[0]
	msgBodies = nil
	mu.Unlock()
	md, _ := firstBody["markdown"].(map[string]any)
	if firstBody["msg_type"] != float64(2) || md["content"] != "hello" {
		t.Fatalf("first text send = %+v, want msg_type=2 markdown.content=hello", firstBody)
	}
	if _, hasContent := firstBody["content"]; hasContent {
		t.Fatalf("msg_type=2 must not include top-level content: %+v", firstBody)
	}

	// 2. 长文本自动拆分：不携带 message_reference，且捕获 ext_info.ref_idx
	longText := strings.Repeat("a", 1500) + "\n" + strings.Repeat("b", 1200)
	res, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID: "u1",
		Text:   longText,
	})
	if err != nil {
		t.Fatalf("SendC2C long text: %v", err)
	}
	chunks := im.SplitTextChunks(longText, DefaultChunkRunes)
	if len(chunks) != 2 {
		t.Fatalf("im.SplitTextChunks = %d chunks, want 2", len(chunks))
	}
	mu.Lock()
	if len(msgBodies) != 2 {
		t.Fatalf("expected 2 chunk requests, got %d", len(msgBodies))
	}
	for i, body := range msgBodies {
		if _, hasRef := body["message_reference"]; hasRef {
			t.Fatalf("chunk %d must not include message_reference: %+v", i, body)
		}
	}
	msgBodies = nil
	mu.Unlock()
	if res.RefID == "" || !strings.HasPrefix(res.RefID, "ref-out-") {
		t.Fatalf("expected SendResult.RefID from ext_info.ref_idx, got %+v", res)
	}

	// 3. 6MB (>5MB) 富媒体分片上传 + 同时携带 Text 时拆分两条发送且单独记录 MediaRefID（均不携带 message_reference）
	tmpDir := t.TempDir()
	bigPath := filepath.Join(tmpDir, "large.bin")
	bigData := bytes.Repeat([]byte("0123456789abcdef"), (6*1024*1024)/16)
	if err := os.WriteFile(bigPath, bigData, 0o600); err != nil {
		t.Fatal(err)
	}
	wantMD5 := md5.Sum(bigData)
	wantSHA1 := sha1.Sum(bigData)
	mediaRes, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID:   "u1",
		FilePath: bigPath,
		Text:     "caption text",
	})
	if err != nil {
		t.Fatalf("Send 6MB media+text: %v", err)
	}
	mu.Lock()
	if prepareBody["file_size"] != strconv.Itoa(len(bigData)) ||
		prepareBody["md5"] != hex.EncodeToString(wantMD5[:]) ||
		prepareBody["sha1"] != hex.EncodeToString(wantSHA1[:]) ||
		prepareBody["md5_10m"] != hex.EncodeToString(wantMD5[:]) {
		t.Fatalf("unexpected upload_prepare body: %+v", prepareBody)
	}
	if len(uploadedParts) != 2 || len(partFinishBodies) != 2 {
		t.Fatalf("expected 2 multipart chunks, got parts=%d finish=%d", len(uploadedParts), len(partFinishBodies))
	}
	for _, auth := range storageAuthHeaders {
		if auth != "" {
			t.Fatalf("presigned storage PUT must not send Authorization header, got %q", auth)
		}
	}
	if partFinishBodies[0]["part_index"] != float64(0) || partFinishBodies[1]["part_index"] != float64(1) {
		t.Fatalf("unexpected part_finish indices: %+v", partFinishBodies)
	}
	if mergeBody["upload_id"] != "up-6mb" || mergeBody["file_name"] != "large.bin" || mergeBody["srv_send_msg"] != false {
		t.Fatalf("unexpected merge body: %+v", mergeBody)
	}
	if len(msgBodies) != 2 {
		t.Fatalf("expected separate media + text sends, got %+v", msgBodies)
	}
	if msgBodies[0]["msg_type"] != float64(7) {
		t.Fatalf("first message must be media msg_type=7, got %+v", msgBodies[0])
	}
	if _, hasContent := msgBodies[0]["content"]; hasContent {
		t.Fatalf("msg_type=7 must not contain conflicting content: %+v", msgBodies[0])
	}
	if _, hasRef := msgBodies[0]["message_reference"]; hasRef {
		t.Fatalf("media message must not include message_reference: %+v", msgBodies[0])
	}
	if msgBodies[1]["msg_type"] != float64(2) {
		t.Fatalf("text message after media must be markdown, got %+v", msgBodies[1])
	}
	if _, hasRef := msgBodies[1]["message_reference"]; hasRef {
		t.Fatalf("text message after media must not include message_reference: %+v", msgBodies[1])
	}
	msgBodies = nil
	mu.Unlock()
	if mediaRes.MediaRefID == "" || mediaRes.RefID == "" || mediaRes.MediaRefID == mediaRes.RefID {
		t.Fatalf("expected distinct MediaRefID and RefID, got %+v", mediaRes)
	}

	// 5. /upload_prepare 返回 404 时小文件回退 base64 file_data 上传
	mu.Lock()
	prepareReturn404 = true
	mu.Unlock()
	imgPath := filepath.Join(tmpDir, "shot.png")
	rawImg := []byte("fake-png-bytes")
	if err := os.WriteFile(imgPath, rawImg, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID:   "u1",
		FilePath: imgPath,
	}); err != nil {
		t.Fatalf("SendC2C small media fallback: %v", err)
	}
	mu.Lock()
	gotFileData, _ := legacyUploadBody["file_data"].(string)
	gotFileType, _ := legacyUploadBody["file_type"].(float64)
	gotSrvSend, _ := legacyUploadBody["srv_send_msg"].(bool)
	mu.Unlock()
	if gotFileType != 1 || gotSrvSend || gotFileData != base64.StdEncoding.EncodeToString(rawImg) {
		t.Fatalf("unexpected fallback upload payload: type=%v srv_send=%v data=%q", gotFileType, gotSrvSend, gotFileData)
	}

	// 6. 0 字节文件直接拒绝
	emptyPath := filepath.Join(tmpDir, "empty.bin")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID:   "u1",
		FilePath: emptyPath,
	}); err == nil {
		t.Fatal("expected error for 0-byte file")
	}

	// 7. NotifyTyping msg_type=6 + input_notify
	if err := ch.NotifyTyping(context.Background(), "u1", "", 60); err != nil {
		t.Fatalf("NotifyTyping: %v", err)
	}
	mu.Lock()
	last := msgBodies[len(msgBodies)-1]
	mu.Unlock()
	notify, _ := last["input_notify"].(map[string]any)
	if last["msg_type"] != float64(6) || notify["input_type"] != float64(1) || notify["input_second"] != float64(60) {
		t.Fatalf("NotifyTyping payload = %+v, want msg_type=6 input_notify={1,60}", last)
	}
	if len(apiPaths) == 0 {
		t.Fatal("expected API calls")
	}
}

func TestSendMarkdownAndFallbackToPlainText(t *testing.T) {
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
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID: "u-md",
		Text:   "**bold** title",
	}); err != nil {
		t.Fatalf("normal markdown SendC2C: %v", err)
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

	// 2. msg_type=2 被 50056 拒绝后自动降级为 msg_type=0 并递增 msg_seq (1 -> 2)，均不携带 message_reference
	ch.limiter.observeInbound("in-md-1", time.Now())
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID:       "u-md",
		ReplyToMsgID: "in-md-1",
		Text:         "# heading",
	}); err != nil {
		t.Fatalf("markdown fallback SendC2C: %v", err)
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
	if _, hasRef := bodies[0]["message_reference"]; hasRef {
		t.Fatalf("msg_type=2 must not include message_reference: %+v", bodies[0])
	}
	if _, hasRef := bodies[1]["message_reference"]; hasRef {
		t.Fatalf("msg_type=0 fallback must not include message_reference: %+v", bodies[1])
	}
	if _, hasMD := bodies[1]["markdown"]; hasMD {
		t.Fatalf("msg_type=0 fallback must not include markdown: %+v", bodies[1])
	}
	bodies = nil
	rejectMode = "moderation"
	mu.Unlock()

	// 3. 非 markdown 错误（40034006 内容违规）不降级重试，直接返回错误
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{
		PeerID: "u-md",
		Text:   "blocked text",
	}); err == nil {
		t.Fatal("expected error for 40034006 moderation failure")
	}
	mu.Lock()
	if len(bodies) != 1 || bodies[0]["msg_type"] != float64(2) {
		t.Fatalf("non-markdown error must not retry as msg_type=0, got %+v", bodies)
	}
	mu.Unlock()
}

func TestConvertC2CReceivedQuotesAndAttachments(t *testing.T) {
	ch, err := New(Config{ID: "qq:conv", AppID: "123", AppSecret: "sec"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. 正常消息 + message_scene.ext msg_idx + 直带附件
	recNormal, err := qqmsg.DecodeReceived(qqmsg.C2C_MESSAGE_CREATE, []byte(`{
		"id": "m-norm",
		"content": "  hello world  ",
		"timestamp": "2026-12-19T10:00:00+08:00",
		"author": {"user_openid": "u-open"},
		"message_scene": {"ext": ["msg_idx=idx-norm"]},
		"attachments": [{"url": "https://example.com/a.png", "filename": "a.png", "content_type": "image/png", "size": 42}]
	}`))
	if err != nil {
		t.Fatalf("DecodeReceived normal: %v", err)
	}
	msg, ok := ch.convertC2CReceived(recNormal)
	if !ok {
		t.Fatal("expected normal message to convert")
	}
	if msg.PeerID != "u-open" || msg.MessageID != "m-norm" || msg.RefID != "idx-norm" || msg.Text != "hello world" || msg.Quote != nil {
		t.Fatalf("unexpected normal message: %+v", msg)
	}
	if len(msg.Attachments) != 1 || msg.Attachments[0].URL != "https://example.com/a.png" || msg.Attachments[0].ContentType != "image/png" {
		t.Fatalf("unexpected attachments: %+v", msg.Attachments)
	}

	// 2. 跳过 bot 消息
	recBot, err := qqmsg.DecodeReceived(qqmsg.C2C_MESSAGE_CREATE, []byte(`{
		"id": "m-bot",
		"content": "ignored",
		"author": {"user_openid": "u-bot", "bot": true}
	}`))
	if err != nil {
		t.Fatalf("DecodeReceived bot: %v", err)
	}
	if _, ok := ch.convertC2CReceived(recBot); ok {
		t.Fatal("expected bot message to be skipped")
	}

	// 3. 语音附件 url 为空时回退 voice_wav_url 并保留 asr_refer_text
	recVoice, err := qqmsg.DecodeReceived(qqmsg.C2C_MESSAGE_CREATE, []byte(`{
		"id": "m-voice",
		"content": "",
		"author": {"user_openid": "u-v"},
		"attachments": [{"voice_wav_url": "https://example.com/v.wav", "filename": "v.silk", "content_type": "voice", "asr_refer_text": "你好"}]
	}`))
	if err != nil {
		t.Fatalf("DecodeReceived voice: %v", err)
	}
	vMsg, ok := ch.convertC2CReceived(recVoice)
	if !ok || len(vMsg.Attachments) != 1 || vMsg.Attachments[0].URL != "https://example.com/v.wav" || vMsg.Attachments[0].ASRReferText != "你好" {
		t.Fatalf("unexpected voice message: ok=%v msg=%+v", ok, vMsg)
	}

	// 4. message_type=103 引用消息：递归文本、附件、ARK prompt，/goal 文本保持干净独立不拼 [Quoted: ...]
	recQuote, err := qqmsg.DecodeReceived(qqmsg.C2C_MESSAGE_CREATE, []byte(`{
		"id": "m-quoted",
		"content": "/goal summarize this",
		"timestamp": "2026-12-19T10:05:00+08:00",
		"message_type": 103,
		"author": {"user_openid": "u-q"},
		"message_scene": {"ext": ["msg_idx=idx-cur", "ref_msg_idx=idx-quoted"]},
		"msg_elements": [{
			"msg_idx": "idx-elem",
			"content": "outer quote",
			"attachments": [{"url": "https://example.com/q.png", "filename": "q.png", "content_type": "image/png"}],
			"msg_elements": [{
				"content": "",
				"ark_data": {"prompt": "card prompt"}
			}]
		}]
	}`))
	if err != nil {
		t.Fatalf("DecodeReceived quote: %v", err)
	}
	qMsg, ok := ch.convertC2CReceived(recQuote)
	if !ok {
		t.Fatal("expected quoted message to convert")
	}
	if qMsg.Text != "/goal summarize this" {
		t.Fatalf("msg.Text must stay clean without [Quoted: ...] prefix, got %q", qMsg.Text)
	}
	if qMsg.RefID != "idx-cur" {
		t.Fatalf("RefID = %q, want idx-cur", qMsg.RefID)
	}
	if qMsg.Quote == nil {
		t.Fatal("expected Quote to be populated")
	}
	if qMsg.Quote.RefID != "idx-quoted" {
		t.Fatalf("Quote.RefID = %q, want idx-quoted", qMsg.Quote.RefID)
	}
	if qMsg.Quote.Text != "outer quote\ncard prompt" {
		t.Fatalf("Quote.Text = %q, want %q", qMsg.Quote.Text, "outer quote\ncard prompt")
	}
	if len(qMsg.Quote.Attachments) != 1 || qMsg.Quote.Attachments[0].URL != "https://example.com/q.png" {
		t.Fatalf("unexpected Quote.Attachments: %+v", qMsg.Quote.Attachments)
	}

	// 5. 缺少 ref_msg_idx 时回退首个元素 msg_idx，且超过 8 层深度被截断
	nested := `{"content":"too-deep"}`
	for i := 0; i < 9; i++ {
		nested = fmt.Sprintf(`{"msg_idx":"elem-%d","content":"lvl-%d","msg_elements":[%s]}`, i, i, nested)
	}
	recDeep, err := qqmsg.DecodeReceived(qqmsg.C2C_MESSAGE_CREATE, []byte(fmt.Sprintf(`{
		"id": "m-deep",
		"content": "hi",
		"author": {"user_openid": "u-d"},
		"msg_elements": [%s]
	}`, nested)))
	if err != nil {
		t.Fatalf("DecodeReceived deep: %v", err)
	}
	dMsg, ok := ch.convertC2CReceived(recDeep)
	if !ok || dMsg.Quote == nil {
		t.Fatalf("expected deep quote, got ok=%v msg=%+v", ok, dMsg)
	}
	if dMsg.Quote.RefID != "elem-8" {
		t.Fatalf("expected fallback Quote.RefID elem-8, got %q", dMsg.Quote.RefID)
	}
	if strings.Contains(dMsg.Quote.Text, "too-deep") {
		t.Fatalf("expected depth > 8 to be truncated, got %q", dMsg.Quote.Text)
	}
}

func TestStartCancellationTerminalAuthErrorAndOnReady(t *testing.T) {
	// 1. OnReady + ctx 取消返回 nil（/gateway 返回 500 避免任何真实 WebSocket 拨号）
	readyCh := make(chan string, 1)
	srvReady := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app/getAppAccessToken":
			_, _ = w.Write([]byte(`{"access_token":"tok-start","expires_in":7200}`))
		case "/users/@me":
			_, _ = w.Write([]byte(`{"id":"bot-42","username":"HyperBot","bot":true}`))
		case "/gateway":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"offline for test"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srvReady.Close()

	chReady, err := New(Config{
		ID:         "qq:ready",
		AppID:      "123",
		AppSecret:  "sec",
		BaseURL:    srvReady.URL,
		HTTPClient: srvReady.Client(),
		OnReady: func(botID, username string) {
			select {
			case readyCh <- botID + ":" + username:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	chReady.wsConfig = qqconfig.WebSocket{
		Reconnect: qqconfig.Reconnect{
			InitialDelay: 50 * time.Millisecond,
			MaxDelay:     100 * time.Millisecond,
		},
	}
	chReady.readyGrace = 20 * time.Millisecond
	chReady.readyProbeInit = 10 * time.Millisecond
	chReady.readyProbeMax = 20 * time.Millisecond

	hookReadyCh := make(chan struct{}, 2)
	chReady.SetOnReady(func() {
		select {
		case hookReadyCh <- struct{}{}:
		default:
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- chReady.Start(ctx, func(context.Context, im.InboundMessage) {})
	}()

	select {
	case got := <-readyCh:
		if got != "bot-42:HyperBot" {
			t.Fatalf("OnReady = %q, want bot-42:HyperBot", got)
		}
	case err := <-done:
		t.Fatalf("Start exited before OnReady: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for OnReady")
	}

	// /gateway 返回 500 时即使 /users/@me 成功，也不得抢跑触发 ReadyHook。
	select {
	case <-hookReadyCh:
		cancel()
		t.Fatal("ReadyHook must not fire when /gateway is unavailable")
	case <-time.After(80 * time.Millisecond):
		cancel()
	}

	if err := <-done; err != nil {
		t.Fatalf("expected nil on ctx cancellation, got %v", err)
	}

	// 2. 认证错误码 100016 触发终端错误立即返回且不得触发 ReadyHook
	srvAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":100016,"message":"invalid app secret"}`))
	}))
	defer srvAuth.Close()

	chAuth, err := New(Config{
		ID:         "qq:auth",
		AppID:      "123",
		AppSecret:  "bad-sec",
		BaseURL:    srvAuth.URL,
		HTTPClient: srvAuth.Client(),
	})
	if err != nil {
		t.Fatalf("New auth: %v", err)
	}
	authHookCh := make(chan struct{}, 1)
	chAuth.SetOnReady(func() {
		select {
		case authHookCh <- struct{}{}:
		default:
		}
	})

	authCtx, authCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer authCancel()
	startErr := chAuth.Start(authCtx, func(context.Context, im.InboundMessage) {})
	if startErr == nil || !strings.Contains(startErr.Error(), "100016") {
		t.Fatalf("expected terminal 100016 auth error, got %v", startErr)
	}
	select {
	case <-authHookCh:
		t.Fatal("ReadyHook must not fire on terminal auth error")
	default:
	}
}

func TestReadyHookGatewayProbeAndGrace(t *testing.T) {
	t.Run("transient /gateway 500 recovers and triggers ReadyHook after grace", func(t *testing.T) {
		var gwCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/app/getAppAccessToken":
				_, _ = w.Write([]byte(`{"access_token":"tok-ok","expires_in":7200}`))
			case "/gateway":
				if gwCount.Add(1) == 1 {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"transient"}`))
					return
				}
				_, _ = w.Write([]byte(`{"url":"wss://gateway.qq.test/ws"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ch, err := New(Config{
			ID:         "qq:probe-retry",
			AppID:      "123",
			AppSecret:  "sec",
			BaseURL:    srv.URL,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ch.readyProbeInit = 10 * time.Millisecond
		ch.readyProbeMax = 20 * time.Millisecond
		ch.readyGrace = 20 * time.Millisecond

		hookCh := make(chan struct{}, 1)
		ch.SetOnReady(func() {
			select {
			case hookCh <- struct{}{}:
			default:
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ch.waitGatewayAndNotifyReady(ctx)

		if gwCount.Load() < 2 {
			t.Fatalf("expected /gateway retry count >= 2, got %d", gwCount.Load())
		}
		select {
		case <-hookCh:
		default:
			t.Fatal("expected ReadyHook to fire after /gateway recovered and grace elapsed")
		}
	})

	t.Run("ctx cancel during readyGrace suppresses ReadyHook", func(t *testing.T) {
		probed := make(chan struct{})
		var probeOnce sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/app/getAppAccessToken":
				_, _ = w.Write([]byte(`{"access_token":"tok-grace","expires_in":7200}`))
			case "/gateway":
				probeOnce.Do(func() { close(probed) })
				_, _ = w.Write([]byte(`{"url":"wss://gateway.qq.test/ws"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ch, err := New(Config{
			ID:         "qq:probe-cancel",
			AppID:      "123",
			AppSecret:  "sec",
			BaseURL:    srv.URL,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ch.readyGrace = 300 * time.Millisecond
		ch.readyProbeInit = 10 * time.Millisecond
		ch.readyProbeMax = 20 * time.Millisecond

		hookCh := make(chan struct{}, 1)
		ch.SetOnReady(func() {
			select {
			case hookCh <- struct{}{}:
			default:
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			ch.waitGatewayAndNotifyReady(ctx)
		}()

		select {
		case <-probed:
			cancel()
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("timed out waiting for /gateway probe")
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("waitGatewayAndNotifyReady did not exit promptly on cancel")
		}
		select {
		case <-hookCh:
			t.Fatal("ReadyHook must not fire when ctx is cancelled during readyGrace")
		default:
		}
	})

	t.Run("Start terminal error during grace cancels ReadyHook", func(t *testing.T) {
		var gwCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/app/getAppAccessToken":
				_, _ = w.Write([]byte(`{"access_token":"tok-term","expires_in":7200}`))
			case "/users/@me":
				_, _ = w.Write([]byte(`{"id":"bot-term","username":"HyperBot","bot":true}`))
			case "/gateway":
				if gwCount.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"url":"wss://127.0.0.1:1/ws"}`))
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":100016,"message":"invalid"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ch, err := New(Config{
			ID:         "qq:probe-term",
			AppID:      "123",
			AppSecret:  "sec",
			BaseURL:    srv.URL,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ch.wsConfig = qqconfig.WebSocket{
			DialTimeout: 200 * time.Millisecond,
			Reconnect: qqconfig.Reconnect{
				InitialDelay: 10 * time.Millisecond,
				MaxDelay:     20 * time.Millisecond,
			},
		}
		ch.readyGrace = 500 * time.Millisecond
		ch.readyProbeInit = 10 * time.Millisecond
		ch.readyProbeMax = 20 * time.Millisecond

		hookCh := make(chan struct{}, 1)
		ch.SetOnReady(func() {
			select {
			case hookCh <- struct{}{}:
			default:
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = ch.Start(ctx, nil)
		if err == nil || !strings.Contains(err.Error(), "100016") {
			t.Fatalf("expected terminal 100016 error from Start, got %v", err)
		}
		select {
		case <-hookCh:
			t.Fatal("ReadyHook must not fire when Start hits terminal error during grace")
		default:
		}
	})
}

func TestSyncCommandsCreateSkipAndUpdate(t *testing.T) {
	var mu sync.Mutex
	var reqLog []string
	var panels []qqrobot.PanelRecord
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
				_ = json.NewEncoder(w).Encode(qqrobot.PanelPage{
					Records: []qqrobot.PanelRecord{{
						ID:         "p-other",
						Scope:      qqrobot.ScopeC2C,
						TargetType: qqrobot.TargetAll,
						Panel:      qqrobot.Panel{Remark: "other:bot", Items: []qqrobot.PanelItem{{Type: qqrobot.PanelCommand, Name: "/other"}}},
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
			_ = json.NewEncoder(w).Encode(qqrobot.PanelPage{
				Records:    append([]qqrobot.PanelRecord(nil), panels...),
				NextCursor: "",
				IsEnd:      true,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v2/panels":
			var body qqrobot.CreatePanelRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode POST body: %v", err)
			}
			var raw map[string]any
			rawBytes, _ := json.Marshal(body)
			_ = json.Unmarshal(rawBytes, &raw)
			lastCreate = raw

			id := "p-hyperbot-" + string(rune('0'+nextID))
			nextID++
			panels = append(panels, qqrobot.PanelRecord{
				ID:         id,
				Scope:      body.Scope,
				TargetType: body.TargetType,
				Panel:      body.Panel,
				Version:    body.Panel.Version,
			})
			_ = json.NewEncoder(w).Encode(qqrobot.CreatePanelResult{ID: id})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/panels/"):
			id := strings.TrimPrefix(r.URL.Path, "/v2/panels/")
			var body struct {
				Panel qqrobot.Panel `json:"panel"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode PUT body: %v", err)
			}
			rawBytes, _ := json.Marshal(body)
			_ = json.Unmarshal(rawBytes, &lastUpdate)
			found := false
			for i := range panels {
				if panels[i].ID == id {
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
			_, _ = w.Write([]byte(`{"version":2}`))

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

	cmdsV1 := []im.Command{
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
		reqLog[0] != "GET /v2/panels?limit=50&scope=c2c" ||
		reqLog[1] != "GET /v2/panels?cursor=cur-2&limit=50&scope=c2c" ||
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
	if len(reqLog) != 2 || reqLog[0] != "GET /v2/panels?limit=50&scope=c2c" || reqLog[1] != "GET /v2/panels?cursor=cur-2&limit=50&scope=c2c" {
		t.Fatalf("noop sync must only GET panels, got %v", reqLog)
	}
	reqLog = nil
	mu.Unlock()

	// 3. 指令变更后同步：调用 PUT /v2/panels/{panel_id} 并包裹 {"panel": ...} 且递增 version=2
	cmdsV2 := append(append([]im.Command(nil), cmdsV1...), im.Command{Command: "/ping", Description: "连通性测试"})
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
