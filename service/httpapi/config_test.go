package httpapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/layout"
)

func TestConfigStoreEnsureLoadAndTokenResolution(t *testing.T) {
	cfgPath := layout.DefaultHome(t.TempDir()).HTTPConfig()
	store := NewConfigStore(cfgPath)

	// 1. 首次自动创建 0600 权限 http/config.json，写入扁平 addr/token。
	first, err := store.Ensure()
	if err != nil {
		t.Fatalf("Ensure(first): %v", err)
	}
	if first.Addr != DefaultAddr || len(first.Token) != 64 {
		t.Fatalf("first Config = %+v, want addr=%q and 64-hex token", first, DefaultAddr)
	}
	st, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("http config perm = %o, want 0600", perm)
	}
	rawBytes, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(rawBytes), `"http"`) || strings.Contains(string(rawBytes), `"im"`) {
		t.Fatalf("http config must be flat JSON without wrapper sections:\n%s", string(rawBytes))
	}

	// 2. 二次读取复用同一 addr 与 token。
	second, err := store.Ensure()
	if err != nil || second != first {
		t.Fatalf("Ensure(second) = (%+v, %v), want %+v", second, err, first)
	}

	// 3. 缺失文件 Load 返回零值且不落盘。
	missingPath := filepath.Join(t.TempDir(), layout.HTTPConfigFile)
	loadedZero, err := NewConfigStore(missingPath).Load()
	if err != nil || loadedZero != (Config{}) {
		t.Fatalf("Load(missing) = (%+v, %v), want zero value", loadedZero, err)
	}
	if _, statErr := os.Stat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("Load(missing) must not create file, stat err=%v", statErr)
	}

	// 4. 仅手写 addr 省略 token 时保留 addr 并补齐随机 token。
	partialPath := filepath.Join(t.TempDir(), layout.HTTPConfigFile)
	if err := os.WriteFile(partialPath, []byte(`{"addr":"0.0.0.0:19999"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	partialStore := NewConfigStore(partialPath)
	partial, err := partialStore.Ensure()
	if err != nil {
		t.Fatalf("Ensure(partial): %v", err)
	}
	if partial.Addr != "0.0.0.0:19999" || len(partial.Token) != 64 {
		t.Fatalf("partial Config = %+v", partial)
	}
	partialAgain, err := partialStore.Ensure()
	if err != nil || partialAgain != partial {
		t.Fatalf("Ensure(partial again) = (%+v, %v), want %+v", partialAgain, err, partial)
	}

	// 5. 损坏或非法 addr 均报错且不覆盖原文件。
	corruptPath := filepath.Join(t.TempDir(), layout.HTTPConfigFile)
	if err := os.WriteFile(corruptPath, []byte(`{not-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigStore(corruptPath).Load(); err == nil {
		t.Fatal("Load must reject corrupted JSON")
	}
	badPath := filepath.Join(t.TempDir(), layout.HTTPConfigFile)
	if err := os.WriteFile(badPath, []byte(`{"addr":"not-a-host-port"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigStore(badPath).Ensure(); err == nil {
		t.Fatal("Ensure must reject invalid addr on disk")
	}

	// 6. ResolveToken 支持字面量与 ${ENV_VAR}。
	t.Setenv("HYPERBOT_TEST_HTTP_TOKEN", "fixed-env-secret")
	if tok, err := ResolveToken("${HYPERBOT_TEST_HTTP_TOKEN}"); err != nil || tok != "fixed-env-secret" {
		t.Fatalf("ResolveToken(env) = (%q, %v)", tok, err)
	}
	if tok, err := ResolveToken("${123}"); err != nil || tok != "${123}" {
		t.Fatalf("ResolveToken(non-env-ref) = (%q, %v), want literal", tok, err)
	}
	if _, err := ResolveToken("${HYPERBOT_MISSING_HTTP_TOKEN}"); err == nil {
		t.Fatal("expected unset env http token to fail")
	}
	if _, err := ResolveToken("   "); err == nil {
		t.Fatal("expected blank http token to fail")
	}
}

func TestConfigNormalizeValidate(t *testing.T) {
	httpCfg := Config{Addr: "  127.0.0.1:18789  ", Token: "  ${HYPERBOT_TOKEN}  "}
	httpCfg.Normalize()
	if httpCfg.Addr != "127.0.0.1:18789" || httpCfg.Token != "${HYPERBOT_TOKEN}" {
		t.Fatalf("Config.Normalize = %+v", httpCfg)
	}
	for _, okCfg := range []Config{
		{},
		{Addr: "127.0.0.1:18789", Token: "tok-1"},
		{Addr: "0.0.0.0:0", Token: "${ENV_TOK}"},
		{Addr: ":18789"},
		{Addr: "[::1]:18789"},
	} {
		if err := okCfg.Validate(); err != nil {
			t.Fatalf("Config(%+v).Validate unexpected err: %v", okCfg, err)
		}
	}
	for _, badCfg := range []Config{
		{Addr: "127.0.0.1"},
		{Addr: "127.0.0.1:abc"},
		{Addr: "127.0.0.1:70000"},
		{Addr: "127.0.0.1:-1"},
		{Addr: "bad host:18789"},
		{Addr: "http://127.0.0.1:18789"},
		{Addr: "127.0.0.1:18789", Token: "tok with space"},
	} {
		if err := badCfg.Validate(); err == nil {
			t.Fatalf("Config(%+v).Validate expected error", badCfg)
		}
	}
}
