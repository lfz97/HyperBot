package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileAtomicCreatesDirsSetsPermAndReplaces(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "dir")
	target := filepath.Join(dir, "secret.json")

	if err := WriteFileAtomic("", []byte("x"), 0o600); err == nil {
		t.Fatal("empty path must return error")
	}

	if err := WriteFileAtomic(target, []byte(`{"v":1}`), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic(1): %v", err)
	}
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("perm = %o, want 0600", perm)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != `{"v":1}` {
		t.Fatalf("content(1) = (%q, %v)", string(got), err)
	}

	if err := WriteFileAtomic(target, []byte(`{"v":2}`), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic(2): %v", err)
	}
	st, err = os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o644 {
		t.Fatalf("perm(2) = %o, want 0644", perm)
	}
	got, err = os.ReadFile(target)
	if err != nil || string(got) != `{"v":2}` {
		t.Fatalf("content(2) = (%q, %v)", string(got), err)
	}

	// 确认目录中没有残留临时文件。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "secret.json" {
		t.Fatalf("unexpected directory entries after atomic write: %+v", entries)
	}
}
