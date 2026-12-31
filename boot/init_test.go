package boot

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/gateway"
	"HyperBot/service/layout"
	"HyperBot/service/sqlitex"
)

func TestRunInitFreshInstallCreatesModelMainAgentAndHTTPConfig(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-home")
	t.Setenv(EnvHomeDir, home)

	// 按顺序回答：预设名(默认) -> apitype(默认openai) -> model -> baseurl -> apikey(空->占位符->有效) -> ctx(默认) -> reasoning(空) -> vision(n) -> IM(n)
	input := strings.Join([]string{
		"",                        // preset: default
		"",                        // apitype: openai
		"gpt-4o",                  // model
		"https://api.example.com", // baseurl
		"",                        // empty apikey -> re-prompt
		gateway.PlaceholderAPIKey, // placeholder -> re-prompt
		"${OPENAI_API_KEY}",       // valid env ref apikey
		"128000",                  // context window
		"medium",                  // reasoning effort
		"y",                       // vision
		"n",                       // skip IM
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := RunInit(strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunInit failed: %v\noutput:\n%s", err, out.String())
	}

	// 验证目录结构已建立且不再创建 legacy state / global skills 目录。
	for _, sub := range []string{layout.GatewayFolder, layout.RunFolder, layout.AdaptersFolder, layout.CacheFolder, layout.LogsFolder} {
		if info, err := os.Stat(filepath.Join(home, sub)); err != nil || !info.IsDir() {
			t.Fatalf("expected dir %s to exist, err=%v", sub, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "state")); !os.IsNotExist(err) {
		t.Fatalf("legacy state dir must not be created, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(home, layout.SkillsFolder)); !os.IsNotExist(err) {
		t.Fatalf("global skills dir must not be created, stat err=%v", err)
	}
	for _, legacy := range []string{"gateway.json", "mcp.json", "adapters.json", filepath.Join(layout.AgentsFolder, gateway.DefaultAgentID, "agent.json")} {
		if _, err := os.Stat(filepath.Join(home, legacy)); !os.IsNotExist(err) {
			t.Fatalf("legacy file %s must not be created, stat err=%v", legacy, err)
		}
	}

	// 验证 gateway/gateway.db 权限为 0600，内容与自动生成的 main Agent 正确。
	dbPath := layout.NewHome(home).GatewayDB()
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("expected gateway.db to exist: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("gateway.db perm = %o, want 0600", info.Mode().Perm())
	}
	store := gateway.NewConfigStore(gateway.StoreOptions{DBPath: dbPath, HomeDir: home})
	t.Cleanup(func() { _ = store.Close() })
	cfg, err := store.LoadOrInit()
	if err != nil {
		t.Fatalf("LoadOrInit after RunInit: %v", err)
	}
	if !gateway.HasValidModels(cfg) {
		t.Fatalf("expected HasValidModels=true after RunInit")
	}
	m, ok := cfg.Models["default"]
	if !ok {
		t.Fatalf("missing default model preset: %+v", cfg.Models)
	}
	if m.Model != "gpt-4o" || m.BaseURL != "https://api.example.com" || m.APIKey != "${OPENAI_API_KEY}" ||
		m.APIType != "openai" || m.ContextWindow != 128000 || m.ReasoningEffort != "medium" || !m.Vision {
		t.Fatalf("unexpected saved model: %+v", m)
	}
	mainAg, ok := cfg.Agents[gateway.DefaultAgentID]
	if !ok {
		t.Fatalf("expected default main agent to be auto-created, got agents=%+v", cfg.Agents)
	}
	if mainAg.Model != "default" || mainAg.Name != gateway.DefaultAgentName {
		t.Fatalf("unexpected main agent: %+v", mainAg)
	}

	// 验证 adapters/http/config.json 已落盘且令牌未在 stdout 明文泄漏
	httpPath := layout.NewHome(home).HTTPConfig()
	httpStore := adapter.NewHTTPConfigStore(httpPath)
	httpCfg, err := httpStore.Ensure()
	if err != nil {
		t.Fatalf("load http config: %v", err)
	}
	if httpCfg.Addr != adapter.DefaultHTTPAddr || httpCfg.Token == "" {
		t.Fatalf("unexpected http config: %+v", httpCfg)
	}
	if strings.Contains(out.String(), httpCfg.Token) {
		t.Fatalf("RunInit stdout must not leak http token")
	}
	// 验证 adapters/im/im.db 已初始化。
	if _, err := os.Stat(layout.NewHome(home).IMDB()); err != nil {
		t.Fatalf("expected im.db to exist: %v", err)
	}
}

func TestRunInitWithIMChannelWritesIMDB(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-im")
	t.Setenv(EnvHomeDir, home)

	input := strings.Join([]string{
		"claude",              // preset name
		"anthropic",           // apitype
		"",                    // default anthropic model
		"",                    // default anthropic base url
		"sk-ant-test",         // apikey
		"",                    // default anthropic ctx window
		"",                    // reasoning effort
		"",                    // vision default (false)
		"y",                   // configure IM
		"qq",                  // platform
		"my-qq",               // channel name
		"1024001",             // app_id
		"${QQBOT_APP_SECRET}", // app_secret
		"userA, userB",        // allow_users
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := RunInit(strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunInit with IM failed: %v\noutput:\n%s", err, out.String())
	}

	dbPath := layout.NewHome(home).GatewayDB()
	store := gateway.NewConfigStore(gateway.StoreOptions{DBPath: dbPath, HomeDir: home})
	t.Cleanup(func() { _ = store.Close() })
	cfg, err := store.LoadOrInit()
	if err != nil {
		t.Fatalf("LoadOrInit: %v", err)
	}
	m := cfg.Models["claude"]
	if m.APIType != "anthropic" || m.Model != initAnthropicDefaultModel || m.ContextWindow != 200000 {
		t.Fatalf("unexpected anthropic preset: %+v", m)
	}
	if got := cfg.Agents[gateway.DefaultAgentID].Model; got != "claude" {
		t.Fatalf("main agent model = %q, want claude", got)
	}

	httpCfg, err := adapter.LoadHTTPConfigRaw(layout.NewHome(home).HTTPConfig())
	if err != nil {
		t.Fatalf("LoadHTTPConfigRaw: %v", err)
	}
	if httpCfg.Addr != adapter.DefaultHTTPAddr || len(httpCfg.Token) != 64 {
		t.Fatalf("unexpected http config: %+v", httpCfg)
	}

	imStore, err := adapter.OpenIMStore(adapter.IMStoreOptions{DBPath: layout.NewHome(home).IMDB()})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	defer func() { _ = imStore.Close() }()
	snap := imStore.Snapshot()
	ch, ok := snap.Channels["my-qq"]
	if !ok || ch.Type != api.IMPlatformQQ || ch.Option(api.IMFieldAppID) != "1024001" || ch.Option(api.IMFieldAppSecret) != "${QQBOT_APP_SECRET}" || !ch.Enabled {
		t.Fatalf("unexpected saved QQ channel: %+v", ch)
	}
	if len(snap.Routes) != 1 || snap.Routes[0] != (adapter.IMRouteConfig{Channel: "my-qq", AgentID: gateway.DefaultAgentID}) {
		t.Fatalf("expected default route my-qq -> main, got %+v", snap.Routes)
	}
}

func TestRunInitExistingConfigSkipAndAddSecondPreset(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-rerun")
	t.Setenv(EnvHomeDir, home)

	firstInput := strings.Join([]string{
		"", "", "", "", "sk-first", "", "", "", "n",
	}, "\n") + "\n"
	if err := RunInit(strings.NewReader(firstInput), &bytes.Buffer{}); err != nil {
		t.Fatalf("first RunInit: %v", err)
	}

	var skipOut bytes.Buffer
	if err := RunInit(strings.NewReader("n\nn\n"), &skipOut); err != nil {
		t.Fatalf("skip RunInit: %v\noutput:\n%s", err, skipOut.String())
	}
	if !strings.Contains(skipOut.String(), "Existing configuration detected") {
		t.Fatalf("expected existing config notice, got:\n%s", skipOut.String())
	}

	addInput := strings.Join([]string{
		"y",                        // add/update model
		"work",                     // preset name
		"openai",                   // apitype
		"deepseek-chat",            // model
		"https://api.deepseek.com", // baseurl
		"sk-second",                // apikey
		"64000",                    // context window
		"",                         // reasoning
		"n",                        // vision
		"n",                        // skip IM
	}, "\n") + "\n"
	if err := RunInit(strings.NewReader(addInput), &bytes.Buffer{}); err != nil {
		t.Fatalf("add second preset RunInit: %v", err)
	}

	dbPath := layout.NewHome(home).GatewayDB()
	store := gateway.NewConfigStore(gateway.StoreOptions{DBPath: dbPath, HomeDir: home})
	t.Cleanup(func() { _ = store.Close() })
	cfg, err := store.LoadOrInit()
	if err != nil {
		t.Fatalf("load gateway.db: %v", err)
	}
	if len(cfg.Models) != 2 || cfg.Models["default"].APIKey != "sk-first" || cfg.Models["work"].APIKey != "sk-second" {
		t.Fatalf("expected both default and work presets preserved, got %+v", cfg.Models)
	}
}

func TestRunInitRefusesCorruptedConfigs(t *testing.T) {
	const broken = "{not-valid-json"

	// 1. 损坏的 gateway/gateway.db
	home := filepath.Join(t.TempDir(), "hb-corrupt")
	t.Setenv(EnvHomeDir, home)
	dbPath := layout.NewHome(home).GatewayDB()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("not-a-sqlite-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunInit(strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("expected RunInit to refuse corrupted gateway.db")
	}
	raw, readErr := os.ReadFile(dbPath)
	if readErr != nil || string(raw) != "not-a-sqlite-db" {
		t.Fatalf("RunInit must not overwrite corrupted gateway.db, got %q (err=%v)", string(raw), readErr)
	}

	// 1b. 损坏的 gateway/observability.json
	homeObs := filepath.Join(t.TempDir(), "hb-corrupt-obs")
	t.Setenv(EnvHomeDir, homeObs)
	obsPath := layout.NewHome(homeObs).ObservabilityConfig()
	if err := os.MkdirAll(filepath.Dir(obsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(obsPath, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunInit(strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("expected RunInit to refuse corrupted observability.json")
	}
	rawObs, readObsErr := os.ReadFile(obsPath)
	if readObsErr != nil || string(rawObs) != broken {
		t.Fatalf("RunInit must not overwrite corrupted observability.json, got %q (err=%v)", string(rawObs), readObsErr)
	}

	// 2. 损坏的 adapters/http/config.json
	home2 := filepath.Join(t.TempDir(), "hb-corrupt-http")
	t.Setenv(EnvHomeDir, home2)
	httpPath := layout.NewHome(home2).HTTPConfig()
	if err := os.MkdirAll(filepath.Dir(httpPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(httpPath, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunInit(strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("expected RunInit to refuse corrupted http config")
	}
	raw2, readErr2 := os.ReadFile(httpPath)
	if readErr2 != nil || string(raw2) != broken {
		t.Fatalf("RunInit must not overwrite corrupted http config, got %q (err=%v)", string(raw2), readErr2)
	}

	// 3. 损坏的 adapters/im/im.db
	home3 := filepath.Join(t.TempDir(), "hb-corrupt-im")
	t.Setenv(EnvHomeDir, home3)
	imDBPath := layout.NewHome(home3).IMDB()
	if err := os.MkdirAll(filepath.Dir(imDBPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imDBPath, []byte("not-a-sqlite-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunInit(strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("expected RunInit to refuse corrupted im.db")
	}
	raw3, readErr3 := os.ReadFile(imDBPath)
	if readErr3 != nil || string(raw3) != "not-a-sqlite-db" {
		t.Fatalf("RunInit must not overwrite corrupted im.db, got %q (err=%v)", string(raw3), readErr3)
	}
}

func TestRunInitAbortsCleanlyOnUnexpectedEOF(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-eof")
	t.Setenv(EnvHomeDir, home)

	err := RunInit(strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "unexpected end of input") {
		t.Fatalf("expected unexpected EOF error, got %v", err)
	}
}

func TestRunInitWithDingTalkChannelWritesIMDB(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-dingtalk")
	t.Setenv(EnvHomeDir, home)

	input := strings.Join([]string{
		"",                          // preset default
		"",                          // apitype openai
		"",                          // model default
		"",                          // baseurl default
		"sk-dt-test",                // apikey
		"",                          // context window default
		"",                          // reasoning default
		"n",                         // vision
		"y",                         // configure IM
		"dingtalk",                  // platform
		"my-dt",                     // channel name
		"ding-app-99",               // client_id
		"${DINGTALK_CLIENT_SECRET}", // client_secret
		"robot-99",                  // robot_code
		"staff-1,staff-2",           // allow_users
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := RunInit(strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunInit with DingTalk failed: %v\noutput:\n%s", err, out.String())
	}

	imStore, err := adapter.OpenIMStore(adapter.IMStoreOptions{DBPath: layout.NewHome(home).IMDB()})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	defer func() { _ = imStore.Close() }()
	snap := imStore.Snapshot()
	ch, ok := snap.Channels["my-dt"]
	if !ok || ch.Type != api.IMPlatformDingTalk || !ch.Enabled ||
		ch.Option(api.IMFieldClientID) != "ding-app-99" ||
		ch.Option(api.IMFieldClientSecret) != "${DINGTALK_CLIENT_SECRET}" ||
		ch.Option(api.IMFieldRobotCode) != "robot-99" {
		t.Fatalf("unexpected saved DingTalk channel: %+v", ch)
	}
	if len(snap.Routes) != 1 || snap.Routes[0] != (adapter.IMRouteConfig{Channel: "my-dt", AgentID: gateway.DefaultAgentID}) {
		t.Fatalf("expected IM route my-dt -> main, got %+v", snap.Routes)
	}
}

func TestRunInitRefusesCorruptIMJSON(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-corrupt-im-json")
	t.Setenv(EnvHomeDir, home)
	imDBPath := layout.NewHome(home).IMDB()
	imStore, err := adapter.OpenIMStore(adapter.IMStoreOptions{DBPath: imDBPath})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	if err := imStore.SaveIMChannel("", "qq-bad", map[string]string{
		api.IMFieldType:      api.IMPlatformQQ,
		api.IMFieldAppID:     "100002",
		api.IMFieldAppSecret: "sec",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel: %v", err)
	}
	if err := imStore.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sqlitex.Open(imDBPath)
	if err != nil {
		t.Fatalf("sqlitex.Open: %v", err)
	}
	if err := rawDB.Exec("UPDATE channels SET options_json = '{corrupt' WHERE name = 'qq-bad'").Error; err != nil {
		_ = sqlitex.Close(rawDB)
		t.Fatalf("corrupt options_json: %v", err)
	}
	if err := sqlitex.Close(rawDB); err != nil {
		t.Fatal(err)
	}
	if err := RunInit(strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("expected RunInit to refuse im.db with corrupt JSON column")
	}
}

func TestRunInitIMAllowUsersDefaultIsFailClosed(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-im-default-closed")
	t.Setenv(EnvHomeDir, home)

	input := strings.Join([]string{
		"", "", "", "", "sk-test", "", "", "n",
		"y", "qq", "qq-closed", "1024002", "${QQBOT_APP_SECRET}",
		"", // empty Enter -> must remain empty (fail-closed)
	}, "\n") + "\n"
	if err := RunInit(strings.NewReader(input), &bytes.Buffer{}); err != nil {
		t.Fatalf("RunInit fail-closed allow_users: %v", err)
	}
	imStore, err := adapter.OpenIMStore(adapter.IMStoreOptions{DBPath: layout.NewHome(home).IMDB()})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	defer func() { _ = imStore.Close() }()
	snap, err := imStore.SnapshotE()
	if err != nil {
		t.Fatalf("SnapshotE: %v", err)
	}
	ch, ok := snap.Channels["qq-closed"]
	if !ok {
		t.Fatalf("missing qq-closed channel: %+v", snap.Channels)
	}
	if len(ch.AllowUsers) != 0 {
		t.Fatalf("default allow_users = %v, want empty (fail-closed)", ch.AllowUsers)
	}

	homeAll := filepath.Join(t.TempDir(), "hb-im-explicit-all")
	t.Setenv(EnvHomeDir, homeAll)
	inputAll := strings.Join([]string{
		"", "", "", "", "sk-test", "", "", "n",
		"y", "qq", "qq-all", "1024003", "${QQBOT_APP_SECRET}",
		"*", // explicit wildcard
	}, "\n") + "\n"
	if err := RunInit(strings.NewReader(inputAll), &bytes.Buffer{}); err != nil {
		t.Fatalf("RunInit explicit wildcard allow_users: %v", err)
	}
	imStore2, err := adapter.OpenIMStore(adapter.IMStoreOptions{DBPath: layout.NewHome(homeAll).IMDB()})
	if err != nil {
		t.Fatalf("OpenIMStore2: %v", err)
	}
	defer func() { _ = imStore2.Close() }()
	snap2, err := imStore2.SnapshotE()
	if err != nil {
		t.Fatalf("SnapshotE2: %v", err)
	}
	if got := snap2.Channels["qq-all"].AllowUsers; len(got) != 1 || got[0] != "*" {
		t.Fatalf("explicit allow_users = %v, want [*]", got)
	}
}
