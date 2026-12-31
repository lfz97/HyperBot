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
)

func TestRunInitFreshInstallCreatesModelMainAgentAndAdaptersConfig(t *testing.T) {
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

	// 验证目录结构已建立
	for _, sub := range []string{layout.RunFolder, layout.AdaptersFolder, layout.StateFolder, layout.CacheFolder, layout.LogsFolder} {
		if info, err := os.Stat(filepath.Join(home, sub)); err != nil || !info.IsDir() {
			t.Fatalf("expected dir %s to exist, err=%v", sub, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, layout.SkillsFolder)); !os.IsNotExist(err) {
		t.Fatalf("global skills dir must not be created, stat err=%v", err)
	}

	// 验证 gateway.json 内容与自动生成的 agents/main/agent.json
	cfgPath := filepath.Join(home, layout.GatewayConfigFile)
	store := gateway.NewConfigStore(gateway.StoreOptions{ConfigPath: cfgPath, HomeDir: home})
	res, err := store.LoadOrInit()
	if err != nil {
		t.Fatalf("LoadOrInit after RunInit: %v", err)
	}
	if !gateway.HasValidModels(res.Config) {
		t.Fatalf("expected HasValidModels=true after RunInit")
	}
	m, ok := res.Config.Models["default"]
	if !ok {
		t.Fatalf("missing default model preset: %+v", res.Config.Models)
	}
	if m.Model != "gpt-4o" || m.BaseURL != "https://api.example.com" || m.APIKey != "${OPENAI_API_KEY}" ||
		m.APIType != "openai" || m.ContextWindow != 128000 || m.ReasoningEffort != "medium" || !m.Vision {
		t.Fatalf("unexpected saved model: %+v", m)
	}
	mainAg, ok := res.Config.Agents[gateway.DefaultAgentID]
	if !ok {
		t.Fatalf("expected default main agent to be auto-created, got agents=%+v", res.Config.Agents)
	}
	if mainAg.Model != "default" || mainAg.Name != gateway.DefaultAgentName {
		t.Fatalf("unexpected main agent: %+v", mainAg)
	}

	// 验证 adapters.json 已落盘且令牌未在 stdout 明文泄漏
	adaptersPath := filepath.Join(home, layout.AdaptersConfigFile)
	adapterStore := adapter.NewConfigStore(adapter.StoreOptions{ConfigPath: adaptersPath})
	httpCfg, err := adapterStore.EnsureHTTPConfig()
	if err != nil {
		t.Fatalf("load adapters.json: %v", err)
	}
	if httpCfg.Addr != adapter.DefaultHTTPAddr || httpCfg.Token == "" {
		t.Fatalf("unexpected http config: %+v", httpCfg)
	}
	if strings.Contains(out.String(), httpCfg.Token) {
		t.Fatalf("RunInit stdout must not leak http token")
	}
}

func TestRunInitWithIMChannelWritesAdaptersJSON(t *testing.T) {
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

	cfgPath := filepath.Join(home, layout.GatewayConfigFile)
	store := gateway.NewConfigStore(gateway.StoreOptions{ConfigPath: cfgPath, HomeDir: home})
	res, err := store.LoadOrInit()
	if err != nil {
		t.Fatalf("LoadOrInit: %v", err)
	}
	m := res.Config.Models["claude"]
	if m.APIType != "anthropic" || m.Model != initAnthropicDefaultModel || m.ContextWindow != 200000 {
		t.Fatalf("unexpected anthropic preset: %+v", m)
	}
	if got := res.Config.Agents[gateway.DefaultAgentID].Model; got != "claude" {
		t.Fatalf("main agent model = %q, want claude", got)
	}

	// IM 渠道与绑定写入 adapters.json，而非 gateway.json
	gwRaw, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(gwRaw), `"channels"`) || strings.Contains(string(gwRaw), `"im_bindings"`) {
		t.Fatalf("gateway.json must not contain IM channels/bindings:\n%s", string(gwRaw))
	}
	adaptersPath := filepath.Join(home, layout.AdaptersConfigFile)
	adapterCfg, err := adapter.LoadConfigRaw(adaptersPath)
	if err != nil {
		t.Fatalf("LoadConfigRaw(adapters.json): %v", err)
	}
	if adapterCfg.HTTP.Addr != adapter.DefaultHTTPAddr || len(adapterCfg.HTTP.Token) != 64 {
		t.Fatalf("unexpected adapters http config: %+v", adapterCfg.HTTP)
	}
	if adapterCfg.IM == nil {
		t.Fatalf("expected IM config in adapters.json, got nil")
	}
	ch, ok := adapterCfg.IM.Channels["my-qq"]
	if !ok || ch.Type != api.IMPlatformQQ || ch.Option(api.IMFieldAppID) != "1024001" || ch.Option(api.IMFieldAppSecret) != "${QQBOT_APP_SECRET}" || !ch.Enabled {
		t.Fatalf("unexpected saved QQ channel: %+v", ch)
	}
	if adapterCfg.IM.Bindings[gateway.DefaultAgentID] != "my-qq" {
		t.Fatalf("expected IM binding main -> my-qq, got %+v", adapterCfg.IM.Bindings)
	}
}

func TestRunInitExistingConfigSkipAndAddSecondPreset(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-rerun")
	t.Setenv(EnvHomeDir, home)

	// 首次初始化写入 default
	firstInput := strings.Join([]string{
		"", "", "", "", "sk-first", "", "", "", "n",
	}, "\n") + "\n"
	if err := RunInit(strings.NewReader(firstInput), &bytes.Buffer{}); err != nil {
		t.Fatalf("first RunInit: %v", err)
	}

	// 二次运行跳过模型与 IM：保持原有配置不动
	var skipOut bytes.Buffer
	if err := RunInit(strings.NewReader("n\nn\n"), &skipOut); err != nil {
		t.Fatalf("skip RunInit: %v\noutput:\n%s", err, skipOut.String())
	}
	if !strings.Contains(skipOut.String(), "Existing configuration detected") {
		t.Fatalf("expected existing config notice, got:\n%s", skipOut.String())
	}

	// 三次运行追加第二个预设 work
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

	cfgPath := filepath.Join(home, layout.GatewayConfigFile)
	cfg, err := gateway.LoadGatewayConfigRaw(cfgPath)
	if err != nil {
		t.Fatalf("load gateway.json: %v", err)
	}
	if len(cfg.Models) != 2 || cfg.Models["default"].APIKey != "sk-first" || cfg.Models["work"].APIKey != "sk-second" {
		t.Fatalf("expected both default and work presets preserved, got %+v", cfg.Models)
	}
}

func TestRunInitRefusesCorruptedConfigs(t *testing.T) {
	// 1. 损坏的 gateway.json
	home := filepath.Join(t.TempDir(), "hb-corrupt")
	t.Setenv(EnvHomeDir, home)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, layout.GatewayConfigFile)
	const broken = "{not-valid-json"
	if err := os.WriteFile(cfgPath, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RunInit(strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("expected RunInit to refuse corrupted gateway.json")
	}
	raw, readErr := os.ReadFile(cfgPath)
	if readErr != nil || string(raw) != broken {
		t.Fatalf("RunInit must not overwrite corrupted gateway.json, got %q (err=%v)", string(raw), readErr)
	}

	// 2. 损坏的 adapters.json
	home2 := filepath.Join(t.TempDir(), "hb-corrupt-adapters")
	t.Setenv(EnvHomeDir, home2)
	if err := os.MkdirAll(home2, 0o755); err != nil {
		t.Fatal(err)
	}
	adaptersPath := filepath.Join(home2, layout.AdaptersConfigFile)
	if err := os.WriteFile(adaptersPath, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunInit(strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("expected RunInit to refuse corrupted adapters.json")
	}
	raw2, readErr2 := os.ReadFile(adaptersPath)
	if readErr2 != nil || string(raw2) != broken {
		t.Fatalf("RunInit must not overwrite corrupted adapters.json, got %q (err=%v)", string(raw2), readErr2)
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

func TestRunInitWithDingTalkChannelWritesAdaptersJSON(t *testing.T) {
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

	adaptersPath := filepath.Join(home, layout.AdaptersConfigFile)
	adapterCfg, err := adapter.LoadConfigRaw(adaptersPath)
	if err != nil {
		t.Fatalf("LoadConfigRaw(adapters.json): %v", err)
	}
	if adapterCfg.IM == nil {
		t.Fatalf("expected IM config in adapters.json, got nil")
	}
	ch, ok := adapterCfg.IM.Channels["my-dt"]
	if !ok || ch.Type != api.IMPlatformDingTalk || !ch.Enabled ||
		ch.Option(api.IMFieldClientID) != "ding-app-99" ||
		ch.Option(api.IMFieldClientSecret) != "${DINGTALK_CLIENT_SECRET}" ||
		ch.Option(api.IMFieldRobotCode) != "robot-99" {
		t.Fatalf("unexpected saved DingTalk channel: %+v", ch)
	}
	if adapterCfg.IM.Bindings[gateway.DefaultAgentID] != "my-dt" {
		t.Fatalf("expected IM binding main -> my-dt, got %+v", adapterCfg.IM.Bindings)
	}
}
