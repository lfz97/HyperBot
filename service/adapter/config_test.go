package adapter

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"HyperBot/service/api"
)

func TestHTTPConfigEnsurePersistenceAndTokenResolution(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), ".hyperbot", DefaultConfigFile)
	store := NewConfigStore(StoreOptions{ConfigPath: cfgPath})

	// 1. 首次自动生成 0600 权限 adapters.json，默认监听 127.0.0.1:18789 与 64 位随机 token，且无 IM 时省略 im 段。
	first, err := store.EnsureHTTPConfig()
	if err != nil {
		t.Fatalf("EnsureHTTPConfig(first): %v", err)
	}
	if first.Addr != DefaultHTTPAddr || len(first.Token) != 64 {
		t.Fatalf("first HTTPConfig = %+v, want addr=%q and 64-hex token", first, DefaultHTTPAddr)
	}
	st, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("adapters.json perm = %o, want 0600", perm)
	}
	rawBytes, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(rawBytes), `"im"`) {
		t.Fatalf("empty im section must be omitted from adapters.json:\n%s", string(rawBytes))
	}

	// 2. 二次读取复用同一端口与 token，不重新生成。
	second, err := store.EnsureHTTPConfig()
	if err != nil || second != first {
		t.Fatalf("EnsureHTTPConfig(second) = (%+v, %v), want %+v", second, err, first)
	}

	// 3. 仅手写 http.addr 省略 token 且带有已有 im 段时：补齐 token 并完整保留 im 段。
	partialPath := filepath.Join(t.TempDir(), DefaultConfigFile)
	partialJSON := `{
  "http": {"addr": "0.0.0.0:19999"},
  "im": {
    "channels": {
      "qq-main": {"type": "qq", "enabled": true, "app_id": "102000001", "app_secret": "sec", "allow_users": ["u1"]}
    },
    "bindings": {"main": "qq-main"}
  }
}`
	if err := os.WriteFile(partialPath, []byte(partialJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	partialStore := NewConfigStore(StoreOptions{ConfigPath: partialPath})
	partial, err := partialStore.EnsureHTTPConfig()
	if err != nil {
		t.Fatalf("EnsureHTTPConfig(partial): %v", err)
	}
	if partial.Addr != "0.0.0.0:19999" || len(partial.Token) != 64 {
		t.Fatalf("partial HTTPConfig = %+v", partial)
	}
	snap := partialStore.Snapshot()
	if snap.IM == nil || snap.IM.Bindings["main"] != "qq-main" || snap.IM.Channels["qq-main"].AppID != "102000001" {
		t.Fatalf("EnsureHTTPConfig must preserve im section: %+v", snap)
	}
	partialAgain, err := partialStore.EnsureHTTPConfig()
	if err != nil || partialAgain != partial {
		t.Fatalf("partial HTTPConfig must persist generated token: got (%+v, %v), want %+v", partialAgain, err, partial)
	}

	// 4. ResolveHTTPToken 支持字面量与 ${ENV_VAR}，空或未设置环境变量报错。
	t.Setenv("HYPERBOT_TEST_HTTP_TOKEN", "fixed-env-secret")
	if tok, err := ResolveHTTPToken("${HYPERBOT_TEST_HTTP_TOKEN}"); err != nil || tok != "fixed-env-secret" {
		t.Fatalf("ResolveHTTPToken(env) = (%q, %v)", tok, err)
	}
	if _, err := ResolveHTTPToken("${HYPERBOT_MISSING_HTTP_TOKEN}"); err == nil {
		t.Fatal("expected unset env http token to fail")
	}
	if _, err := ResolveHTTPToken("   "); err == nil {
		t.Fatal("expected blank http token to fail")
	}
}

func TestIMConfigValidationResolveSecretAndParseAllowUsers(t *testing.T) {
	t.Setenv("TEST_QQ_SECRET", "  env-secret-value  ")
	if got := ResolveSecret("literal-secret"); got != "literal-secret" {
		t.Fatalf("ResolveSecret literal = %q", got)
	}
	if got := ResolveSecret(" ${TEST_QQ_SECRET} "); got != "env-secret-value" {
		t.Fatalf("ResolveSecret env = %q", got)
	}
	if got := ResolveSecret("${MISSING_ENV_FOR_TEST}"); got != "" {
		t.Fatalf("ResolveSecret missing env = %q, want empty", got)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, DefaultConfigFile)
	raw := `{
  "http": {"addr": "127.0.0.1:18789", "token": "tok-1"},
  "im": {
    "channels": {
      "qq-main": {
        "type": " QQ ",
        "enabled": true,
        "app_id": " 102000001 ",
        "app_secret": " ${TEST_QQ_SECRET} ",
        "allow_users": [" user-a ", "", "  ", "user-b"]
      },
      "qq-disabled": {
        "type": "qq",
        "enabled": false
      }
    },
    "bindings": {
      "main": " qq-main "
    }
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfigRaw(path)
	if err != nil {
		t.Fatalf("LoadConfigRaw: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.IM == nil || len(cfg.IM.Channels) != 2 || len(cfg.IM.Bindings) != 1 {
		t.Fatalf("im config = %+v", cfg.IM)
	}
	ch := cfg.IM.Channels["qq-main"]
	if ch.Type != api.IMPlatformQQ || ch.AppID != "102000001" || ch.AppSecret != "${TEST_QQ_SECRET}" {
		t.Fatalf("unexpected normalized channel = %+v", ch)
	}
	if !reflect.DeepEqual(ch.AllowUsers, []string{"user-a", "user-b"}) {
		t.Fatalf("normalized AllowUsers = %v", ch.AllowUsers)
	}
	if cfg.IM.Bindings["main"] != "qq-main" {
		t.Fatalf("normalized bindings = %+v", cfg.IM.Bindings)
	}

	// ParseIMAllowUsers 直接从 adapters.json 原始字节提取 runtimeID -> allow_users
	parsedAllow, err := ParseIMAllowUsers([]byte(raw))
	if err != nil {
		t.Fatalf("ParseIMAllowUsers: %v", err)
	}
	if !reflect.DeepEqual(parsedAllow["qq:102000001"], []string{"user-a", "user-b"}) {
		t.Fatalf("ParseIMAllowUsers = %+v", parsedAllow)
	}

	// Clone 必须深拷贝 AllowUsers 与 Bindings
	cloned := cfg.Clone()
	clonedCh := cloned.IM.Channels["qq-main"]
	clonedCh.AllowUsers[0] = "mutated"
	cloned.IM.Bindings["main"] = "mutated"
	if cfg.IM.Channels["qq-main"].AllowUsers[0] != "user-a" || cfg.IM.Bindings["main"] != "qq-main" {
		t.Fatal("Clone must deep-copy channels AllowUsers and bindings")
	}

	// 验证 RuntimeID 与 DisplayAccount
	if got := (IMChannelConfig{Type: api.IMPlatformQQ, AppID: " 102000001 "}).RuntimeID(); got != "qq:102000001" {
		t.Fatalf("QQ RuntimeID = %q", got)
	}
	if got := (IMChannelConfig{Type: api.IMPlatformQQ, AppID: "   "}).RuntimeID(); got != "" {
		t.Fatalf("empty QQ RuntimeID = %q", got)
	}
	if got := (IMChannelConfig{Type: "irc", AppID: "x"}).RuntimeID(); got != "" {
		t.Fatalf("unsupported type RuntimeID = %q", got)
	}
	if got := (IMChannelConfig{Type: api.IMPlatformQQ, AppID: " 102000001 "}).DisplayAccount(); got != "102000001" {
		t.Fatalf("QQ DisplayAccount = %q", got)
	}
	if got := (IMChannelConfig{Type: "irc", AppID: "x"}).DisplayAccount(); got != "" {
		t.Fatalf("unsupported type DisplayAccount = %q", got)
	}

	// 非法场景校验
	badCases := []struct {
		name string
		edit func(*AdapterConfig)
	}{
		{"invalid channel name", func(c *AdapterConfig) {
			c.IM.Channels["bad name"] = IMChannelConfig{Type: "qq", Enabled: false}
		}},
		{"unsupported type", func(c *AdapterConfig) {
			c.IM.Channels["other"] = IMChannelConfig{Type: "irc", Enabled: false}
		}},
		{"duplicate app_id", func(c *AdapterConfig) {
			c.IM.Channels["qq-dup"] = IMChannelConfig{Type: "qq", Enabled: true, AppID: "102000001", AppSecret: "sec-2"}
		}},
		{"app_id whitespace", func(c *AdapterConfig) {
			x := c.IM.Channels["qq-main"]
			x.AppID = "102 001"
			c.IM.Channels["qq-main"] = x
		}},
		{"enabled missing app_id", func(c *AdapterConfig) {
			x := c.IM.Channels["qq-main"]
			x.AppID = ""
			c.IM.Channels["qq-main"] = x
		}},
		{"enabled missing app_secret", func(c *AdapterConfig) {
			x := c.IM.Channels["qq-main"]
			x.AppSecret = ""
			c.IM.Channels["qq-main"] = x
		}},
		{"binding invalid agent id", func(c *AdapterConfig) {
			c.IM.Bindings["../escape"] = "qq-main"
		}},
		{"binding empty channel", func(c *AdapterConfig) {
			c.IM.Bindings["ops"] = ""
		}},
		{"binding unknown channel", func(c *AdapterConfig) {
			c.IM.Bindings["ops"] = "missing"
		}},
		{"two agents share same channel", func(c *AdapterConfig) {
			c.IM.Bindings["ops"] = "qq-main"
		}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			bad := cfg.Clone()
			tc.edit(bad)
			bad.Normalize()
			if err := bad.Validate(); err == nil {
				t.Fatalf("%s: expected validation error", tc.name)
			}
		})
	}
}

func TestConfigStoreIMChannelCRUDPreservesHTTP(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), DefaultConfigFile)
	agents := map[string]bool{"main": true, "ops": true}
	var lastNotice api.Notice
	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		HasAgent:   func(id string) bool { return agents[id] },
		OnNotice:   func(n api.Notice) { lastNotice = n },
	})

	httpCfg, err := store.EnsureHTTPConfig()
	if err != nil {
		t.Fatalf("EnsureHTTPConfig: %v", err)
	}

	// 1. IMTypes 含 qq 与 telegram；初始渠道池为空。
	if types := store.IMTypes(); len(types) != 2 || types[0].Type != api.IMPlatformQQ || types[1].Type != api.IMPlatformTelegram {
		t.Fatalf("IMTypes() = %+v", types)
	}
	if list := store.IMChannels("main"); len(list) != 0 {
		t.Fatalf("initial IMChannels = %+v, want empty", list)
	}
	if _, ok := store.IMChannelFields("missing"); ok {
		t.Fatal("missing channel must return ok=false")
	}

	// 2. 非法字段校验失败不写盘。
	for _, bad := range []map[string]string{
		{"type": "irc", "enabled": "true"},
		{"type": "qq", "enabled": "true", "app_id": "", "app_secret": "sec"},
		{"type": "qq", "enabled": "true", "app_id": "bad id", "app_secret": "sec"},
		{"type": "qq", "enabled": "true", "app_id": "102000001", "app_secret": ""},
		{"type": "qq", "enabled": "maybe", "app_id": "102000001", "app_secret": "sec"},
		{"type": "telegram", "enabled": "true", "bot_token": ""},
		{"type": "telegram", "enabled": "true", "bot_token": "not-a-valid-token"},
		{"type": "telegram", "enabled": "true", "bot_token": "123456:bad token"},
		{"type": "telegram", "enabled": "true", "bot_token": "123456:ABC", "proxy": "ftp://proxy:21"},
	} {
		if err := store.SaveIMChannel("main", "", bad, true); err == nil {
			t.Fatalf("expected error for invalid IM fields %+v", bad)
		}
	}

	// 3. 新增渠道（空名自动生成 qq-<app_id>），解析 allow_users 并自动绑定 main。
	if err := store.SaveIMChannel("main", "", map[string]string{
		"type":        "qq",
		"enabled":     "true",
		"app_id":      "102000001",
		"app_secret":  "${QQBOT_APP_SECRET}",
		"allow_users": "u1, u2，u1;u3\nu4",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(auto): %v", err)
	}
	list := store.IMChannels("main")
	if len(list) != 1 || list[0].Name != "qq-102000001" || !list[0].Current || list[0].BoundAgent != "main" || list[0].AllowUsersCount != 4 || list[0].AllowAll {
		t.Fatalf("IMChannels(main) after auto add = %+v", list)
	}
	if lastNotice.Code != api.NoticeCodeIMAdded || lastNotice.Params["name"] != "qq-102000001" {
		t.Fatalf("notice after add = %+v", lastNotice)
	}

	// 4. 显式别名新增第二个渠道并自动绑定 ops；重复名与重复 app_id 均被拒绝。
	if err := store.SaveIMChannel("ops", "qq-102000001", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000002", "app_secret": "s2",
	}, true); err == nil {
		t.Fatal("duplicate channel name must fail")
	}
	if err := store.SaveIMChannel("ops", "ops-qq", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000001", "app_secret": "s2",
	}, true); err == nil || !strings.Contains(err.Error(), "qq-102000001") {
		t.Fatalf("duplicate app_id error = %v", err)
	}
	if err := store.SaveIMChannel("ops", "ops-qq", map[string]string{
		"type": "qq", "enabled": "false", "app_id": "102000002", "app_secret": "s2", "allow_users": "*",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(ops-qq): %v", err)
	}

	// 5. 编辑渠道保留绑定与 http 段；占用校验阻止 main 抢绑 ops-qq。
	if err := store.SaveIMChannel("main", "qq-102000001", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000003", "app_secret": "s1-v2", "allow_users": "u9",
	}, false); err != nil {
		t.Fatalf("SaveIMChannel(edit): %v", err)
	}
	if lastNotice.Code != api.NoticeCodeIMUpdated || lastNotice.Params["name"] != "qq-102000001" {
		t.Fatalf("notice after edit = %+v", lastNotice)
	}
	if err := store.BindIMChannel("main", "ops-qq"); err == nil || !strings.Contains(err.Error(), "ops") {
		t.Fatalf("binding occupied channel must fail, got %v", err)
	}
	if err := store.BindIMChannel("main", "unknown-ch"); err == nil {
		t.Fatal("binding unknown channel must fail")
	}
	if lastNotice.Code != api.NoticeCodeIMUnknown {
		t.Fatalf("expected NoticeCodeIMUnknown, got %+v", lastNotice)
	}

	// 6. 已绑定渠道不可删除；解绑后可切换并删除；全部清空后省略 im 段但完整保留 http 段。
	if err := store.DeleteIMChannel("qq-102000001"); err == nil || !strings.Contains(err.Error(), "unbind") {
		t.Fatalf("deleting bound channel must fail, got %v", err)
	}
	if err := store.UnbindIMChannel("ops"); err != nil {
		t.Fatalf("UnbindIMChannel(ops): %v", err)
	}
	if err := store.BindIMChannel("main", "ops-qq"); err != nil {
		t.Fatalf("BindIMChannel(main -> ops-qq): %v", err)
	}
	if err := store.DeleteIMChannel("qq-102000001"); err != nil {
		t.Fatalf("DeleteIMChannel(qq-102000001): %v", err)
	}
	if err := store.UnbindIMChannel("main"); err != nil {
		t.Fatalf("UnbindIMChannel(main): %v", err)
	}
	if err := store.UnbindIMChannel("main"); err != nil {
		t.Fatalf("idempotent UnbindIMChannel(main): %v", err)
	}
	if err := store.DeleteIMChannel("ops-qq"); err != nil {
		t.Fatalf("DeleteIMChannel(ops-qq): %v", err)
	}

	raw, err := LoadConfigRaw(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfigRaw: %v", err)
	}
	if raw.HTTP != httpCfg {
		t.Fatalf("http section mutated: got %+v, want %+v", raw.HTTP, httpCfg)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"im"`) {
		t.Fatalf("empty im section must be omitted from JSON:\n%s", string(data))
	}
}

func TestTelegramIMChannelConfigAndCRUD(t *testing.T) {
	t.Setenv("TEST_TG_ENV_TOKEN", "777888999:env-secret-value")

	lit := IMChannelConfig{Type: api.IMPlatformTelegram, BotToken: "123456:secret-part"}
	if lit.RuntimeID() != "telegram:123456" || lit.DisplayAccount() != "123456" {
		t.Fatalf("literal TG identity = (%q, %q)", lit.RuntimeID(), lit.DisplayAccount())
	}
	envSet := IMChannelConfig{Type: api.IMPlatformTelegram, BotToken: "${TEST_TG_ENV_TOKEN}"}
	if envSet.RuntimeID() != "telegram:777888999" || envSet.DisplayAccount() != "777888999" {
		t.Fatalf("env-set TG identity = (%q, %q)", envSet.RuntimeID(), envSet.DisplayAccount())
	}
	envMiss := IMChannelConfig{Type: api.IMPlatformTelegram, BotToken: "${MISSING_TG_ENV_TOKEN}"}
	if envMiss.RuntimeID() != "" || envMiss.DisplayAccount() != "${MISSING_TG_ENV_TOKEN}" {
		t.Fatalf("env-miss TG identity = (%q, %q)", envMiss.RuntimeID(), envMiss.DisplayAccount())
	}

	cfgPath := filepath.Join(t.TempDir(), DefaultConfigFile)
	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		HasAgent:   func(id string) bool { return id == "main" || id == "ops" },
	})

	if err := store.SaveIMChannel("main", "", map[string]string{
		api.IMFieldType:       api.IMPlatformTelegram,
		api.IMFieldEnabled:    "true",
		api.IMFieldBotToken:   "${TEST_TG_ENV_TOKEN}",
		api.IMFieldProxy:      "socks5h://127.0.0.1:1080",
		api.IMFieldAllowUsers: "42, 43",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(tg auto): %v", err)
	}
	list := store.IMChannels("main")
	if len(list) != 1 || list[0].Name != "tg-777888999" || list[0].Type != api.IMPlatformTelegram || list[0].Account != "777888999" || !list[0].Current {
		t.Fatalf("unexpected IMChannels after TG add: %+v", list)
	}
	fields, ok := store.IMChannelFields("tg-777888999")
	if !ok || fields[api.IMFieldBotToken] != "${TEST_TG_ENV_TOKEN}" || fields[api.IMFieldProxy] != "socks5h://127.0.0.1:1080" {
		t.Fatalf("unexpected TG IMChannelFields: (%+v, %v)", fields, ok)
	}

	// 重复 bot_token（同 bot_id）应被拒绝。
	if err := store.SaveIMChannel("ops", "tg-dup", map[string]string{
		api.IMFieldType:     api.IMPlatformTelegram,
		api.IMFieldEnabled:  "true",
		api.IMFieldBotToken: "777888999:another-secret",
	}, true); err == nil || !strings.Contains(err.Error(), "tg-777888999") {
		t.Fatalf("duplicate telegram bot_token err = %v", err)
	}
}

func TestComponentNormalizeAndValidate(t *testing.T) {
	// 1. HTTPConfig 独立 Normalize & Validate（合法地址、空值、IPv6、端口 0、环境变量 token 与各类非法输入）。
	httpCfg := HTTPConfig{Addr: "  127.0.0.1:18789  ", Token: "  ${HYPERBOT_TOKEN}  "}
	httpCfg.Normalize()
	if httpCfg.Addr != "127.0.0.1:18789" || httpCfg.Token != "${HYPERBOT_TOKEN}" {
		t.Fatalf("HTTPConfig.Normalize = %+v", httpCfg)
	}
	for _, okCfg := range []HTTPConfig{
		{},
		{Addr: "127.0.0.1:18789", Token: "tok-1"},
		{Addr: "0.0.0.0:0", Token: "${ENV_TOK}"},
		{Addr: ":18789"},
		{Addr: "[::1]:18789"},
		{Addr: "  127.0.0.1:8080  ", Token: "  tok  "},
	} {
		if err := okCfg.Validate(); err != nil {
			t.Fatalf("HTTPConfig(%+v).Validate unexpected err: %v", okCfg, err)
		}
	}
	for _, badCfg := range []HTTPConfig{
		{Addr: "127.0.0.1"},
		{Addr: "127.0.0.1:abc"},
		{Addr: "127.0.0.1:70000"},
		{Addr: "127.0.0.1:-1"},
		{Addr: "bad host:18789"},
		{Addr: "http://127.0.0.1:18789"},
		{Addr: "127.0.0.1:18789", Token: "tok with space"},
	} {
		if err := badCfg.Validate(); err == nil {
			t.Fatalf("HTTPConfig(%+v).Validate expected error", badCfg)
		}
		// 通过顶层 AdapterConfig.Validate 也必须拦截并带 http: 前缀
		if err := (&AdapterConfig{HTTP: badCfg}).Validate(); err == nil || !strings.Contains(err.Error(), "http:") {
			t.Fatalf("AdapterConfig(%+v).Validate = %v, want http: error", badCfg, err)
		}
	}

	// EnsureHTTPConfig 面对磁盘上非法 http.addr 必须直接报错，不得静默覆盖。
	badPath := filepath.Join(t.TempDir(), DefaultConfigFile)
	if err := os.WriteFile(badPath, []byte(`{"http":{"addr":"not-a-host-port"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigStore(StoreOptions{ConfigPath: badPath}).EnsureHTTPConfig(); err == nil {
		t.Fatal("EnsureHTTPConfig must reject invalid http.addr on disk")
	}

	// 2. IMChannelConfig 独立 Normalize & Validate（含未调用 Normalize 直接 Validate 的场景）。
	ch := IMChannelConfig{
		Type:       " QQ ",
		Enabled:    true,
		AppID:      " 102000001 ",
		AppSecret:  " sec ",
		AllowUsers: []string{" u1 ", "", "  ", "u2"},
	}
	if err := ch.Validate(); err != nil {
		t.Fatalf("IMChannelConfig.Validate before Normalize: %v", err)
	}
	ch.Normalize()
	if ch.Type != api.IMPlatformQQ || ch.AppID != "102000001" || ch.AppSecret != "sec" || !reflect.DeepEqual(ch.AllowUsers, []string{"u1", "u2"}) {
		t.Fatalf("IMChannelConfig.Normalize = %+v", ch)
	}
	if err := (IMChannelConfig{Type: "telegram", Enabled: true, BotToken: "bad"}).Validate(); err == nil {
		t.Fatal("expected invalid telegram bot_token to fail")
	}

	// 3. IMConfig 独立 Normalize / Validate / Clone。
	var nilIM *IMConfig
	if err := nilIM.Validate(); err != nil {
		t.Fatalf("nil IMConfig.Validate: %v", err)
	}
	imCfg := &IMConfig{
		Channels: map[string]IMChannelConfig{
			"qq-main": {Type: " QQ ", Enabled: true, AppID: " 102000001 ", AppSecret: " sec ", AllowUsers: []string{" u1 "}},
		},
		Bindings: map[string]string{"main": " qq-main "},
	}
	imCfg.Normalize()
	if err := imCfg.Validate(); err != nil {
		t.Fatalf("IMConfig.Validate: %v", err)
	}
	imCopy := imCfg.Clone()
	imCopy.Bindings["main"] = "mutated"
	if imCfg.Bindings["main"] != "qq-main" {
		t.Fatal("IMConfig.Clone must deep-copy bindings")
	}
}
