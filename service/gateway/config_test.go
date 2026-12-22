package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
)

func TestDefaultGatewayConfigValidates(t *testing.T) {
	cfg := DefaultGatewayConfig()
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultGatewayConfig Validate: %v", err)
	}
	if len(cfg.Agents) != 0 {
		t.Fatalf("default gateway config must have empty agents, got %+v", cfg.Agents)
	}
	m := cfg.Models[DefaultModelPreset]
	if m.MaxTokens != config.DefaultMaxTokens || m.MaxViewImagesLimit() != config.DefaultMaxViewImages || m.ReasoningEffort != "" {
		t.Fatalf("unexpected model defaults: %+v", m)
	}
}

func TestLoadGatewayConfigMultiAgentAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DefaultConfigFile)
	raw := `{
  "observability": {"service": "langfuse", "enabled": true, "host": "lf:4317"},
  "models": {
    "default": {
      "model": "  deepseek-reasoner ",
      "baseurl": "https://api.deepseek.com",
      "apikey": "sk-ds",
      "apitype": " OpenAI ",
      "contextwindow": 1000000,
      "max_view_images": 0
    },
    "claude": {
      "model": "claude-sonnet-4-6",
      "baseurl": "https://api.anthropic.com",
      "apikey": "sk-ant",
      "apitype": "anthropic",
      "auth_header": "  Authorization ",
      "contextwindow": 200000,
      "vision": true
    }
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(dir, "main", AgentConfig{
		Name:    "HyperBot",
		Model:   "default",
		HttpMcp: []config.HttpMCP{{Enabled: true, Name: "srv", Type: config.Streamable_HTTP, Endpoint: "http://127.0.0.1:8080/mcp"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(dir, "ops", AgentConfig{
		Name:  "OpsBot",
		Model: "claude",
	}); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := loadDiskConfig(path)
	if err != nil {
		t.Fatalf("loadDiskConfig: %v", err)
	}
	if got := cfg.Models["default"]; got.Model != "deepseek-reasoner" || got.APIType != config.APITypeOpenAI || got.MaxViewImagesLimit() != 0 {
		t.Fatalf("normalized default model = %+v", got)
	}
	if got := cfg.Models["claude"]; got.AuthHeader != "Authorization" || !got.Vision || got.MaxTokens != config.DefaultMaxTokens {
		t.Fatalf("normalized claude model = %+v", got)
	}
	if len(cfg.Agents) != 2 {
		t.Fatalf("agents = %d, want 2", len(cfg.Agents))
	}

	cases := []struct {
		name string
		edit func(*GatewayConfig)
	}{
		{"unknown model preset", func(c *GatewayConfig) {
			ag := c.Agents["ops"]
			ag.Model = "missing-model"
			c.Agents["ops"] = ag
		}},
		{"invalid apitype", func(c *GatewayConfig) {
			m := c.Models["default"]
			m.APIType = "grpc"
			c.Models["default"] = m
		}},
		{"negative contextwindow", func(c *GatewayConfig) {
			m := c.Models["default"]
			m.ContextWindow = -1
			c.Models["default"] = m
		}},
		{"negative maxtokens", func(c *GatewayConfig) {
			m := c.Models["default"]
			m.MaxTokens = -5
			c.Models["default"] = m
		}},
		{"negative max_view_images", func(c *GatewayConfig) {
			neg := -1
			m := c.Models["default"]
			m.MaxViewImages = &neg
			c.Models["default"] = m
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := cfg.Clone()
			tc.edit(bad)
			bad.Normalize()
			if err := bad.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestResolveAgentConfigHandlesPresetsAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".hyperbot")
	opsDir := filepath.Join(cfgDir, DefaultAgentsFolder, "ops")
	if err := os.MkdirAll(opsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opsDir, PersonaSoulFile), []byte("Ops persona."), 0o600); err != nil {
		t.Fatal(err)
	}

	gwCfg := newTestGatewayConfig()
	gwCfg.Models["claude"] = config.Model{
		Model:         "claude-sonnet-4-6",
		BaseURL:       "https://api.anthropic.com",
		APIKey:        "sk-claude",
		APIType:       config.APITypeAnthropic,
		ContextWindow: 200000,
		Vision:        true,
	}
	gwCfg.Agents["ops"] = AgentConfig{
		Model: "claude",
	}
	gwCfg.Normalize()

	opts := StoreOptions{
		ConfigPath: filepath.Join(cfgDir, DefaultConfigFile),
		ConfigDir:  cfgDir,
		WorkDir:    "/default/ws",
		OutputDir:  filepath.Join(dir, "output"),
	}

	if _, err := gwCfg.ResolveAgentConfig("", opts); err == nil {
		t.Fatal("ResolveAgentConfig with empty agentID must return error")
	}
	if got := (&GatewayConfig{}).AgentDisplayName("main"); got != "main" {
		t.Fatalf("empty GatewayConfig.AgentDisplayName(\"main\") = %q, want \"main\"", got)
	}

	mainCfg, err := gwCfg.ResolveAgentConfig("main", opts)
	if err != nil {
		t.Fatalf("ResolveAgentConfig(main): %v", err)
	}
	if mainCfg.Workspace != "/default/ws" || mainCfg.DataDir != filepath.Join(cfgDir, DefaultAgentsFolder, "main") ||
		mainCfg.AgentID != "main" {
		t.Fatalf("unexpected main resolved config: %+v", mainCfg)
	}
	wantMainSkills := []string{
		filepath.Join(cfgDir, DefaultAgentsFolder, "main", DefaultSkillsFolder),
		filepath.Join(cfgDir, DefaultSkillsFolder),
	}
	if !reflect.DeepEqual(mainCfg.SkillDirs, wantMainSkills) {
		t.Fatalf("main SkillDirs = %v, want private-then-global %v", mainCfg.SkillDirs, wantMainSkills)
	}

	opsCfg, err := gwCfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("ResolveAgentConfig(ops): %v", err)
	}
	if opsCfg.AgentName != "ops" || opsCfg.Workspace != "/default/ws" ||
		opsCfg.Model.Model != "claude-sonnet-4-6" || !opsCfg.Model.Vision || opsCfg.Model.MaxTokens != config.DefaultMaxTokens {
		t.Fatalf("unexpected ops resolved config: %+v", opsCfg)
	}
	if !strings.Contains(opsCfg.AgentPrompt, "Ops persona.") {
		t.Fatalf("ops AgentPrompt = %q, want SOUL.md content", opsCfg.AgentPrompt)
	}
}

func TestConfigStoreSaveModelFieldsAndReload(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".hyperbot")
	cfgPath := filepath.Join(cfgDir, DefaultConfigFile)
	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		ConfigDir:  cfgDir,
		WorkDir:    filepath.Join(dir, "ws"),
		OutputDir:  filepath.Join(dir, "out"),
	})

	if res, err := store.Bootstrap(); err != nil || res.Config == nil || HasValidModels(res.Config) || len(res.Config.Models) != 0 {
		t.Fatalf("Bootstrap(missing) = (%+v, %v), want empty ready cfg", res, err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("Bootstrap(missing) must not touch disk, stat err = %v", err)
	}

	// 校验失败不写盘
	if _, err := store.saveModelPreset(DefaultModelPreset, map[string]string{"model": ""}, presetSaveUpsert); err == nil {
		t.Fatal("invalid saveModelPreset must fail")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("failed saveModelPreset must not create file, stat err = %v", err)
	}

	// 首次保存新建 gateway.json 并自动创建默认 agents/main/agent.json，且 gateway.json 不落 agents 与 user 段
	firstVals := map[string]string{
		"model":            "claude-opus-4-6",
		"baseurl":          "https://api.example.com",
		"apikey":           "sk-first",
		"apitype":          "anthropic",
		"auth_header":      "Authorization",
		"contextwindow":    "200000",
		"reasoning_effort": "high",
		"vision":           "true",
	}
	saved, err := store.saveModelPreset(DefaultModelPreset, firstVals, presetSaveUpsert)
	if err != nil {
		t.Fatalf("saveModelPreset(create): %v", err)
	}
	if _, err := os.Stat(agentManifestPath(cfgDir, testAgentID)); err != nil {
		t.Fatalf("agents/main/agent.json must be auto-created by first valid saveModelPreset, stat err=%v", err)
	}
	if mainAg, ok := saved.Agents[testAgentID]; !ok || mainAg.Model != DefaultModelPreset || mainAg.Name != DefaultAgentName {
		t.Fatalf("auto-created main agent = (%+v, %v), want name=%q model=%q", mainAg, ok, DefaultAgentName, DefaultModelPreset)
	}
	rawSaved, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(rawSaved), `"agents"`) || strings.Contains(string(rawSaved), `"user"`) {
		t.Fatalf("gateway.json must not serialize agents or user block: %s", rawSaved)
	}

	// 在磁盘上补充第二组 agent 包、observability 与 main 的 MCP，随后验证局部覆写保留全部其余段
	saved.Observability = config.Observability{Service: "langfuse", Host: "lf:4317", Enabled: true}
	saved.Models["secondary"] = config.Model{Model: "gpt-4o", BaseURL: "https://oai", APIKey: "sk-2", APIType: config.APITypeOpenAI, ContextWindow: 128000}
	raw, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(cfgDir, "main", AgentConfig{
		Name:    "HyperBot",
		Model:   DefaultModelPreset,
		HttpMcp: []config.HttpMCP{{Enabled: true, Name: "docs", Type: config.SSE, Endpoint: "http://127.0.0.1:8080/sse"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(cfgDir, "ops", AgentConfig{
		Name:  "OpsBot",
		Model: "secondary",
	}); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.Reload()
	if err != nil || reloaded == nil || len(reloaded.Agents) != 2 {
		t.Fatalf("Reload = (%v, %v)", reloaded, err)
	}
	if _, err := store.Reload(); err != nil {
		t.Fatalf("second Reload failed: %v", err)
	}

	// 局部更新 default 预设，不得破坏 auth_header/maxtokens/mcp/observability/ops
	updatedVals := map[string]string{
		"model":            "deepseek-chat",
		"baseurl":          "https://api.deepseek.com",
		"apikey":           "sk-new",
		"apitype":          "openai",
		"contextwindow":    "64000",
		"reasoning_effort": "",
		"vision":           "false",
	}
	afterPatch, err := store.saveModelPreset(DefaultModelPreset, updatedVals, presetSaveUpdate)
	if err != nil {
		t.Fatalf("saveModelPreset(patch): %v", err)
	}
	if !afterPatch.Observability.Enabled || len(afterPatch.Agents) != 2 ||
		afterPatch.Models["default"].AuthHeader != "Authorization" ||
		len(afterPatch.Agents["main"].HttpMcp) != 1 {
		t.Fatalf("saveModelPreset clobbered preserved sections: %+v", afterPatch)
	}

	// 写入非法 JSON 时 Reload 报错但保留原快照
	if err := os.WriteFile(cfgPath, []byte(`{"models":`), 0o600); err != nil {
		t.Fatal(err)
	}
	badReload, badErr := store.Reload()
	if badErr == nil || badReload != nil {
		t.Fatalf("invalid Reload = (%v, %v), want error", badReload, badErr)
	}
	if snap := store.Snapshot(); snap == nil || snap.Models["default"].Model != "deepseek-chat" {
		t.Fatalf("invalid reload must keep previous valid snapshot, got %+v", snap)
	}
}

func TestCoreModelConfigValidation(t *testing.T) {
	// DefaultGatewayConfig 使用占位 apikey：结构 Validate 可过，但 CoreModel 尚未配好
	cfg := DefaultGatewayConfig()
	if HasValidCoreModelConfig(cfg) {
		t.Fatal("placeholder apikey must not satisfy HasValidCoreModelConfig")
	}
	if HasValidCoreModelConfig(&GatewayConfig{}) {
		t.Fatal("empty config must not satisfy HasValidCoreModelConfig")
	}
	partial := &GatewayConfig{
		Models: map[string]config.Model{
			DefaultModelPreset: {
				Model:   "deepseek-chat",
				BaseURL: "https://api.deepseek.com",
				APIType: config.APITypeOpenAI,
			},
		},
	}
	partial.Normalize()
	if HasValidCoreModelConfig(partial) {
		t.Fatal("missing apikey must fail HasValidCoreModelConfig")
	}

	// 补齐有效 apikey 后但没有 Agent：核心模型检验与 Validate 均放行（由客户端引导创建 Agent）
	m := partial.Models[DefaultModelPreset]
	m.APIKey = "sk-real"
	partial.Models[DefaultModelPreset] = m
	if !HasValidCoreModelConfig(partial) {
		t.Fatal("complete model preset with empty agents must pass HasValidCoreModelConfig")
	}
	if err := partial.Validate(); err != nil {
		t.Fatalf("empty agents with valid model must pass Validate(): %v", err)
	}
}

func TestAgentMCPValidation(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-real"
	cfg.Models[DefaultModelPreset] = m
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if _, err := cfg.ResolveAgentConfig(testAgentID, StoreOptions{WorkDir: "/ws"}); err != nil {
		t.Fatalf("ResolveAgentConfig: %v", err)
	}

	// MCP 校验：空名称、缺 endpoint/command、跨类型重名均须报错
	for _, tc := range []struct {
		name string
		edit func(*AgentConfig)
	}{
		{"empty http name", func(a *AgentConfig) {
			a.HttpMcp = []config.HttpMCP{{Enabled: true, Endpoint: "http://127.0.0.1/mcp"}}
		}},
		{"empty http endpoint", func(a *AgentConfig) {
			a.HttpMcp = []config.HttpMCP{{Enabled: true, Name: "h1"}}
		}},
		{"empty stdin command", func(a *AgentConfig) {
			a.StdinMcp = []config.StdinMCP{{Enabled: true, Name: "s1"}}
		}},
		{"duplicate across http and stdin", func(a *AgentConfig) {
			a.HttpMcp = []config.HttpMCP{{Enabled: true, Name: "dup", Endpoint: "http://127.0.0.1/mcp"}}
			a.StdinMcp = []config.StdinMCP{{Enabled: true, Name: "dup", Command: "echo"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := cfg.Clone()
			ag := bad.Agents[testAgentID]
			tc.edit(&ag)
			bad.Agents[testAgentID] = ag
			bad.Normalize()
			if err := bad.Validate(); err == nil {
				t.Fatalf("expected MCP validation error for %s", tc.name)
			}
		})
	}
}

func TestConfigStoreBootstrapScenarios(t *testing.T) {
	newStore := func(t *testing.T) (*ConfigStore, string, string) {
		t.Helper()
		dir := t.TempDir()
		cfgDir := filepath.Join(dir, ".hyperbot")
		cfgPath := filepath.Join(cfgDir, DefaultConfigFile)
		return NewConfigStore(StoreOptions{
			ConfigPath: cfgPath,
			ConfigDir:  cfgDir,
			WorkDir:    filepath.Join(dir, "ws"),
			OutputDir:  filepath.Join(dir, "out"),
		}), cfgDir, cfgPath
	}

	// 1. 缺失 gateway.json：NeedsConfig=true 且不触盘建文件
	t.Run("missing_file", func(t *testing.T) {
		store, _, cfgPath := newStore(t)
		res, err := store.Bootstrap()
		if err != nil || res.Config == nil || HasValidModels(res.Config) || len(res.Config.Models) != 0 {
			t.Fatalf("Bootstrap(missing) = (%+v, %v)", res, err)
		}
		if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
			t.Fatalf("missing gateway.json must not be created, stat err=%v", statErr)
		}
	})

	// 2. 部分填写（如占位 apikey）：HasValidModels=false，不自动生成 main，且 ModelPresetFields 可预填已有字段（apikey 置空）
	t.Run("partial_model_prefill", func(t *testing.T) {
		store, cfgDir, cfgPath := newStore(t)
		partial := DefaultGatewayConfig()
		m := partial.Models[DefaultModelPreset]
		m.Model = "my-partial-model"
		m.BaseURL = "https://partial.example/v1"
		partial.Models[DefaultModelPreset] = m
		raw, _ := json.MarshalIndent(partial, "", "  ")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := store.Bootstrap()
		if err != nil || res.Config == nil || HasValidModels(res.Config) || len(res.Config.Agents) != 0 {
			t.Fatalf("Bootstrap(partial) = (%+v, %v)", res, err)
		}
		fields, ok := store.ModelPresetFields(DefaultModelPreset)
		if !ok || fields["model"] != "my-partial-model" || fields["baseurl"] != "https://partial.example/v1" || fields["apikey"] != "" {
			t.Fatalf("ModelPresetFields did not prefill partial draft: (%+v, %v)", fields, ok)
		}
	})

	// 3. 模型完整但无任何 agent.json：自动创建默认 agents/main/agent.json 指向有效预设
	t.Run("valid_without_agents_creates_default_main", func(t *testing.T) {
		store, cfgDir, cfgPath := newStore(t)
		cfg := DefaultGatewayConfig()
		m := cfg.Models[DefaultModelPreset]
		m.APIKey = "sk-boot"
		cfg.Models[DefaultModelPreset] = m
		raw, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := store.Bootstrap()
		if err != nil || res.Config == nil || !HasValidModels(res.Config) {
			t.Fatalf("Bootstrap(empty-agents) = (%+v, %v)", res, err)
		}
		mainAg, ok := res.Config.Agents[DefaultAgentID]
		if !ok || mainAg.Name != DefaultAgentName || mainAg.Model != DefaultModelPreset {
			t.Fatalf("expected auto-created main agent, got %+v", res.Config.Agents)
		}
		if _, err := os.Stat(agentManifestPath(cfgDir, DefaultAgentID)); err != nil {
			t.Fatalf("agents/main/agent.json must be auto-created on disk, stat err=%v", err)
		}
	})

	// 4. 已有合法 agent 且含损坏兄弟目录：返回合法 Agent 与被忽略目录告警，不额外生成 main
	t.Run("valid_with_existing_agents_and_warning", func(t *testing.T) {
		store, cfgDir, cfgPath := newStore(t)
		cfg := DefaultGatewayConfig()
		m := cfg.Models[DefaultModelPreset]
		m.APIKey = "sk-boot"
		cfg.Models[DefaultModelPreset] = m
		raw, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeAgentManifestAtomic(cfgDir, "ops", AgentConfig{Name: "Ops", Model: DefaultModelPreset}); err != nil {
			t.Fatal(err)
		}
		badDir := agentDir(cfgDir, "badjson")
		if err := os.MkdirAll(badDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badDir, DefaultAgentFile), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := store.Bootstrap()
		if err != nil || res.Config == nil || !HasValidModels(res.Config) {
			t.Fatalf("Bootstrap(existing) = (%+v, %v)", res, err)
		}
		if _, ok := res.Config.Agents["ops"]; !ok || len(res.Config.Agents) != 1 {
			t.Fatalf("expected only ops agent (no auto main), got %+v", res.Config.Agents)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "badjson") {
			t.Fatalf("Warnings = %v, want badjson warning", res.Warnings)
		}
	})
}

func TestChannelsConfigAndResolveSecret(t *testing.T) {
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

	// 旧版 channels.qq 数组格式应返回明确迁移提示
	legacyRaw := `{
  "models": {"default": {"model": "m", "baseurl": "https://x", "apikey": "sk-1", "apitype": "openai"}},
  "channels": {"qq": [{"enabled": true, "app_id": "102000001", "app_secret": "s", "agent": "main"}]}
}`
	if err := os.WriteFile(path, []byte(legacyRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGatewayConfigRaw(path); err == nil || !strings.Contains(err.Error(), "legacy channels array format") {
		t.Fatalf("legacy channels.qq[] err = %v, want migration hint", err)
	}

	raw := `{
  "observability": {"service": "langfuse", "enabled": false},
  "models": {
    "default": {
      "model": "deepseek-reasoner",
      "baseurl": "https://api.deepseek.com",
      "apikey": "sk-test",
      "apitype": "openai"
    }
  },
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
  "im_bindings": {
    "main": " qq-main "
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := loadDiskConfig(path)
	if err != nil {
		t.Fatalf("loadDiskConfig: %v", err)
	}
	if len(cfg.Channels) != 2 || len(cfg.IMBindings) != 1 {
		t.Fatalf("channels/im_bindings = (%+v, %+v)", cfg.Channels, cfg.IMBindings)
	}
	ch := cfg.Channels["qq-main"]
	if ch.Type != api.IMPlatformQQ || ch.AppID != "102000001" || ch.AppSecret != "${TEST_QQ_SECRET}" {
		t.Fatalf("unexpected normalized channel = %+v", ch)
	}
	if !reflect.DeepEqual(ch.AllowUsers, []string{"user-a", "user-b"}) {
		t.Fatalf("normalized AllowUsers = %v", ch.AllowUsers)
	}
	if cfg.IMBindings["main"] != "qq-main" {
		t.Fatalf("normalized im_bindings = %+v", cfg.IMBindings)
	}

	// Clone 必须深拷贝 AllowUsers 与 IMBindings
	cloned := cfg.Clone()
	clonedCh := cloned.Channels["qq-main"]
	clonedCh.AllowUsers[0] = "mutated"
	cloned.IMBindings["main"] = "mutated"
	if cfg.Channels["qq-main"].AllowUsers[0] != "user-a" || cfg.IMBindings["main"] != "qq-main" {
		t.Fatal("Clone must deep-copy channels AllowUsers and im_bindings")
	}

	// 验证 RuntimeID 与 DisplayAccount 的跨平台归一化行为
	if got := (IMChannelConfig{Type: api.IMPlatformQQ, AppID: " 102000001 "}).RuntimeID(); got != "qq:102000001" {
		t.Fatalf("QQ RuntimeID = %q, want qq:102000001", got)
	}
	if got := (IMChannelConfig{Type: api.IMPlatformQQ, AppID: "   "}).RuntimeID(); got != "" {
		t.Fatalf("empty QQ RuntimeID = %q, want empty", got)
	}
	if got := (IMChannelConfig{Type: "irc", AppID: "x"}).RuntimeID(); got != "" {
		t.Fatalf("unsupported type RuntimeID = %q, want empty", got)
	}
	if got := (IMChannelConfig{Type: api.IMPlatformQQ, AppID: " 102000001 "}).DisplayAccount(); got != "102000001" {
		t.Fatalf("QQ DisplayAccount = %q, want 102000001", got)
	}
	if got := (IMChannelConfig{Type: "irc", AppID: "x"}).DisplayAccount(); got != "" {
		t.Fatalf("unsupported type DisplayAccount = %q, want empty", got)
	}

	// 校验非法场景
	badCases := []struct {
		name string
		edit func(*GatewayConfig)
	}{
		{"invalid channel name", func(c *GatewayConfig) {
			c.Channels["bad name"] = IMChannelConfig{Type: "qq", Enabled: false}
		}},
		{"unsupported type", func(c *GatewayConfig) {
			c.Channels["other"] = IMChannelConfig{Type: "irc", Enabled: false}
		}},
		{"duplicate app_id", func(c *GatewayConfig) {
			c.Channels["qq-dup"] = IMChannelConfig{Type: "qq", Enabled: true, AppID: "102000001", AppSecret: "sec-2"}
		}},
		{"app_id whitespace", func(c *GatewayConfig) {
			x := c.Channels["qq-main"]
			x.AppID = "102 001"
			c.Channels["qq-main"] = x
		}},
		{"enabled missing app_id", func(c *GatewayConfig) {
			x := c.Channels["qq-main"]
			x.AppID = ""
			c.Channels["qq-main"] = x
		}},
		{"enabled missing app_secret", func(c *GatewayConfig) {
			x := c.Channels["qq-main"]
			x.AppSecret = ""
			c.Channels["qq-main"] = x
		}},
		{"binding invalid agent id", func(c *GatewayConfig) {
			c.IMBindings["../escape"] = "qq-main"
		}},
		{"binding empty channel", func(c *GatewayConfig) {
			c.IMBindings["ops"] = ""
		}},
		{"binding unknown channel", func(c *GatewayConfig) {
			c.IMBindings["ops"] = "missing"
		}},
		{"two agents share same channel", func(c *GatewayConfig) {
			c.IMBindings["ops"] = "qq-main"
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

	// saveModelPreset 必须完整保留 channels 与 im_bindings 段
	store := NewConfigStore(StoreOptions{ConfigPath: path, ConfigDir: dir})
	if _, err := store.saveModelPreset("default", map[string]string{
		"model":   "gpt-4.1",
		"baseurl": "https://api.openai.com/v1",
		"apikey":  "sk-test",
		"apitype": "openai",
	}, presetSaveUpdate); err != nil {
		t.Fatalf("saveModelPreset: %v", err)
	}
	reloaded, err := LoadGatewayConfigRaw(path)
	if err != nil {
		t.Fatalf("reload raw: %v", err)
	}
	if len(reloaded.Channels) != 2 || reloaded.IMBindings["main"] != "qq-main" {
		t.Fatalf("saveModelPreset changed channels/im_bindings: %+v %+v", reloaded.Channels, reloaded.IMBindings)
	}
	if got := reloaded.Channels["qq-main"]; got.AppID != "102000001" || !reflect.DeepEqual(got.AllowUsers, []string{"user-a", "user-b"}) {
		t.Fatalf("saveModelPreset dropped channels[qq-main]: %+v", got)
	}
}

func multiAgentIMTestConfig() *GatewayConfig {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: DefaultModelPreset}
	return cfg
}

func TestGatewayIMChannelConfigCRUD(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	cfg.Observability = config.Observability{Service: "langfuse", Host: "http://lf.local", Enabled: false}
	store, cfgPath := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			if agentID == "main" {
				return mainEng
			}
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if _, err := gw.ensureAgent(t.Context(), "main"); err != nil {
		t.Fatalf("ensureAgent main: %v", err)
	}

	// 1. IMTypes 含 qq 与 telegram；初始渠道池为空。
	if types := gw.IMTypes(); len(types) != 2 || types[0].Type != api.IMPlatformQQ || types[1].Type != api.IMPlatformTelegram {
		t.Fatalf("IMTypes() = %+v", types)
	}
	if list := gw.IMChannels("main"); len(list) != 0 {
		t.Fatalf("initial IMChannels = %+v, want empty", list)
	}
	if _, ok := gw.IMChannelFields("missing"); ok {
		t.Fatal("missing channel must return ok=false")
	}

	// 2. 非法字段校验失败不落盘（含 QQ 与 Telegram）。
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
		if err := gw.SaveIMChannel("main", "", bad, true); err == nil {
			t.Fatalf("expected error for invalid IM fields %+v", bad)
		}
	}

	// 3. 新增渠道（空名自动生成 qq-<app_id>），解析 allow_users 并自动绑定 main，不重启运行中引擎。
	if err := gw.SaveIMChannel("main", "", map[string]string{
		"type":        "qq",
		"enabled":     "true",
		"app_id":      "102000001",
		"app_secret":  "${QQBOT_APP_SECRET}",
		"allow_users": "u1, u2，u1;u3\nu4",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(auto): %v", err)
	}
	if mainEng.shutdowns != 0 {
		t.Fatalf("SaveIMChannel must not shutdown running TUI engine, got %d", mainEng.shutdowns)
	}
	list := gw.IMChannels("main")
	if len(list) != 1 || list[0].Name != "qq-102000001" || !list[0].Current || list[0].BoundAgent != "main" || list[0].AllowUsersCount != 4 || list[0].AllowAll {
		t.Fatalf("IMChannels(main) after auto add = %+v", list)
	}
	if n := gw.Notice(api.SessionKey{}); n.Code != api.NoticeCodeIMAdded || n.Params["name"] != "qq-102000001" {
		t.Fatalf("notice after add = %+v", n)
	}

	// 4. 显式别名新增第二个渠道并自动绑定 ops；重复名与重复 app_id 均被拒绝。
	if err := gw.SaveIMChannel("ops", "qq-102000001", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000002", "app_secret": "s2",
	}, true); err == nil {
		t.Fatal("duplicate channel name must fail")
	}
	if err := gw.SaveIMChannel("ops", "ops-qq", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000001", "app_secret": "s2",
	}, true); err == nil || !strings.Contains(err.Error(), "qq-102000001") {
		t.Fatalf("duplicate app_id error = %v", err)
	}
	if err := gw.SaveIMChannel("ops", "ops-qq", map[string]string{
		"type": "qq", "enabled": "false", "app_id": "102000002", "app_secret": "s2", "allow_users": "*",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(ops-qq): %v", err)
	}

	// 5. 编辑渠道保留绑定与兄弟段；占用校验阻止 main 抢绑 ops-qq。
	if err := gw.SaveIMChannel("main", "qq-102000001", map[string]string{
		"type": "qq", "enabled": "true", "app_id": "102000003", "app_secret": "s1-v2", "allow_users": "u9",
	}, false); err != nil {
		t.Fatalf("SaveIMChannel(edit): %v", err)
	}
	if n := gw.Notice(api.SessionKey{}); n.Code != api.NoticeCodeIMUpdated || n.Params["name"] != "qq-102000001" {
		t.Fatalf("notice after edit = %+v", n)
	}
	if err := gw.BindIMChannel("main", "ops-qq"); err == nil || !strings.Contains(err.Error(), "ops") {
		t.Fatalf("binding occupied channel must fail, got %v", err)
	}
	if err := gw.BindIMChannel("main", "unknown-ch"); err == nil {
		t.Fatal("binding unknown channel must fail")
	}

	// 6. 已绑定渠道不可删除；解绑后可切换到空闲渠道并删除原渠道；全部清空后 JSON 省略 channels 与 im_bindings。
	if err := gw.DeleteIMChannel("qq-102000001"); err == nil || !strings.Contains(err.Error(), "unbind") {
		t.Fatalf("deleting bound channel must fail, got %v", err)
	}
	if err := gw.UnbindIMChannel("ops"); err != nil {
		t.Fatalf("UnbindIMChannel(ops): %v", err)
	}
	if err := gw.BindIMChannel("main", "ops-qq"); err != nil {
		t.Fatalf("BindIMChannel(main -> ops-qq): %v", err)
	}
	if err := gw.DeleteIMChannel("qq-102000001"); err != nil {
		t.Fatalf("DeleteIMChannel(qq-102000001): %v", err)
	}
	if err := gw.UnbindIMChannel("main"); err != nil {
		t.Fatalf("UnbindIMChannel(main): %v", err)
	}
	if err := gw.UnbindIMChannel("main"); err != nil {
		t.Fatalf("idempotent UnbindIMChannel(main): %v", err)
	}
	if err := gw.DeleteIMChannel("ops-qq"); err != nil {
		t.Fatalf("DeleteIMChannel(ops-qq): %v", err)
	}

	raw, err := LoadGatewayConfigRaw(cfgPath)
	if err != nil {
		t.Fatalf("LoadGatewayConfigRaw: %v", err)
	}
	if raw.Observability.Host != "http://lf.local" || len(raw.Models) != len(cfg.Models) {
		t.Fatalf("sibling config sections mutated: obs=%+v models=%d", raw.Observability, len(raw.Models))
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"channels"`) || strings.Contains(string(data), `"im_bindings"`) {
		t.Fatalf("empty channels/im_bindings must be omitted from JSON:\n%s", string(data))
	}
	if mainEng.shutdowns != 0 {
		t.Fatalf("IM operations must not shutdown running TUI engine, got %d", mainEng.shutdowns)
	}
}

func TestTelegramIMChannelConfigAndCRUD(t *testing.T) {
	t.Setenv("TEST_TG_ENV_TOKEN", "777888999:env-secret-value")

	// RuntimeID / DisplayAccount（明文、${ENV_VAR} 已设置、${ENV_VAR} 未设置）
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

	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	gw := New(Options{
		Store: store,
		EngineFactory: func(_ string, _ EngineOptions) Engine {
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// 空名新增 Telegram 渠道自动命名 tg-<bot_id>，支持 proxy 且不暴露 secret。
	if err := gw.SaveIMChannel("main", "", map[string]string{
		api.IMFieldType:       api.IMPlatformTelegram,
		api.IMFieldEnabled:    "true",
		api.IMFieldBotToken:   "${TEST_TG_ENV_TOKEN}",
		api.IMFieldProxy:      "socks5h://127.0.0.1:1080",
		api.IMFieldAllowUsers: "42, 43",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(tg auto): %v", err)
	}
	list := gw.IMChannels("main")
	if len(list) != 1 || list[0].Name != "tg-777888999" || list[0].Type != api.IMPlatformTelegram || list[0].Account != "777888999" || !list[0].Current {
		t.Fatalf("unexpected IMChannels after TG add: %+v", list)
	}
	fields, ok := gw.IMChannelFields("tg-777888999")
	if !ok || fields[api.IMFieldBotToken] != "${TEST_TG_ENV_TOKEN}" || fields[api.IMFieldProxy] != "socks5h://127.0.0.1:1080" {
		t.Fatalf("unexpected TG IMChannelFields: (%+v, %v)", fields, ok)
	}

	// 重复 bot_token（同 bot_id）应被拒绝。
	if err := gw.SaveIMChannel("ops", "tg-dup", map[string]string{
		api.IMFieldType:     api.IMPlatformTelegram,
		api.IMFieldEnabled:  "true",
		api.IMFieldBotToken: "777888999:another-secret",
	}, true); err == nil || !strings.Contains(err.Error(), "tg-777888999") {
		t.Fatalf("duplicate telegram bot_token err = %v", err)
	}
}
