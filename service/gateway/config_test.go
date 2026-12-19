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

	if res, err := store.Bootstrap(); err != nil || !res.NeedsConfig || res.Config != nil {
		t.Fatalf("Bootstrap(missing) = (%+v, %v), want NeedsConfig=true nil cfg", res, err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("Bootstrap(missing) must not touch disk, stat err = %v", err)
	}

	// ModelFields 回退模板但不触盘
	defaults := store.ModelFields("")
	if defaults["model"] == "" || defaults["contextwindow"] != "1000000" {
		t.Fatalf("unexpected default ModelFields: %+v", defaults)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("ModelFields must not touch disk, stat err = %v", err)
	}

	// 校验失败不写盘
	if _, err := store.saveModelPreset(DefaultModelPreset, map[string]string{"model": ""}, presetSaveUpsert); err == nil {
		t.Fatal("invalid saveModelPreset must fail")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("failed saveModelPreset must not create file, stat err = %v", err)
	}

	// 首次保存从模板新建 gateway.json，不自动生成 agents/main/agent.json，且 gateway.json 不落 agents 与 user 段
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
	if _, err := os.Stat(agentManifestPath(cfgDir, testAgentID)); !os.IsNotExist(err) {
		t.Fatalf("agents/main/agent.json must NOT be auto-created by saveModelPreset, stat err=%v", err)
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
		if err != nil || !res.NeedsConfig || res.Config != nil {
			t.Fatalf("Bootstrap(missing) = (%+v, %v)", res, err)
		}
		if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
			t.Fatalf("missing gateway.json must not be created, stat err=%v", statErr)
		}
	})

	// 2. 部分填写（如占位 apikey）：NeedsConfig=true 且缓存草稿供 ModelFields 预填
	t.Run("partial_model_cached", func(t *testing.T) {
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
		if err != nil || !res.NeedsConfig {
			t.Fatalf("Bootstrap(partial) = (%+v, %v)", res, err)
		}
		fields := store.ModelFields("")
		if fields["model"] != "my-partial-model" || fields["baseurl"] != "https://partial.example/v1" {
			t.Fatalf("ModelFields did not prefill cached partial draft: %+v", fields)
		}
	})

	// 3. 模型完整但无 agents/：不自动生成 main 包，返回空 Agents 供客户端引导创建
	t.Run("valid_without_agents_stays_empty", func(t *testing.T) {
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
		if err != nil || res.NeedsConfig || res.Config == nil {
			t.Fatalf("Bootstrap(empty-agents) = (%+v, %v)", res, err)
		}
		if len(res.Config.Agents) != 0 {
			t.Fatalf("expected empty agents, got %+v", res.Config)
		}
		if _, err := os.Stat(agentManifestPath(cfgDir, testAgentID)); !os.IsNotExist(err) {
			t.Fatalf("agents/main/agent.json must NOT be auto-created on disk, stat err=%v", err)
		}
	})

	// 4. 已有合法 agent 且含损坏兄弟目录：返回合法 Agent 与被忽略目录告警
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
		if err != nil || res.NeedsConfig || res.Config == nil {
			t.Fatalf("Bootstrap(existing) = (%+v, %v)", res, err)
		}
		if _, ok := res.Config.Agents["ops"]; !ok {
			t.Fatalf("expected ops agent, got %+v", res.Config)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "badjson") {
			t.Fatalf("Warnings = %v, want badjson warning", res.Warnings)
		}
	})
}

func TestChannelsQQConfigAndResolveSecret(t *testing.T) {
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
    "qq": [
      {
        "enabled": true,
        "app_id": " 102000001 ",
        "app_secret": " ${TEST_QQ_SECRET} ",
        "agent": " main ",
        "allow_users": [" user-a ", "", "  ", "user-b"]
      },
      {
        "enabled": false
      }
    ]
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := loadDiskConfig(path)
	if err != nil {
		t.Fatalf("loadDiskConfig: %v", err)
	}
	if len(cfg.Channels.QQ) != 2 {
		t.Fatalf("channels.qq len = %d, want 2", len(cfg.Channels.QQ))
	}
	ch := cfg.Channels.QQ[0]
	if ch.AppID != "102000001" || ch.AppSecret != "${TEST_QQ_SECRET}" || ch.Agent != "main" {
		t.Fatalf("unexpected normalized channel = %+v", ch)
	}
	if !reflect.DeepEqual(ch.AllowUsers, []string{"user-a", "user-b"}) {
		t.Fatalf("normalized AllowUsers = %v", ch.AllowUsers)
	}

	// Clone 必须深拷贝 AllowUsers
	cloned := cfg.Clone()
	cloned.Channels.QQ[0].AllowUsers[0] = "mutated"
	if cfg.Channels.QQ[0].AllowUsers[0] != "user-a" {
		t.Fatal("Clone must deep-copy channels.qq AllowUsers")
	}

	// 校验非法场景
	badCases := []struct {
		name string
		edit func(*GatewayConfig)
	}{
		{"duplicate app_id", func(c *GatewayConfig) {
			c.Channels.QQ = append(c.Channels.QQ, QQChannelConfig{
				Enabled:   true,
				AppID:     "102000001",
				AppSecret: "sec-2",
				Agent:     "main",
			})
		}},
		{"duplicate agent binding", func(c *GatewayConfig) {
			c.Channels.QQ = append(c.Channels.QQ, QQChannelConfig{
				Enabled:   true,
				AppID:     "102000002",
				AppSecret: "sec-2",
				Agent:     "main",
			})
		}},
		{"enabled missing app_id", func(c *GatewayConfig) {
			c.Channels.QQ[0].AppID = ""
		}},
		{"enabled missing app_secret", func(c *GatewayConfig) {
			c.Channels.QQ[0].AppSecret = ""
		}},
		{"enabled missing agent", func(c *GatewayConfig) {
			c.Channels.QQ[0].Agent = ""
		}},
		{"enabled invalid agent id", func(c *GatewayConfig) {
			c.Channels.QQ[0].Agent = "../escape"
		}},
		{"disabled invalid agent id", func(c *GatewayConfig) {
			c.Channels.QQ[1].Agent = "BadAgent"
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

	// saveModelPreset 必须完整保留 channels 段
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
	if len(reloaded.Channels.QQ) != 2 {
		t.Fatalf("saveModelPreset changed channels.qq len: %+v", reloaded.Channels.QQ)
	}
	if got := reloaded.Channels.QQ[0]; got.AppID != "102000001" || !reflect.DeepEqual(got.AllowUsers, []string{"user-a", "user-b"}) {
		t.Fatalf("saveModelPreset dropped channels.qq: %+v", got)
	}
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

	// 1. 初始未配置：IMChannels 返回脱敏未绑定摘要，IMChannelFields 返回默认字段。
	list := gw.IMChannels("main")
	if len(list) != 1 || list[0].Platform != "qq" || list[0].Configured {
		t.Fatalf("initial IMChannels(main) = %+v", list)
	}
	fields, ok := gw.IMChannelFields("main", "qq")
	if !ok || fields["enabled"] != "true" || fields["app_id"] != "" {
		t.Fatalf("initial IMChannelFields(main, qq) = (%+v, %v)", fields, ok)
	}
	if _, ok := gw.IMChannelFields("main", "unknown"); ok {
		t.Fatal("unsupported IM platform must return ok=false")
	}

	// 2. 非法字段校验失败不落盘、不破坏运行中引擎。
	for _, bad := range []map[string]string{
		{"enabled": "true", "app_id": "", "app_secret": "sec"},
		{"enabled": "true", "app_id": "bad id", "app_secret": "sec"},
		{"enabled": "true", "app_id": "102000001", "app_secret": ""},
		{"enabled": "maybe", "app_id": "102000001", "app_secret": "sec"},
	} {
		if err := gw.SaveIMChannel("main", "qq", bad); err == nil {
			t.Fatalf("expected error for invalid IM fields %+v", bad)
		}
	}

	// 3. 保存 main 的 QQ 渠道：解析逗号/中文逗号/分号/空白并去重，不重启运行中引擎。
	if err := gw.SaveIMChannel("main", "qq", map[string]string{
		"enabled":     "true",
		"app_id":      "102000001",
		"app_secret":  "${QQBOT_APP_SECRET}",
		"allow_users": "u1, u2，u1;u3\nu4",
	}); err != nil {
		t.Fatalf("SaveIMChannel(main): %v", err)
	}
	if mainEng.shutdowns != 0 {
		t.Fatalf("SaveIMChannel must not shutdown running TUI engine, got %d", mainEng.shutdowns)
	}
	list = gw.IMChannels("main")
	if len(list) != 1 || !list[0].Configured || !list[0].Enabled || list[0].Account != "102000001" || list[0].AllowUsersCount != 4 || list[0].AllowAll {
		t.Fatalf("IMChannels(main) after save = %+v", list)
	}
	if n := gw.Notice(api.SessionKey{}); n.Code != "im_saved" || n.Params["agent"] != "main" || n.Params["enabled"] != "true" {
		t.Fatalf("notice after SaveIMChannel = %+v", n)
	}

	// 4. 跨 Agent 重复 app_id 拒绝；ops 绑定独立 app_id 成功。
	if err := gw.SaveIMChannel("ops", "qq", map[string]string{
		"enabled":    "true",
		"app_id":     "102000001",
		"app_secret": "sec-ops",
	}); err == nil || !strings.Contains(err.Error(), "main") {
		t.Fatalf("expected duplicate app_id error mentioning main, got %v", err)
	}
	if err := gw.SaveIMChannel("ops", "qq", map[string]string{
		"enabled":     "false",
		"app_id":      "102000002",
		"app_secret":  "sec-ops",
		"allow_users": "*",
	}); err != nil {
		t.Fatalf("SaveIMChannel(ops): %v", err)
	}
	opsList := gw.IMChannels("ops")
	if len(opsList) != 1 || !opsList[0].Configured || opsList[0].Enabled || !opsList[0].AllowAll || opsList[0].AllowUsersCount != 0 {
		t.Fatalf("IMChannels(ops) = %+v", opsList)
	}

	// 5. 原地更新 main 不产生重复条目，且完整保留 models / observability / ops 渠道。
	if err := gw.SaveIMChannel("main", "qq", map[string]string{
		"enabled":     "true",
		"app_id":      "102000003",
		"app_secret":  "sec-main-v2",
		"allow_users": "u9",
	}); err != nil {
		t.Fatalf("SaveIMChannel(main update): %v", err)
	}
	raw, err := LoadGatewayConfigRaw(cfgPath)
	if err != nil {
		t.Fatalf("LoadGatewayConfigRaw: %v", err)
	}
	if raw.Observability.Host != "http://lf.local" || len(raw.Models) != len(cfg.Models) {
		t.Fatalf("SaveIMChannel dropped sibling config sections: obs=%+v models=%d", raw.Observability, len(raw.Models))
	}
	if len(raw.Channels.QQ) != 2 || raw.Channels.QQ[0].Agent != "main" || raw.Channels.QQ[0].AppID != "102000003" || !reflect.DeepEqual(raw.Channels.QQ[0].AllowUsers, []string{"u9"}) || raw.Channels.QQ[1].Agent != "ops" {
		t.Fatalf("unexpected channels.qq after update: %+v", raw.Channels.QQ)
	}

	// 6. 解绑 main（含幂等重复调用）和 ops，空列表时 JSON 省略 channels.qq。
	if err := gw.RemoveIMChannel("main"); err != nil {
		t.Fatalf("RemoveIMChannel(main): %v", err)
	}
	if n := gw.Notice(api.SessionKey{}); n.Code != "im_removed" || n.Params["agent"] != "main" {
		t.Fatalf("notice after RemoveIMChannel = %+v", n)
	}
	if err := gw.RemoveIMChannel("main"); err != nil {
		t.Fatalf("idempotent RemoveIMChannel(main): %v", err)
	}
	if err := gw.RemoveIMChannel("ops"); err != nil {
		t.Fatalf("RemoveIMChannel(ops): %v", err)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"qq"`) {
		t.Fatalf("empty channels.qq must be omitted from JSON:\n%s", string(data))
	}
	if mainEng.shutdowns != 0 {
		t.Fatalf("RemoveIMChannel must not shutdown running TUI engine, got %d", mainEng.shutdowns)
	}
}
