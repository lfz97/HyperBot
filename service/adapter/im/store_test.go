package im

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/layout"
)

func TestConfigNormalizeValidateClone(t *testing.T) {
	t.Setenv("TEST_QQ_SECRET", "  env-secret-value  ")

	var nilIM *Config
	if err := nilIM.Validate(); err != nil {
		t.Fatalf("nil Config.Validate: %v", err)
	}
	cfg := &Config{
		Channels: map[string]ChannelConfig{
			"qq-main": {
				Type:       " QQ ",
				Enabled:    true,
				AgentID:    " main ",
				Options:    map[string]string{api.IMFieldAppID: " 102000001 ", api.IMFieldAppSecret: " ${TEST_QQ_SECRET} "},
				AllowUsers: []string{" user-a ", "", "  ", "user-b"},
			},
			"dt-ops": {
				Type:    "dingtalk",
				Enabled: true,
				AgentID: " ops ",
				Options: map[string]string{
					api.IMFieldClientID:     "ding-1",
					api.IMFieldClientSecret: "sec-dt",
					api.IMFieldRobotCode:    "robot-1",
				},
			},
		},
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Channels["qq-main"].AgentID != "main" || cfg.Channels["dt-ops"].AgentID != "ops" {
		t.Fatalf("normalized AgentIDs = qq:%q dt:%q", cfg.Channels["qq-main"].AgentID, cfg.Channels["dt-ops"].AgentID)
	}

	// Clone 深拷贝
	cloned := cfg.Clone()
	clonedCh := cloned.Channels["qq-main"]
	clonedCh.AllowUsers[0] = "mutated"
	clonedCh.Options[api.IMFieldAppID] = "mutated"
	clonedCh.AgentID = "mutated"
	cloned.Channels["qq-main"] = clonedCh
	if cfg.Channels["qq-main"].AllowUsers[0] != "user-a" ||
		cfg.Channels["qq-main"].Option(api.IMFieldAppID) != "102000001" ||
		cfg.Channels["qq-main"].AgentID != "main" {
		t.Fatal("Clone must deep-copy channels AllowUsers, Options, and AgentID")
	}

	// 非法场景校验
	badCases := []struct {
		name string
		edit func(*Config)
	}{
		{"invalid channel name", func(c *Config) {
			c.Channels["bad name"] = ChannelConfig{Type: "qq", Enabled: false}
		}},
		{"unsupported type", func(c *Config) {
			c.Channels["other"] = ChannelConfig{Type: "irc", Enabled: false}
		}},
		{"invalid agent id", func(c *Config) {
			x := c.Channels["dt-ops"]
			x.AgentID = "../bad"
			c.Channels["dt-ops"] = x
		}},
		{"duplicate agent_id", func(c *Config) {
			x := c.Channels["dt-ops"]
			x.AgentID = "main"
			c.Channels["dt-ops"] = x
		}},
		{"duplicate app_id", func(c *Config) {
			c.Channels["qq-dup"] = ChannelConfig{
				Type:    "qq",
				Enabled: true,
				Options: map[string]string{api.IMFieldAppID: "102000001", api.IMFieldAppSecret: "sec-2"},
			}
		}},
		{"app_id whitespace", func(c *Config) {
			x := c.Channels["qq-main"]
			x.SetOption(api.IMFieldAppID, "102 001")
			c.Channels["qq-main"] = x
		}},
		{"enabled missing app_id", func(c *Config) {
			x := c.Channels["qq-main"]
			x.SetOption(api.IMFieldAppID, "")
			c.Channels["qq-main"] = x
		}},
		{"enabled missing app_secret", func(c *Config) {
			x := c.Channels["qq-main"]
			x.SetOption(api.IMFieldAppSecret, "")
			c.Channels["qq-main"] = x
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

	// 未先调用 Normalize() 时直接 Validate() 也必须拦截去空白后重复的 AgentID。
	rawDup := cfg.Clone()
	dt := rawDup.Channels["dt-ops"]
	dt.AgentID = " main "
	rawDup.Channels["dt-ops"] = dt
	if err := rawDup.Validate(); err == nil {
		t.Fatal("Validate without prior Normalize must reject whitespace-padded duplicate agent_id")
	}
}

func TestStoreCRUDChannelBindingsAndSessions(t *testing.T) {
	dbPath := layout.DefaultHome(t.TempDir()).IMDB()
	agents := map[string]bool{"main": true, "ops": true}
	var lastNotice api.Notice
	var allowEvents []struct {
		rid     string
		agentID string
		users   []string
	}
	store, err := OpenStore(StoreOptions{
		DBPath:   dbPath,
		HasAgent: func(id string) bool { return agents[id] },
		OnNotice: func(n api.Notice) { lastNotice = n },
	})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	store.SetOnAllowUsersChanged(func(rid, agentID string, allowUsers []string) {
		allowEvents = append(allowEvents, struct {
			rid     string
			agentID string
			users   []string
		}{rid: rid, agentID: agentID, users: allowUsers})
	})

	// 文件权限 0600
	if st, statErr := os.Stat(dbPath); statErr != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("im.db stat err=%v perm=%o, want 0600", statErr, st.Mode().Perm())
	}

	// 1. 初始平台列表与空渠道池。
	types := store.IMTypes()
	if len(types) != 3 || types[0].Type != api.IMPlatformQQ || types[1].Type != api.IMPlatformTelegram || types[2].Type != api.IMPlatformDingTalk {
		t.Fatalf("IMTypes() = %+v", types)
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

	// 3. 新增 QQ 渠道（空名自动生成 qq-<app_id>），直接写入 agent_id；新建阶段不推送 allow_users 热更新。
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
	if len(list) != 1 || list[0].Name != "qq-102000001" || !list[0].Current || list[0].BoundAgent != "main" || list[0].AllowUsersCount != 4 {
		t.Fatalf("IMChannels(main) = %+v", list)
	}
	if lastNotice.Code != api.NoticeCodeIMAdded || lastNotice.Params["name"] != "qq-102000001" {
		t.Fatalf("notice after add = %+v", lastNotice)
	}
	if len(allowEvents) != 0 {
		t.Fatalf("create must not emit allow_users hot-reload, got %+v", allowEvents)
	}

	// 4. 严格 1:1：为 main 新增 dt-shared 时自动解绑其原渠道 qq-102000001；允许多个未绑定渠道共存。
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
	if snap := store.Snapshot(); snap.Channels["qq-102000001"].AgentID != "" || snap.Channels["dt-shared"].AgentID != "main" {
		t.Fatalf("1:1 switch on add failed: qq=%q dt=%q", snap.Channels["qq-102000001"].AgentID, snap.Channels["dt-shared"].AgentID)
	}
	if boundMain, err := store.BoundChannelE("main"); err != nil || boundMain != "dt-shared" {
		t.Fatalf("BoundChannelE(main) = (%q, %v), want dt-shared", boundMain, err)
	}

	// 验证底层 SQLite 局部唯一索引 ux_channels_agent：禁止第二个非空同 agent_id，但允许多个空串未绑定渠道。
	rawDB, err := store.getDB()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := rawDB.Create(&imChannelRow{
		Name: "dup-agent-ch", Type: "qq", Enabled: false, AgentID: "main",
		OptionsJSON: "{}", AllowUsersJSON: "[]", UpdatedAt: now,
	}).Error; err == nil {
		t.Fatal("ux_channels_agent must reject duplicate non-empty agent_id")
	}
	for _, uname := range []string{"unbound-a", "unbound-b"} {
		if err := rawDB.Create(&imChannelRow{
			Name: uname, Type: "qq", Enabled: false, AgentID: "",
			OptionsJSON: "{}", AllowUsersJSON: "[]", UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("multiple unbound channels must succeed, %s err=%v", uname, err)
		}
	}
	if err := rawDB.Where("name IN ?", []string{"unbound-a", "unbound-b"}).Delete(&imChannelRow{}).Error; err != nil {
		t.Fatal(err)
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

	// 5. 编辑已绑定渠道必须原地更新保留其原有 agent_id（即使调用方传入其他 agentID），通知省略 agent_id，并推送带真实归属的白名单热更新。
	if err := store.SaveIMChannel("ops", "dt-shared", map[string]string{
		api.IMFieldType:         api.IMPlatformDingTalk,
		api.IMFieldEnabled:      "true",
		api.IMFieldClientID:     "ding-100",
		api.IMFieldClientSecret: "sec-dt-v2",
		api.IMFieldRobotCode:    "robot-100",
		api.IMFieldAllowUsers:   "staff-9",
	}, false); err != nil {
		t.Fatalf("SaveIMChannel(edit): %v", err)
	}
	if len(allowEvents) != 1 || allowEvents[0].rid != "dingtalk:ding-100" || allowEvents[0].agentID != "main" || !reflect.DeepEqual(allowEvents[0].users, []string{"staff-9"}) {
		t.Fatalf("allowEvents after edit = %+v", allowEvents)
	}
	// 白名单未变更或编辑禁用渠道时不得触发热更新。
	if err := store.SaveIMChannel("main", "dt-shared", map[string]string{
		api.IMFieldType:         api.IMPlatformDingTalk,
		api.IMFieldEnabled:      "true",
		api.IMFieldClientID:     "ding-100",
		api.IMFieldClientSecret: "sec-dt-v3",
		api.IMFieldRobotCode:    "robot-100",
		api.IMFieldAllowUsers:   "staff-9",
	}, false); err != nil {
		t.Fatalf("SaveIMChannel(edit unchanged allow_users): %v", err)
	}
	if err := store.SaveIMChannel("ops", "ops-qq", map[string]string{
		"type": "qq", "enabled": "false", "app_id": "102000002", "app_secret": "s2", "allow_users": "x",
	}, false); err != nil {
		t.Fatalf("SaveIMChannel(edit disabled): %v", err)
	}
	if len(allowEvents) != 1 {
		t.Fatalf("unchanged/disabled edits must not emit allow_users hot-reload, got %+v", allowEvents)
	}
	if snap := store.Snapshot(); snap.Channels["dt-shared"].AgentID != "main" {
		t.Fatalf("edit must preserve agent_id=main, got %q", snap.Channels["dt-shared"].AgentID)
	}
	if _, hasAgent := lastNotice.Params[api.NoticeParamAgentID]; lastNotice.Code != api.NoticeCodeIMUpdated || hasAgent {
		t.Fatalf("edit notice must be im_updated without agent_id, got %+v", lastNotice)
	}

	// 6. 抢绑失败、未知渠道绑定失败、删除已绑定渠道失败、BindIMChannel 1:1 切换与 UnbindIMChannel。
	if err := store.BindIMChannel("main", "ops-qq"); err == nil || !strings.Contains(err.Error(), "ops") {
		t.Fatalf("binding occupied channel must fail, got %v", err)
	}
	if err := store.BindIMChannel("main", "unknown-ch"); err == nil || lastNotice.Code != api.NoticeCodeIMUnknown {
		t.Fatalf("binding unknown channel got err=%v notice=%+v", err, lastNotice)
	}
	if err := store.DeleteIMChannel("dt-shared"); err == nil || !strings.Contains(err.Error(), "unbind") {
		t.Fatalf("deleting bound channel must fail, got %v", err)
	}

	// BindIMChannel 切换 main 回 qq-102000001 -> dt-shared 自动解绑并可删除。
	if err := store.BindIMChannel("main", "qq-102000001"); err != nil {
		t.Fatalf("BindIMChannel(switch): %v", err)
	}
	if snap := store.Snapshot(); snap.Channels["qq-102000001"].AgentID != "main" || snap.Channels["dt-shared"].AgentID != "" {
		t.Fatalf("1:1 switch on BindIMChannel failed: qq=%q dt=%q", snap.Channels["qq-102000001"].AgentID, snap.Channels["dt-shared"].AgentID)
	}
	if err := store.DeleteIMChannel("dt-shared"); err != nil {
		t.Fatalf("DeleteIMChannel(dt-shared): %v", err)
	}
	if err := store.UnbindIMChannel(""); err == nil {
		t.Fatal("UnbindIMChannel empty agentID must fail")
	}
	if err := store.DeleteIMChannel("qq-102000001"); err == nil || !strings.Contains(err.Error(), "unbind") {
		t.Fatalf("deleting bound qq-102000001 must fail, got %v", err)
	}
	if err := store.UnbindIMChannel("main"); err != nil {
		t.Fatalf("UnbindIMChannel(main): %v", err)
	}
	if lastNotice.Code != api.NoticeCodeIMUnbound || lastNotice.Params[api.NoticeParamAgentID] != "main" {
		t.Fatalf("notice after unbind = %+v", lastNotice)
	}
	if boundMain, err := store.BoundChannelE("main"); err != nil || boundMain != "" {
		t.Fatalf("BoundChannelE(main) after unbind = (%q, %v), want empty", boundMain, err)
	}
	if err := store.DeleteIMChannel("qq-102000001"); err != nil {
		t.Fatalf("DeleteIMChannel(qq-102000001): %v", err)
	}

	// 7. Sessions 连接跟踪表读写与更新。
	now = time.Now().UTC().Truncate(time.Second)
	rec1 := SessionRecord{
		ChannelID: "qq:102000001",
		ChatType:  "c2c",
		PeerID:    "u9",
		AgentID:   "main",
		UserID:    "qq:102000001:c2c:u9",
		SessionID: "qq:102000001:c2c:u9:s1",
		UpdatedAt: now,
	}
	if err := store.UpsertSession(rec1); err != nil {
		t.Fatalf("UpsertSession(1): %v", err)
	}
	rec1.SessionID = "qq:102000001:c2c:u9:s2"
	rec1.UpdatedAt = now.Add(time.Minute)
	if err := store.UpsertSession(rec1); err != nil {
		t.Fatalf("UpsertSession(2): %v", err)
	}
	sessions, err := store.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "qq:102000001:c2c:u9:s2" {
		t.Fatalf("ListSessions = %+v", sessions)
	}
}

func TestTelegramAndDingTalkStoreHelpers(t *testing.T) {
	t.Setenv("TEST_TG_ENV_TOKEN", "777888999:env-secret-value")
	lit := ChannelConfig{Type: api.IMPlatformTelegram, Options: map[string]string{api.IMFieldBotToken: "123456:secret-part"}}
	if lit.RuntimeID() != "telegram:123456" || lit.DisplayAccount() != "123456" {
		t.Fatalf("literal TG identity = (%q, %q)", lit.RuntimeID(), lit.DisplayAccount())
	}
	envSet := ChannelConfig{Type: api.IMPlatformTelegram, Options: map[string]string{api.IMFieldBotToken: "${TEST_TG_ENV_TOKEN}"}}
	if envSet.RuntimeID() != "telegram:777888999" || envSet.DisplayAccount() != "777888999" {
		t.Fatalf("env-set TG identity = (%q, %q)", envSet.RuntimeID(), envSet.DisplayAccount())
	}
	envMiss := ChannelConfig{Type: api.IMPlatformTelegram, Options: map[string]string{api.IMFieldBotToken: "${MISSING_TG_ENV_TOKEN}"}}
	if envMiss.RuntimeID() != "" || envMiss.DisplayAccount() != "${MISSING_TG_ENV_TOKEN}" {
		t.Fatalf("env-miss TG identity = (%q, %q)", envMiss.RuntimeID(), envMiss.DisplayAccount())
	}
	dt := ChannelConfig{
		Type: api.IMPlatformDingTalk,
		Options: map[string]string{
			api.IMFieldClientID:     " ding-100 ",
			api.IMFieldClientSecret: "${DINGTALK_CLIENT_SECRET}",
		},
	}
	if dt.RuntimeID() != "dingtalk:ding-100" || dt.DisplayAccount() != "ding-100" {
		t.Fatalf("DingTalk identity = (%q, %q)", dt.RuntimeID(), dt.DisplayAccount())
	}
	if got := SenderIDLabel(api.IMPlatformDingTalk); got != "staff_id" {
		t.Fatalf("SenderIDLabel(dingtalk) = %q, want staff_id", got)
	}

	store, err := OpenStore(StoreOptions{
		DBPath:   filepath.Join(t.TempDir(), layout.IMDBFile),
		HasAgent: func(id string) bool { return id == "main" || id == "ops" },
	})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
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

func TestPlatformRegistryThirdPlatform(t *testing.T) {
	reg := NewPlatformRegistry()
	if err := reg.Register(PlatformDriver{}); err == nil {
		t.Fatal("empty platform type must fail registration")
	}
	err := reg.Register(PlatformDriver{
		Type:          "feishu",
		DisplayName:   "Feishu",
		SenderIDLabel: "open_id",
		NamePrefix:    "fs",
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
	if spec.Type != "feishu" || spec.SenderIDLabel != "open_id" || len(spec.Fields) != 4 {
		t.Fatalf("unexpected feishu TypeSpec: %+v", spec)
	}
	if err := drv.ValidateOptions(map[string]string{}, true); err == nil {
		t.Fatal("expected feishu validation failure when app_id missing")
	}
	if drv.RuntimeAccount(map[string]string{"app_id": "cli-1"}) != "cli-1" {
		t.Fatal("unexpected feishu RuntimeAccount")
	}
	if _, exists := LookupPlatform("feishu"); exists {
		t.Fatal("isolated registry must not pollute global default registry")
	}
}

func TestStoreSnapshotEAndBoundChannelEFailClosed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
	store, err := OpenStore(StoreOptions{
		DBPath:   dbPath,
		HasAgent: func(id string) bool { return id == "main" },
	})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if err := store.SaveIMChannel("main", "qq-main", map[string]string{
		api.IMFieldType:      api.IMPlatformQQ,
		api.IMFieldAppID:     "100001",
		api.IMFieldAppSecret: "sec",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel: %v", err)
	}
	if ch, err := store.BoundChannelE(""); err != nil || ch != "" {
		t.Fatalf("BoundChannelE(\"\") = (%q, %v), want empty", ch, err)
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
	if _, err := store.BoundChannelE("main"); err == nil {
		t.Fatal("BoundChannelE must return error on closed store")
	}
	if _, err := store.SnapshotE(); err == nil {
		t.Fatal("SnapshotE must return error on closed store")
	}
}
