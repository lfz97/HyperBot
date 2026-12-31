package adapter

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/layout"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestHTTPConfigStoreEnsureLoadAndTokenResolution(t *testing.T) {
	cfgPath := layout.DefaultHome(t.TempDir()).HTTPConfig()
	store := NewHTTPConfigStore(cfgPath)

	// 1. 首次自动创建 0600 权限 adapters/http/config.json，写入扁平 addr/token。
	first, err := store.Ensure()
	if err != nil {
		t.Fatalf("Ensure(first): %v", err)
	}
	if first.Addr != DefaultHTTPAddr || len(first.Token) != 64 {
		t.Fatalf("first HTTPConfig = %+v, want addr=%q and 64-hex token", first, DefaultHTTPAddr)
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
	loadedZero, err := NewHTTPConfigStore(missingPath).Load()
	if err != nil || loadedZero != (HTTPConfig{}) {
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
	partialStore := NewHTTPConfigStore(partialPath)
	partial, err := partialStore.Ensure()
	if err != nil {
		t.Fatalf("Ensure(partial): %v", err)
	}
	if partial.Addr != "0.0.0.0:19999" || len(partial.Token) != 64 {
		t.Fatalf("partial HTTPConfig = %+v", partial)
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
	if _, err := NewHTTPConfigStore(corruptPath).Load(); err == nil {
		t.Fatal("Load must reject corrupted JSON")
	}
	badPath := filepath.Join(t.TempDir(), layout.HTTPConfigFile)
	if err := os.WriteFile(badPath, []byte(`{"addr":"not-a-host-port"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHTTPConfigStore(badPath).Ensure(); err == nil {
		t.Fatal("Ensure must reject invalid addr on disk")
	}

	// 6. ResolveHTTPToken 支持字面量与 ${ENV_VAR}。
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

func TestHTTPConfigAndIMConfigNormalizeValidateClone(t *testing.T) {
	// 1. HTTPConfig 校验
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
	}

	// 2. ResolveSecret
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

	// 3. IMConfig Normalize / Clone / Validate (统一 Routes，不含 Bindings)
	var nilIM *IMConfig
	if err := nilIM.Validate(); err != nil {
		t.Fatalf("nil IMConfig.Validate: %v", err)
	}
	cfg := &IMConfig{
		Channels: map[string]IMChannelConfig{
			"qq-main": {
				Type:       " QQ ",
				Enabled:    true,
				Options:    map[string]string{api.IMFieldAppID: " 102000001 ", api.IMFieldAppSecret: " ${TEST_QQ_SECRET} "},
				AllowUsers: []string{" user-a ", "", "  ", "user-b"},
			},
			"dt-shared": {
				Type:    "dingtalk",
				Enabled: true,
				Options: map[string]string{
					api.IMFieldClientID:     "ding-1",
					api.IMFieldClientSecret: "sec-dt",
					api.IMFieldRobotCode:    "robot-1",
				},
			},
		},
		Routes: []IMRouteConfig{
			{Channel: " dt-shared ", ChatType: " GROUP ", PeerID: " grp-1 ", AgentID: " ops "},
			{Channel: " qq-main ", AgentID: " main "},
		},
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Routes[0].Channel != "dt-shared" || cfg.Routes[0].ChatType != "group" || cfg.Routes[0].PeerID != "grp-1" || cfg.Routes[0].AgentID != "ops" {
		t.Fatalf("normalized routes[0] = %+v", cfg.Routes[0])
	}
	if cfg.Routes[1].Channel != "qq-main" || cfg.Routes[1].AgentID != "main" {
		t.Fatalf("normalized routes[1] = %+v", cfg.Routes[1])
	}

	// Clone 深拷贝
	cloned := cfg.Clone()
	clonedCh := cloned.Channels["qq-main"]
	clonedCh.AllowUsers[0] = "mutated"
	clonedCh.Options[api.IMFieldAppID] = "mutated"
	cloned.Routes[0].AgentID = "mutated"
	if cfg.Channels["qq-main"].AllowUsers[0] != "user-a" ||
		cfg.Channels["qq-main"].Option(api.IMFieldAppID) != "102000001" ||
		cfg.Routes[0].AgentID != "ops" {
		t.Fatal("Clone must deep-copy channels AllowUsers, Options, and Routes")
	}

	// 非法场景校验
	badCases := []struct {
		name string
		edit func(*IMConfig)
	}{
		{"invalid channel name", func(c *IMConfig) {
			c.Channels["bad name"] = IMChannelConfig{Type: "qq", Enabled: false}
		}},
		{"unsupported type", func(c *IMConfig) {
			c.Channels["other"] = IMChannelConfig{Type: "irc", Enabled: false}
		}},
		{"duplicate app_id", func(c *IMConfig) {
			c.Channels["qq-dup"] = IMChannelConfig{
				Type:    "qq",
				Enabled: true,
				Options: map[string]string{api.IMFieldAppID: "102000001", api.IMFieldAppSecret: "sec-2"},
			}
		}},
		{"app_id whitespace", func(c *IMConfig) {
			x := c.Channels["qq-main"]
			x.SetOption(api.IMFieldAppID, "102 001")
			c.Channels["qq-main"] = x
		}},
		{"enabled missing app_id", func(c *IMConfig) {
			x := c.Channels["qq-main"]
			x.SetOption(api.IMFieldAppID, "")
			c.Channels["qq-main"] = x
		}},
		{"enabled missing app_secret", func(c *IMConfig) {
			x := c.Channels["qq-main"]
			x.SetOption(api.IMFieldAppSecret, "")
			c.Channels["qq-main"] = x
		}},
		{"route unknown channel", func(c *IMConfig) {
			c.Routes = append(c.Routes, IMRouteConfig{Channel: "missing", AgentID: "ops"})
		}},
		{"route invalid agent id", func(c *IMConfig) {
			c.Routes = append(c.Routes, IMRouteConfig{Channel: "dt-shared", AgentID: "../bad"})
		}},
		{"route unsupported chat_type", func(c *IMConfig) {
			c.Routes = append(c.Routes, IMRouteConfig{Channel: "dt-shared", ChatType: "channel", AgentID: "ops"})
		}},
		{"route peer without chat_type", func(c *IMConfig) {
			c.Routes = append(c.Routes, IMRouteConfig{Channel: "dt-shared", PeerID: "grp-1", AgentID: "ops"})
		}},
		{"route unsupported platform chat_type", func(c *IMConfig) {
			c.Routes = append(c.Routes, IMRouteConfig{Channel: "qq-main", ChatType: "group", AgentID: "ops"})
		}},
		{"duplicate route selector", func(c *IMConfig) {
			c.Routes = append(c.Routes, IMRouteConfig{Channel: "dt-shared", ChatType: "group", PeerID: "grp-1", AgentID: "main"})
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

func TestIMStoreCRUDRoutesFKAndSessions(t *testing.T) {
	dbPath := layout.DefaultHome(t.TempDir()).IMDB()
	agents := map[string]bool{"main": true, "ops": true}
	var lastNotice api.Notice
	var allowEvents []struct {
		rid   string
		users []string
	}
	store, err := OpenIMStore(IMStoreOptions{
		DBPath:   dbPath,
		HasAgent: func(id string) bool { return agents[id] },
		OnNotice: func(n api.Notice) { lastNotice = n },
	})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	store.SetOnAllowUsersChanged(func(rid string, allowUsers []string) {
		allowEvents = append(allowEvents, struct {
			rid   string
			users []string
		}{rid: rid, users: allowUsers})
	})

	// 文件权限 0600
	if st, statErr := os.Stat(dbPath); statErr != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("im.db stat err=%v perm=%o, want 0600", statErr, st.Mode().Perm())
	}

	// 1. IMTypes 包含 SupportedChatTypes；初始池与路由为空。
	types := store.IMTypes()
	if len(types) != 3 || types[0].Type != api.IMPlatformQQ || types[1].Type != api.IMPlatformTelegram || types[2].Type != api.IMPlatformDingTalk {
		t.Fatalf("IMTypes() = %+v", types)
	}
	if !reflect.DeepEqual(types[0].SupportedChatTypes, []string{"c2c"}) ||
		!reflect.DeepEqual(types[2].SupportedChatTypes, []string{"c2c", "group"}) {
		t.Fatalf("unexpected SupportedChatTypes: qq=%v dt=%v", types[0].SupportedChatTypes, types[2].SupportedChatTypes)
	}
	if list := store.IMChannels("main"); len(list) != 0 {
		t.Fatalf("initial IMChannels = %+v, want empty", list)
	}
	if _, ok := store.IMChannelFields("missing"); ok {
		t.Fatal("missing channel must return ok=false")
	}

	// 2. 非法字段校验失败不落库。
	for _, bad := range []map[string]string{
		{"type": "irc", "enabled": "true"},
		{"type": "qq", "enabled": "true", "app_id": "", "app_secret": "sec"},
		{"type": "qq", "enabled": "true", "app_id": "bad id", "app_secret": "sec"},
		{"type": "qq", "enabled": "true", "app_id": "102000001", "app_secret": ""},
		{"type": "qq", "enabled": "maybe", "app_id": "102000001", "app_secret": "sec"},
		{"type": "telegram", "enabled": "true", "bot_token": ""},
		{"type": "telegram", "enabled": "true", "bot_token": "not-a-valid-token"},
		{"type": "telegram", "enabled": "true", "bot_token": "123456:ABC", "proxy": "ftp://proxy:21"},
		{api.IMFieldType: api.IMPlatformDingTalk, api.IMFieldEnabled: "true", api.IMFieldClientID: "ding-1", api.IMFieldClientSecret: "sec", api.IMFieldRobotCode: ""},
	} {
		if err := store.SaveIMChannel("main", "", bad, true); err == nil {
			t.Fatalf("expected error for invalid IM fields %+v", bad)
		}
	}

	// 3. 新增 QQ 渠道（空名自动生成 qq-<app_id>），自动写入默认路由并触发 allow_users 热更新回调。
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
	if len(list) != 1 || list[0].Name != "qq-102000001" || !list[0].Current || list[0].BoundAgent != "main" || list[0].AllowUsersCount != 4 || list[0].RouteCount != 0 {
		t.Fatalf("IMChannels(main) = %+v", list)
	}
	if lastNotice.Code != api.NoticeCodeIMAdded || lastNotice.Params["name"] != "qq-102000001" {
		t.Fatalf("notice after add = %+v", lastNotice)
	}
	if len(allowEvents) != 1 || allowEvents[0].rid != "qq:102000001" || !reflect.DeepEqual(allowEvents[0].users, []string{"u1", "u2", "u3", "u4"}) {
		t.Fatalf("allowEvents after add = %+v", allowEvents)
	}

	// 4. 支持同一 Agent 绑定多渠道（main 同时绑定 qq-102000001 与 dt-shared）。
	if err := store.SaveIMChannel("main", "dt-shared", map[string]string{
		api.IMFieldType:         api.IMPlatformDingTalk,
		api.IMFieldEnabled:      "true",
		api.IMFieldClientID:     "ding-100",
		api.IMFieldClientSecret: "sec-dt",
		api.IMFieldRobotCode:    "robot-100",
		api.IMFieldAllowUsers:   "*",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(dt-shared): %v", err)
	}
	if err := store.SaveIMChannel("ops", "ops-qq", map[string]string{
		"type": "qq", "enabled": "false", "app_id": "102000002", "app_secret": "s2", "allow_users": "*",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(ops-qq): %v", err)
	}
	// 重复渠道名与重复 runtime_id 均被拒绝。
	if err := store.SaveIMChannel("ops", "qq-102000001", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000099", "app_secret": "s2",
	}, true); err == nil {
		t.Fatal("duplicate channel name must fail")
	}
	if err := store.SaveIMChannel("ops", "qq-dup", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000001", "app_secret": "s2",
	}, true); err == nil || !strings.Contains(err.Error(), "qq-102000001") {
		t.Fatalf("duplicate app_id error = %v", err)
	}

	// 5. 细粒度路由 CRUD & 外键保护 & 绝不误插空渠道行。
	if err := store.SaveIMRoute(api.IMRoute{Channel: "dt-shared", ChatType: "GROUP", PeerID: "vip-g1", AgentID: "ops"}); err != nil {
		t.Fatalf("SaveIMRoute(group peer): %v", err)
	}
	if lastNotice.Code != api.NoticeCodeIMRouteSaved {
		t.Fatalf("notice after SaveIMRoute = %+v", lastNotice)
	}
	if err := store.SaveIMRoute(api.IMRoute{Channel: "dt-shared", ChatType: "group", AgentID: "ops"}); err != nil {
		t.Fatalf("SaveIMRoute(group): %v", err)
	}
	// 不支持的 chat_type 与未知渠道被拒绝
	if err := store.SaveIMRoute(api.IMRoute{Channel: "qq-102000001", ChatType: "group", AgentID: "ops"}); err == nil {
		t.Fatal("qq channel must reject group route")
	}
	if err := store.SaveIMRoute(api.IMRoute{Channel: "ghost", ChatType: "c2c", AgentID: "ops"}); err == nil {
		t.Fatal("unknown channel route must fail")
	}
	if err := store.SaveIMRoute(api.IMRoute{Channel: "dt-shared", PeerID: "p1", AgentID: "ops"}); err == nil {
		t.Fatal("peer_id without chat_type must fail")
	}
	// 编辑渠道为不支持既有 group 路由的类型时必须拒绝。
	if err := store.SaveIMChannel("main", "dt-shared", map[string]string{
		api.IMFieldType: api.IMPlatformQQ, api.IMFieldEnabled: "true", api.IMFieldAppID: "102000777", api.IMFieldAppSecret: "sec",
	}, false); err == nil || !strings.Contains(err.Error(), "existing route") {
		t.Fatalf("expected incompatible existing route error on type switch, got %v", err)
	}

	// 检查 IMChannels 中 dt-shared 的 RouteCount=2 且 channels 表无空 name 脏行。
	var emptyCount int64
	if err := store.db.Model(&imChannelRow{}).Where("name = ''").Count(&emptyCount).Error; err != nil {
		t.Fatal(err)
	}
	if emptyCount != 0 {
		t.Fatalf("Omit(clause.Associations) failed: found %d empty channel rows", emptyCount)
	}
	for _, ch := range store.IMChannels("main") {
		if ch.Name == "dt-shared" && (ch.RouteCount != 2 || ch.BoundAgent != "main" || !ch.Current) {
			t.Fatalf("dt-shared summary = %+v, want BoundAgent=main RouteCount=2 Current=true", ch)
		}
	}

	// 验证底层 SQLite 外键 ON DELETE RESTRICT 真实生效（GORM Delete 不一定翻译 FK 错误，同时兼容原始 SQLite 错误文案）。
	if err := store.db.Where("name = ?", "dt-shared").Delete(&imChannelRow{}).Error; err == nil || (!errors.Is(err, gorm.ErrForeignKeyViolated) && !strings.Contains(err.Error(), "FOREIGN KEY")) {
		t.Fatalf("raw delete of referenced channel err = %v, want foreign key violation", err)
	}
	// 直接插入指向不存在渠道的路由也被外键拒绝。
	badRow := imRouteRow{ChannelName: "no-such-channel", ChatType: "c2c", PeerID: "p", AgentID: "main", UpdatedAt: time.Now().UTC()}
	if err := store.db.Omit(clause.Associations).Create(&badRow).Error; !errors.Is(err, gorm.ErrForeignKeyViolated) {
		t.Fatalf("raw insert orphan route err = %v, want ErrForeignKeyViolated", err)
	}

	// 6. 编辑渠道白名单推送热更新；抢绑失败；解绑与删除护栏。
	if err := store.SaveIMChannel("main", "qq-102000001", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000001", "app_secret": "s1-v2", "allow_users": "u9",
	}, false); err != nil {
		t.Fatalf("SaveIMChannel(edit): %v", err)
	}
	if last := allowEvents[len(allowEvents)-1]; last.rid != "qq:102000001" || !reflect.DeepEqual(last.users, []string{"u9"}) {
		t.Fatalf("allowEvents after edit = %+v", allowEvents)
	}
	if err := store.BindIMChannel("main", "ops-qq"); err == nil || !strings.Contains(err.Error(), "ops") {
		t.Fatalf("binding occupied channel must fail, got %v", err)
	}
	if err := store.BindIMChannel("main", "unknown-ch"); err == nil || lastNotice.Code != api.NoticeCodeIMUnknown {
		t.Fatalf("binding unknown channel got err=%v notice=%+v", err, lastNotice)
	}
	if err := store.DeleteIMChannel("dt-shared"); err == nil || !strings.Contains(err.Error(), "unbind") {
		t.Fatalf("deleting bound channel must fail, got %v", err)
	}
	// Unbind main 会同时移除其全部默认路由（qq-102000001 与 dt-shared），但保留细粒度路由。
	if err := store.UnbindIMChannel("main"); err != nil {
		t.Fatalf("UnbindIMChannel(main): %v", err)
	}
	if err := store.DeleteIMChannel("dt-shared"); err == nil || !strings.Contains(err.Error(), "routes") {
		t.Fatalf("deleting channel with fine-grained routes must fail, got %v", err)
	}
	if err := store.DeleteIMRoute("dt-shared", "group", "vip-g1"); err != nil {
		t.Fatalf("DeleteIMRoute(vip-g1): %v", err)
	}
	if lastNotice.Code != api.NoticeCodeIMRouteDeleted {
		t.Fatalf("notice after DeleteIMRoute = %+v", lastNotice)
	}
	if err := store.DeleteIMRoute("dt-shared", "group", ""); err != nil {
		t.Fatalf("DeleteIMRoute(group): %v", err)
	}
	if err := store.DeleteIMRoute("dt-shared", "group", ""); err == nil {
		t.Fatal("deleting missing route must fail")
	}
	if err := store.DeleteIMChannel("dt-shared"); err != nil {
		t.Fatalf("DeleteIMChannel(dt-shared): %v", err)
	}

	// 7. Sessions 连接跟踪表读写与更新。
	now := time.Now().UTC().Truncate(time.Second)
	rec1 := IMSessionRecord{
		ChannelID: "qq:102000001",
		ChatType:  "c2c",
		PeerID:    "u9",
		AgentID:   "main",
		UserID:    "qq:102000001:c2c:u9",
		SessionID: "qq:102000001:c2c:u9:s1",
		UpdatedAt: now,
	}
	if err := store.UpsertIMSession(rec1); err != nil {
		t.Fatalf("UpsertIMSession(1): %v", err)
	}
	rec1.SessionID = "qq:102000001:c2c:u9:s2"
	rec1.UpdatedAt = now.Add(time.Minute)
	if err := store.UpsertIMSession(rec1); err != nil {
		t.Fatalf("UpsertIMSession(2): %v", err)
	}
	sessions, err := store.ListIMSessions()
	if err != nil {
		t.Fatalf("ListIMSessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "qq:102000001:c2c:u9:s2" {
		t.Fatalf("ListIMSessions = %+v", sessions)
	}
}

func TestTelegramAndDingTalkIMStoreHelpers(t *testing.T) {
	t.Setenv("TEST_TG_ENV_TOKEN", "777888999:env-secret-value")
	lit := IMChannelConfig{Type: api.IMPlatformTelegram, Options: map[string]string{api.IMFieldBotToken: "123456:secret-part"}}
	if lit.RuntimeID() != "telegram:123456" || lit.DisplayAccount() != "123456" {
		t.Fatalf("literal TG identity = (%q, %q)", lit.RuntimeID(), lit.DisplayAccount())
	}
	envSet := IMChannelConfig{Type: api.IMPlatformTelegram, Options: map[string]string{api.IMFieldBotToken: "${TEST_TG_ENV_TOKEN}"}}
	if envSet.RuntimeID() != "telegram:777888999" || envSet.DisplayAccount() != "777888999" {
		t.Fatalf("env-set TG identity = (%q, %q)", envSet.RuntimeID(), envSet.DisplayAccount())
	}
	envMiss := IMChannelConfig{Type: api.IMPlatformTelegram, Options: map[string]string{api.IMFieldBotToken: "${MISSING_TG_ENV_TOKEN}"}}
	if envMiss.RuntimeID() != "" || envMiss.DisplayAccount() != "${MISSING_TG_ENV_TOKEN}" {
		t.Fatalf("env-miss TG identity = (%q, %q)", envMiss.RuntimeID(), envMiss.DisplayAccount())
	}
	dt := IMChannelConfig{
		Type: api.IMPlatformDingTalk,
		Options: map[string]string{
			api.IMFieldClientID:     " ding-100 ",
			api.IMFieldClientSecret: "${DINGTALK_CLIENT_SECRET}",
		},
	}
	if dt.RuntimeID() != "dingtalk:ding-100" || dt.DisplayAccount() != "ding-100" {
		t.Fatalf("DingTalk identity = (%q, %q)", dt.RuntimeID(), dt.DisplayAccount())
	}
	if got := IMSenderIDLabel(api.IMPlatformDingTalk); got != "staff_id" {
		t.Fatalf("IMSenderIDLabel(dingtalk) = %q, want staff_id", got)
	}

	store, err := OpenIMStore(IMStoreOptions{
		DBPath:   filepath.Join(t.TempDir(), layout.IMDBFile),
		HasAgent: func(id string) bool { return id == "main" || id == "ops" },
	})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.SaveIMChannel("main", "", map[string]string{
		api.IMFieldType:       api.IMPlatformTelegram,
		api.IMFieldEnabled:    "true",
		api.IMFieldBotToken:   "${TEST_TG_ENV_TOKEN}",
		api.IMFieldProxy:      "socks5h://127.0.0.1:1080",
		api.IMFieldAllowUsers: "42, 43",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(tg auto): %v", err)
	}
	fields, ok := store.IMChannelFields("tg-777888999")
	if !ok || fields[api.IMFieldBotToken] != "${TEST_TG_ENV_TOKEN}" || fields[api.IMFieldProxy] != "socks5h://127.0.0.1:1080" {
		t.Fatalf("TG IMChannelFields = (%+v, %v)", fields, ok)
	}
	if err := store.SaveIMChannel("ops", "tg-dup", map[string]string{
		api.IMFieldType:     api.IMPlatformTelegram,
		api.IMFieldEnabled:  "true",
		api.IMFieldBotToken: "777888999:another-secret",
	}, true); err == nil || !strings.Contains(err.Error(), "tg-777888999") {
		t.Fatalf("duplicate telegram bot_token err = %v", err)
	}
}

func TestIMPlatformRegistryThirdPlatform(t *testing.T) {
	reg := NewIMPlatformRegistry()
	if err := reg.Register(IMPlatformDriver{}); err == nil {
		t.Fatal("empty platform type must fail registration")
	}
	err := reg.Register(IMPlatformDriver{
		Type:               "feishu",
		DisplayName:        "Feishu",
		SenderIDLabel:      "open_id",
		NamePrefix:         "fs",
		SupportedChatTypes: []string{"c2c", "group"},
		PlatformFields: []api.IMFieldSpec{
			{Key: "app_id", Label: "App ID", Required: true},
			{Key: "app_secret", Label: "App Secret", Required: true, Secret: true},
		},
		ValidateOptions: func(opts map[string]string, enabled bool) error {
			if enabled && strings.TrimSpace(opts["app_id"]) == "" {
				return os.ErrInvalid
			}
			return nil
		},
		RuntimeAccount: func(opts map[string]string) string { return strings.TrimSpace(opts["app_id"]) },
		DisplayAccount: func(opts map[string]string) string { return strings.TrimSpace(opts["app_id"]) },
	})
	if err != nil {
		t.Fatalf("Register feishu: %v", err)
	}
	drv, ok := reg.Lookup(" FEISHU ")
	if !ok {
		t.Fatal("expected case-insensitive lookup hit for feishu")
	}
	spec := drv.TypeSpec()
	if spec.Type != "feishu" || spec.SenderIDLabel != "open_id" || len(spec.Fields) != 4 || !reflect.DeepEqual(spec.SupportedChatTypes, []string{"c2c", "group"}) {
		t.Fatalf("unexpected feishu TypeSpec: %+v", spec)
	}
	if err := drv.ValidateOptions(map[string]string{}, true); err == nil {
		t.Fatal("expected feishu validation failure when app_id missing")
	}
	if drv.RuntimeAccount(map[string]string{"app_id": "cli-1"}) != "cli-1" {
		t.Fatal("unexpected feishu RuntimeAccount")
	}
	if _, exists := LookupIMPlatform("feishu"); exists {
		t.Fatal("isolated registry must not pollute global default registry")
	}
}

func TestIMStoreSnapshotEAndIMRoutesEFailClosed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
	store, err := OpenIMStore(IMStoreOptions{
		DBPath:   dbPath,
		HasAgent: func(id string) bool { return id == "main" },
	})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	if err := store.SaveIMChannel("main", "qq-main", map[string]string{
		api.IMFieldType:      api.IMPlatformQQ,
		api.IMFieldAppID:     "100001",
		api.IMFieldAppSecret: "sec",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel: %v", err)
	}

	// Corrupt options_json directly in SQLite and verify SnapshotE fails loud.
	db, err := store.getDB()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE channels SET options_json = '{bad-json' WHERE name = 'qq-main'").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := store.SnapshotE(); err == nil {
		t.Fatal("SnapshotE must return error on corrupt options_json")
	}
	if snap := store.Snapshot(); snap == nil || len(snap.Channels) != 0 {
		t.Fatalf("Snapshot on error should return empty config, got %+v", snap)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IMRoutesE(); err == nil {
		t.Fatal("IMRoutesE must return error on closed store")
	}
	if _, err := store.SnapshotE(); err == nil {
		t.Fatal("SnapshotE must return error on closed store")
	}
}
