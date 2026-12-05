//go:build unix

package functionTools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestGrepAndGlobSkipFIFO(t *testing.T) {
	dir := t.TempDir()
	okPath := filepath.Join(dir, "ok.go")
	if err := os.WriteFile(okPath, []byte("package main\n// needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(dir, "pipe.go")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}

	// Grep 与 Glob 遍历含命名管道的目录时应直接跳过非常规文件，ReadFile 直接打开则应立即拒绝。
	grepRes, err := Grep(context.Background(), grepRequest{
		Path:  dir,
		Regex: "needle",
		Glob:  "*.go",
	})
	if err != nil {
		t.Fatalf("Grep with FIFO: %v", err)
	}
	if !strings.Contains(grepRes["Matches"], "ok.go:2: // needle") {
		t.Fatalf("expected match from ok.go, got %#v", grepRes)
	}

	globRes, err := Glob(context.Background(), globRequest{
		Pattern: "*.go",
		Root:    dir,
	})
	if err != nil {
		t.Fatalf("Glob with FIFO: %v", err)
	}
	if globRes["Matches"] != filepath.ToSlash(okPath) {
		t.Fatalf("unexpected Glob result: %#v", globRes)
	}

	if _, err := ReadFile(context.Background(), readFileRequest{Path: fifoPath}); err == nil {
		t.Fatal("expected error when reading FIFO with ReadFile")
	}

	// 不可读根目录应直接返回权限错误，而非静默报告无匹配。
	if os.Geteuid() != 0 {
		noPerm := filepath.Join(dir, "noperm")
		if err := os.MkdirAll(noPerm, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(noPerm, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(noPerm, 0o755) }()
		if _, err := Glob(context.Background(), globRequest{Pattern: "*", Root: noPerm}); err == nil {
			t.Fatal("expected permission error for unreadable Glob Root")
		}
		if _, err := Grep(context.Background(), grepRequest{Path: noPerm, Regex: "x"}); err == nil {
			t.Fatal("expected permission error for unreadable Grep Path")
		}
	}
}
