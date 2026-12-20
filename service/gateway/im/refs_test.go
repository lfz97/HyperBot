package im

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamingDownloadRetriesAndLargePayload(t *testing.T) {
	inboxDir := t.TempDir()
	refDir := RefDirPath(inboxDir, "qq:dl", "ref-tmp")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, ".tmp-incomplete"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if files := lookupLocalRefFiles(inboxDir, "qq:dl", "ref-tmp"); len(files) != 0 {
		t.Fatalf("lookupLocalRefFiles must ignore .tmp-* files, got %+v", files)
	}

	var err500Hits, shortHits, err404Hits atomic.Int32
	const largeSize = 21 * 1024 * 1024
	chunk := bytes.Repeat([]byte("A"), 64*1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky500":
			if err500Hits.Add(1) <= 2 {
				http.Error(w, "temporary", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("recovered-500"))
		case "/shortread":
			if shortHits.Add(1) == 1 {
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("ResponseWriter does not support Hijacker")
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					t.Errorf("Hijack: %v", err)
					return
				}
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\nContent-Type: application/octet-stream\r\n\r\n")
				_, _ = buf.Write(bytes.Repeat([]byte("x"), 40))
				_ = buf.Flush()
				_ = conn.Close()
				return
			}
			body := bytes.Repeat([]byte("y"), 100)
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write(body)
		case "/notfound":
			err404Hits.Add(1)
			http.NotFound(w, r)
		case "/large21mb":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", largeSize))
			remaining := largeSize
			for remaining > 0 {
				n := len(chunk)
				if remaining < n {
					n = remaining
				}
				if _, err := w.Write(chunk[:n]); err != nil {
					return
				}
				remaining -= n
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client := newDownloadHTTPClient()
	ctx := context.Background()

	// 1. HTTP 500 重试恢复
	p500, n500, err := downloadAttachmentStreaming(ctx, client, nil, InboundAttachment{URL: srv.URL + "/flaky500", Filename: "ok.txt"}, 0, t.TempDir(), "01-ok.txt", time.Millisecond)
	if err != nil || n500 != int64(len("recovered-500")) {
		t.Fatalf("flaky500 download = (%q, %d, %v)", p500, n500, err)
	}
	if got := err500Hits.Load(); got != 3 {
		t.Fatalf("flaky500 hits = %d, want 3", got)
	}

	// 2. Content-Length 短读重试恢复
	shortDir := t.TempDir()
	pShort, nShort, err := downloadAttachmentStreaming(ctx, client, nil, InboundAttachment{URL: srv.URL + "/shortread", Filename: "s.bin"}, 0, shortDir, "01-s.bin", time.Millisecond)
	if err != nil || nShort != 100 {
		t.Fatalf("shortread download = (%q, %d, %v)", pShort, nShort, err)
	}
	if got := shortHits.Load(); got != 2 {
		t.Fatalf("shortread hits = %d, want 2", got)
	}

	// 3. HTTP 404 不重试
	if _, _, err := downloadAttachmentStreaming(ctx, client, nil, InboundAttachment{URL: srv.URL + "/notfound", Filename: "miss.txt"}, 0, t.TempDir(), "01-miss.txt", time.Millisecond); err == nil {
		t.Fatal("expected error for HTTP 404")
	}
	if got := err404Hits.Load(); got != 1 {
		t.Fatalf("404 must not retry: hits=%d, want 1", got)
	}

	// 4. 21 MB 流式下载（突破旧 20 MB 上限）且无残留 .tmp-* 文件
	largeDir := t.TempDir()
	pLarge, nLarge, err := downloadAttachmentStreaming(ctx, client, nil, InboundAttachment{URL: srv.URL + "/large21mb", Filename: "big.bin"}, 0, largeDir, "01-big.bin", time.Millisecond)
	if err != nil {
		t.Fatalf("large21mb download failed: %v", err)
	}
	if nLarge != largeSize {
		t.Fatalf("large21mb size = %d, want %d", nLarge, largeSize)
	}
	info, err := os.Stat(pLarge)
	if err != nil || info.Size() != largeSize {
		t.Fatalf("large21mb stat = (%v, %v), want size %d", info, err, largeSize)
	}
	entries, err := os.ReadDir(largeDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "01-big.bin" {
		t.Fatalf("unexpected files in largeDir (leftover tmp?): %v", entries)
	}
}

type fakeAttachmentFetcher struct {
	fn func(ctx context.Context, att InboundAttachment) (io.ReadCloser, int64, error)
}

func (f *fakeAttachmentFetcher) FetchAttachment(ctx context.Context, att InboundAttachment) (io.ReadCloser, int64, error) {
	return f.fn(ctx, att)
}

func TestAttachmentFetcherCacheHitRetryAndPermanentError(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// 1. 瞬态失败重试恢复
	var attempts atomic.Int32
	fetcher := &fakeAttachmentFetcher{
		fn: func(_ context.Context, att InboundAttachment) (io.ReadCloser, int64, error) {
			n := attempts.Add(1)
			if att.FileID != "tg-file-1" {
				return nil, 0, fmt.Errorf("unexpected file_id %q", att.FileID)
			}
			if n == 1 {
				return nil, 0, errors.New("temporary network reset")
			}
			data := "hello-from-tg"
			return io.NopCloser(strings.NewReader(data)), int64(len(data)), nil
		},
	}
	saved, size, err := downloadAttachmentStreaming(ctx, nil, fetcher, InboundAttachment{FileID: "tg-file-1", Filename: "note.txt"}, 0, dir, "01-note.txt", time.Millisecond)
	if err != nil || size != int64(len("hello-from-tg")) || attempts.Load() != 2 {
		t.Fatalf("fetcher retry = (%q, %d, %v, attempts=%d)", saved, size, err, attempts.Load())
	}

	// 2. 命中本地固定文件名缓存时跳过 FetchAttachment
	attempts.Store(0)
	cached, cSize, err := downloadAttachmentStreaming(ctx, nil, fetcher, InboundAttachment{FileID: "tg-file-1", Filename: "note.txt"}, 0, dir, "01-note.txt", time.Millisecond)
	if err != nil || cached != saved || cSize != size || attempts.Load() != 0 {
		t.Fatalf("cache hit must not call fetcher: (%q, %d, %v, attempts=%d)", cached, cSize, err, attempts.Load())
	}

	// 3. ErrPermanentDownload 仅尝试一次即停止
	var permAttempts atomic.Int32
	permFetcher := &fakeAttachmentFetcher{
		fn: func(_ context.Context, _ InboundAttachment) (io.ReadCloser, int64, error) {
			permAttempts.Add(1)
			return nil, 0, fmt.Errorf("file is too big: %w", ErrPermanentDownload)
		},
	}
	if _, _, err := downloadAttachmentStreaming(ctx, nil, permFetcher, InboundAttachment{FileID: "tg-big", Filename: "big.zip"}, 0, dir, "02-big.zip", time.Millisecond); !errors.Is(err, ErrPermanentDownload) {
		t.Fatalf("expected ErrPermanentDownload, got %v", err)
	}
	if permAttempts.Load() != 1 {
		t.Fatalf("permanent error must not retry: attempts=%d, want 1", permAttempts.Load())
	}
}
