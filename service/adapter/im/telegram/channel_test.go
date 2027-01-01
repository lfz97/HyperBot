package telegram

import (
	"context"
	"encoding/json"
	"errors"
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
	tgmodels "github.com/go-telegram/bot/models"
)

func TestMarkdownToTelegramHTML(t *testing.T) {
	in := "# Title & <Heading>\n\n" +
		"> quote line 1\n" +
		"> quote line 2\n\n" +
		"hello **bold** *italic* ~~strike~~ `a < b & c` snake_case_var [docs](https://example.com/a?x=1&y=2) [bad](javascript:alert(1))\n\n" +
		"```go\nfmt.Println(\"<x> & y\")\n```"

	got := markdownToTelegramHTML(in)
	for _, want := range []string{
		"<b>Title &amp; &lt;Heading&gt;</b>",
		"<blockquote>quote line 1\nquote line 2</blockquote>",
		"<b>bold</b>",
		"<i>italic</i>",
		"<s>strike</s>",
		"<code>a &lt; b &amp; c</code>",
		"snake_case_var",
		`<a href="https://example.com/a?x=1&amp;y=2">docs</a>`,
		"[bad](javascript:alert(1))",
		`<pre><code class="language-go">fmt.Println(&#34;&lt;x&gt; &amp; y&#34;)</code></pre>`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("markdownToTelegramHTML missing %q\ngot:\n%s", want, got)
		}
	}

	if utf16Len("a😀b") != 4 {
		t.Fatalf("utf16Len(a😀b) = %d, want 4", utf16Len("a😀b"))
	}
	unclosed := markdownToTelegramHTML("```py\nx = 1 < 2\n")
	if !strings.Contains(unclosed, `<pre><code class="language-py">x = 1 &lt; 2`) {
		t.Fatalf("unclosed fence not safely closed: %q", unclosed)
	}

	edge := markdownToTelegramHTML("slot \x00TGSLOT0\x00 ***both*** ``a `b` c`` [wiki](https://en.wikipedia.org/wiki/Foo_(bar))")
	for _, want := range []string{
		"\x00TGSLOT0\x00",
		"<i><b>both</b></i>",
		"<code>a `b` c</code>",
		`<a href="https://en.wikipedia.org/wiki/Foo_(bar)">wiki</a>`,
	} {
		if !strings.Contains(edge, want) {
			t.Fatalf("markdownToTelegramHTML edge missing %q\ngot:\n%s", want, edge)
		}
	}
}

func TestSendTextHTMLFallbackChunkingAndMediaUpload(t *testing.T) {
	const testToken = "123456:TEST_SECRET_TOKEN"
	var mu sync.Mutex
	var msgBodies []map[string]any
	var actions []map[string]any
	var syncedCmds []tgmodels.BotCommand
	var uploads []struct {
		path      string
		field     string
		fileName  string
		caption   string
		parseMode string
		body      string
	}
	rejectHTMLOnce := true
	rejectPhotoOnce := false
	nextMsgID := 100

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		prefix := "/bot" + testToken + "/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":404,"description":"bad path"}`))
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
			t.Errorf("ParseMultipartForm: %v", err)
		}
		method := strings.TrimPrefix(r.URL.Path, prefix)
		switch method {
		case "sendMessage":
			body := map[string]any{
				"chat_id": r.FormValue("chat_id"),
				"text":    r.FormValue("text"),
			}
			if pm := r.FormValue("parse_mode"); pm != "" {
				body["parse_mode"] = pm
			}
			mu.Lock()
			msgBodies = append(msgBodies, body)
			shouldFailHTML := rejectHTMLOnce && body["parse_mode"] == "HTML"
			if shouldFailHTML {
				rejectHTMLOnce = false
			}
			nextMsgID++
			id := nextMsgID
			mu.Unlock()
			if shouldFailHTML {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": id}})

		case "sendPhoto", "sendDocument", "sendVoice":
			field := "document"
			if method == "sendPhoto" {
				field = "photo"
			} else if method == "sendVoice" {
				field = "voice"
			}
			file, fh, err := r.FormFile(field)
			if err != nil {
				t.Errorf("FormFile(%s): %v", field, err)
			}
			var raw []byte
			if file != nil {
				raw, _ = io.ReadAll(file)
				_ = file.Close()
			}
			mu.Lock()
			uploads = append(uploads, struct {
				path      string
				field     string
				fileName  string
				caption   string
				parseMode string
				body      string
			}{
				path:      method,
				field:     field,
				fileName:  fh.Filename,
				caption:   r.FormValue("caption"),
				parseMode: r.FormValue("parse_mode"),
				body:      string(raw),
			})
			failPhoto := rejectPhotoOnce && method == "sendPhoto"
			if failPhoto {
				rejectPhotoOnce = false
			}
			nextMsgID++
			id := nextMsgID
			mu.Unlock()
			if failPhoto {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"PHOTO_INVALID_DIMENSIONS"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": id}})

		case "sendChatAction":
			body := map[string]any{
				"chat_id": r.FormValue("chat_id"),
				"action":  r.FormValue("action"),
			}
			mu.Lock()
			actions = append(actions, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))

		case "setMyCommands":
			var cmds []tgmodels.BotCommand
			if err := json.Unmarshal([]byte(r.FormValue("commands")), &cmds); err != nil {
				t.Errorf("unmarshal commands form field: %v", err)
			}
			mu.Lock()
			syncedCmds = cmds
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":404,"description":"unknown method"}`))
		}
	}))
	defer srv.Close()

	ch, err := New(Config{ID: "telegram:123456", BotToken: testToken, BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, ok := any(ch).(im.GroupChannel); ok {
		t.Fatal("telegram.Channel must not implement im.GroupChannel yet")
	}

	// 1. HTML 被拒后降级纯文本
	res, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "42", Text: "**hi**"})
	if err != nil {
		t.Fatalf("SendC2C HTML fallback: %v", err)
	}
	if res.MessageID != "102" || res.RefID != "102" {
		t.Fatalf("unexpected fallback SendResult: %+v", res)
	}
	mu.Lock()
	if len(msgBodies) != 2 || msgBodies[0]["parse_mode"] != "HTML" || msgBodies[1]["parse_mode"] != nil || msgBodies[1]["text"] != "**hi**" {
		t.Fatalf("unexpected HTML fallback sequence: %+v", msgBodies)
	}
	msgBodies = nil
	mu.Unlock()

	// 2. 长文本自动分片
	longText := strings.Repeat("a", 3000) + "\n" + strings.Repeat("b", 2000)
	if _, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "42", Text: longText}); err != nil {
		t.Fatalf("SendC2C long text: %v", err)
	}
	mu.Lock()
	if len(msgBodies) != 2 {
		t.Fatalf("expected 2 text chunks, got %d", len(msgBodies))
	}
	msgBodies = nil
	mu.Unlock()

	// 3. 短标题图片：inline HTML caption
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "pic.png")
	if err := os.WriteFile(imgPath, []byte("png-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	imgRes, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "42", FilePath: imgPath, Text: "**cap**"})
	if err != nil {
		t.Fatalf("SendC2C photo with caption: %v", err)
	}
	if imgRes.MediaRefID == "" || imgRes.RefID != imgRes.MediaRefID {
		t.Fatalf("unexpected inline caption media result: %+v", imgRes)
	}
	mu.Lock()
	if len(uploads) != 1 || uploads[0].path != "sendPhoto" || uploads[0].caption != "<b>cap</b>" || uploads[0].parseMode != "HTML" || uploads[0].body != "png-data" {
		t.Fatalf("unexpected photo upload: %+v", uploads)
	}
	uploads = nil
	mu.Unlock()

	// 4. 长文本 + 图片：sendPhoto 失败回退 sendDocument，且分别记录 MediaRefID 和 RefID
	mu.Lock()
	rejectPhotoOnce = true
	mu.Unlock()
	longCap := strings.Repeat("c", 1200)
	splitRes, err := ch.SendC2C(context.Background(), im.OutboundMessage{PeerID: "42", FilePath: imgPath, Text: longCap})
	if err != nil {
		t.Fatalf("Send photo fallback+long text: %v", err)
	}
	if splitRes.MediaRefID == "" || splitRes.RefID == "" || splitRes.MediaRefID == splitRes.RefID {
		t.Fatalf("expected distinct MediaRefID and RefID, got %+v", splitRes)
	}
	mu.Lock()
	if len(uploads) != 2 || uploads[0].path != "sendPhoto" || uploads[1].path != "sendDocument" || uploads[1].caption != "" {
		t.Fatalf("unexpected photo->document fallback uploads: %+v", uploads)
	}
	if len(msgBodies) != 1 {
		t.Fatalf("expected follow-up text sendMessage, got %+v", msgBodies)
	}
	mu.Unlock()

	// 5. NotifyTyping + SyncCommands
	if err := ch.NotifyTyping(context.Background(), "42", "", 60); err != nil {
		t.Fatalf("NotifyTyping: %v", err)
	}
	if err := ch.SyncCommands(context.Background(), []im.Command{
		{Command: "/goal", Description: "start goal"},
		{Command: "/reload", Description: "reload agent"},
		{Command: "/bad-name!", Description: "should skip"},
	}); err != nil {
		t.Fatalf("SyncCommands: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(actions) != 1 || actions[0]["action"] != "typing" || actions[0]["chat_id"] != "42" {
		t.Fatalf("unexpected sendChatAction calls: %+v", actions)
	}
	if len(syncedCmds) != 2 || syncedCmds[0].Command != "goal" || syncedCmds[1].Command != "reload" {
		t.Fatalf("unexpected syncedCmds: %+v", syncedCmds)
	}
}

func TestFetchAttachmentGetFileSuccessPermanentErrorAndTokenRedaction(t *testing.T) {
	const testToken = "999888:SECRET_NEVER_LEAK"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + testToken + "/getFile":
			if err := r.ParseMultipartForm(8 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
				t.Errorf("ParseMultipartForm: %v", err)
			}
			fileID := r.FormValue("file_id")
			if fileID == "too-big" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: file is too big bot` + testToken + `"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": fileID, "file_path": "docs/log.txt"}})
		case "/file/bot" + testToken + "/docs/log.txt":
			_, _ = w.Write([]byte("telegram-log-payload"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ch, err := New(Config{ID: "telegram:999888", BotToken: testToken, BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rc, length, err := ch.FetchAttachment(context.Background(), im.InboundAttachment{FileID: "ok-file"})
	if err != nil {
		t.Fatalf("FetchAttachment(ok-file): %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "telegram-log-payload" || length != int64(len("telegram-log-payload")) {
		t.Fatalf("unexpected downloaded data: %q len=%d", string(data), length)
	}

	_, _, err = ch.FetchAttachment(context.Background(), im.InboundAttachment{FileID: "too-big"})
	if !errors.Is(err, im.ErrPermanentDownload) {
		t.Fatalf("expected ErrPermanentDownload for HTTP 400 getFile, got %v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("error leaked bot token: %q", err.Error())
	}
}

func TestLongPollingLifecycleConvertQuoteAttachmentsAndFatalAuth(t *testing.T) {
	const testToken = "555666:POLL_SECRET"
	var pollCount atomic.Int32
	var gotOffsets []int64
	var mu sync.Mutex
	gotMsgs := make(chan im.InboundMessage, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := r.ParseMultipartForm(8 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
			t.Errorf("ParseMultipartForm: %v", err)
		}
		method := strings.TrimPrefix(r.URL.Path, "/bot"+testToken+"/")
		switch method {
		case "getMe":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"id": 555666, "is_bot": true, "username": "HyperTestBot"}})
		case "deleteWebhook":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "getUpdates":
			var offset int64
			if raw := r.FormValue("offset"); raw != "" {
				parsed, err := strconv.ParseInt(raw, 10, 64)
				if err != nil {
					t.Errorf("parse offset %q: %v", raw, err)
				}
				offset = parsed
			}
			mu.Lock()
			gotOffsets = append(gotOffsets, offset)
			mu.Unlock()
			n := pollCount.Add(1)
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"result": []map[string]any{
						// 群消息应忽略
						{"update_id": 10, "message": map[string]any{"message_id": 1, "chat": map[string]any{"id": -100, "type": "group"}, "from": map[string]any{"id": 7}, "text": "ignore group"}},
						// Bot 自身消息应忽略
						{"update_id": 11, "message": map[string]any{"message_id": 2, "chat": map[string]any{"id": 42, "type": "private"}, "from": map[string]any{"id": 555666, "is_bot": true}, "text": "ignore bot"}},
						// 私聊引用历史图片 + /goal@hypertestbot 指令
						{"update_id": 12, "message": map[string]any{
							"message_id": 3,
							"date":       1730000000,
							"chat":       map[string]any{"id": 42, "type": "private"},
							"from":       map[string]any{"id": 42, "is_bot": false},
							"text":       "/goal@hypertestbot analyze photo",
							"quote":      map[string]any{"text": "selected snippet"},
							"reply_to_message": map[string]any{
								"message_id": 2,
								"text":       "original text",
								"photo": []map[string]any{
									{"file_id": "small-id", "width": 100, "height": 100, "file_size": 100},
									{"file_id": "large-id", "width": 800, "height": 600, "file_size": 5000},
								},
							},
						}},
					},
				})
				return
			}
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized ` + testToken + `"}`))
		}
	}))
	defer srv.Close()

	readyCh := make(chan string, 1)
	ch, err := New(Config{
		ID:          "telegram:555666",
		BotToken:    testToken,
		BaseURL:     srv.URL,
		HTTPClient:  srv.Client(),
		PollTimeout: 5,
		OnReady: func(botID, username string) {
			readyCh <- botID + ":" + username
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

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ch.Start(ctx, func(_ context.Context, msg im.InboundMessage) {
			gotMsgs <- msg
		})
	}()

	select {
	case ready := <-readyCh:
		if ready != "555666:HyperTestBot" {
			t.Fatalf("OnReady = %q", ready)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnReady")
	}

	select {
	case <-hookReadyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SetOnReady hook")
	}

	select {
	case msg := <-gotMsgs:
		if msg.PeerID != "42" || msg.SenderID != "42" || msg.MessageID != "3" || msg.RefID != "3" {
			t.Fatalf("unexpected inbound ids: %+v", msg)
		}
		if msg.Text != "/goal analyze photo" {
			t.Fatalf("msg.Text = %q, want %q", msg.Text, "/goal analyze photo")
		}
		if msg.Quote == nil || msg.Quote.RefID != "2" || msg.Quote.Text != "selected snippet" || len(msg.Quote.Attachments) != 1 || msg.Quote.Attachments[0].FileID != "large-id" {
			t.Fatalf("unexpected quote: %+v", msg.Quote)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for converted private message")
	}

	// 等第二轮轮询发出，确认 offset 已推进到 13
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(gotOffsets)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start cancel error: %v", err)
	}
	mu.Lock()
	if len(gotOffsets) < 2 || gotOffsets[0] != 0 || gotOffsets[1] != 13 {
		t.Fatalf("unexpected polling offsets: %v", gotOffsets)
	}
	mu.Unlock()

	// getMe 阶段 401 致命认证错误且脱敏 token，且不得触发 ReadyHook
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized ` + testToken + `"}`))
	}))
	defer badSrv.Close()
	badCh, _ := New(Config{ID: "telegram:555666", BotToken: testToken, BaseURL: badSrv.URL, HTTPClient: badSrv.Client()})
	badHookCh := make(chan struct{}, 1)
	badCh.SetOnReady(func() {
		select {
		case badHookCh <- struct{}{}:
		default:
		}
	})
	err = badCh.Start(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), testToken) {
		t.Fatalf("expected redacted fatal 401 error on getMe, got %v", err)
	}
	select {
	case <-badHookCh:
		t.Fatal("ReadyHook must not fire when getMe fails")
	default:
	}

	// 轮询阶段 401 同样应立即退出并返回脱敏后的 401 错误
	poll401Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		method := strings.TrimPrefix(r.URL.Path, "/bot"+testToken+"/")
		switch method {
		case "getMe":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"id": 555666, "is_bot": true, "username": "HyperTestBot"}})
		case "deleteWebhook":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "getUpdates":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized ` + testToken + `"}`))
		}
	}))
	defer poll401Srv.Close()
	poll401Ch, _ := New(Config{ID: "telegram:555666", BotToken: testToken, BaseURL: poll401Srv.URL, HTTPClient: poll401Srv.Client(), PollTimeout: 5})
	pollCtx, pollCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer pollCancel()
	err = poll401Ch.Start(pollCtx, nil)
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), testToken) {
		t.Fatalf("expected redacted fatal 401 error during polling, got %v", err)
	}
}
