package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/layout"
)

func TestLoadOrCreateConfigLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := layout.NewHome(filepath.Join(dir, layout.HomeFolder)).TUIConfig()

	// 1. 缺失时自动生成 UUID 并写盘
	created, err := LoadOrCreateConfig(path)
	if err != nil {
		t.Fatalf("first LoadOrCreateConfig: %v", err)
	}
	if created.UserID == "" {
		t.Fatal("generated UserID must not be empty")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat tui.json: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("tui.json perm = %o, want user-only 0600", info.Mode().Perm())
	}

	// 2. 再次加载复用同一 userid（即使带空白也会 trim）
	raw := []byte(`{"userid":"  ` + created.UserID + `  "}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadOrCreateConfig(path)
	if err != nil {
		t.Fatalf("reload LoadOrCreateConfig: %v", err)
	}
	if reloaded.UserID != created.UserID {
		t.Fatalf("reloaded UserID = %q, want %q", reloaded.UserID, created.UserID)
	}

	// 3. 文件存在但 userid 为空时补齐新 UUID 并写盘
	if err := os.WriteFile(path, []byte(`{"userid":"  "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	filled, err := LoadOrCreateConfig(path)
	if err != nil {
		t.Fatalf("fill empty userid: %v", err)
	}
	if filled.UserID == "" {
		t.Fatal("filled UserID must not be empty")
	}
	diskBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parsed Config
	if err := json.Unmarshal(diskBytes, &parsed); err != nil || parsed.UserID != filled.UserID {
		t.Fatalf("persisted config = (%+v, %v), want userid=%q", parsed, err, filled.UserID)
	}

	// 4. 损坏的 JSON 直接报错，不覆盖原文件
	corrupt := `{"userid":`
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateConfig(path); err == nil {
		t.Fatal("corrupt tui.json must fail rather than overwrite")
	}
	afterErr, _ := os.ReadFile(path)
	if strings.TrimSpace(string(afterErr)) != corrupt {
		t.Fatalf("corrupt file was overwritten: %q", afterErr)
	}
}

func TestNewTUIUserIDOptionAndDefault(t *testing.T) {
	fv := &fakeView{}
	def := NewTUI(fv)
	if strings.TrimSpace(def.userID) == "" {
		t.Fatal("NewTUI without WithUserID must generate a fallback userID")
	}
	explicit := NewTUI(fv, WithUserID("  uid-from-tui-json  "))
	if explicit.userID != "uid-from-tui-json" {
		t.Fatalf("explicit userID = %q, want trimmed uid-from-tui-json", explicit.userID)
	}
}

func TestSaveConfigAndLastAgentPersistence(t *testing.T) {
	dir := t.TempDir()
	path := layout.NewHome(filepath.Join(dir, layout.HomeFolder)).TUIConfig()

	cfg, err := LoadOrCreateConfig(path)
	if err != nil {
		t.Fatalf("LoadOrCreateConfig: %v", err)
	}
	if cfg.LastAgent != "" {
		t.Fatalf("fresh LastAgent = %q, want empty", cfg.LastAgent)
	}

	cfg.LastAgent = "  ops  "
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	reloaded, err := LoadOrCreateConfig(path)
	if err != nil {
		t.Fatalf("reload after SaveConfig: %v", err)
	}
	if reloaded.UserID != cfg.UserID || reloaded.LastAgent != "ops" {
		t.Fatalf("reloaded = %+v, want userid=%q last_agent=ops", reloaded, cfg.UserID)
	}
}
