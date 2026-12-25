package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"HyperBot/service/engine/config"
	"HyperBot/service/layout"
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
	path := filepath.Join(dir, layout.GatewayConfigFile)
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
	if err := writeMCPFileAtomic(dir, map[string]config.MCPServer{
		"srv": {Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:8080/mcp"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(dir, "main", AgentConfig{
		Name:  "HyperBot",
		Model: "default",
		MCPs:  []string{"srv"},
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
	cfgDir := layout.DefaultHome(dir).Dir()
	opsDir := filepath.Join(cfgDir, layout.AgentsFolder, "ops")
	if err := os.MkdirAll(opsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opsDir, layout.SoulFile), []byte("Ops persona."), 0o600); err != nil {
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
		ConfigPath: filepath.Join(cfgDir, layout.GatewayConfigFile),
		HomeDir:    cfgDir,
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
	if mainCfg.WorkDir != "/default/ws" || mainCfg.DataDir != filepath.Join(cfgDir, layout.AgentsFolder, "main") ||
		mainCfg.AgentID != "main" {
		t.Fatalf("unexpected main resolved config: %+v", mainCfg)
	}
	wantMainSkills := []string{
		filepath.Join(cfgDir, layout.AgentsFolder, "main", layout.SkillsFolder),
		filepath.Join(cfgDir, layout.SkillsFolder),
	}
	if !reflect.DeepEqual(mainCfg.SkillDirs, wantMainSkills) {
		t.Fatalf("main SkillDirs = %v, want private-then-global %v", mainCfg.SkillDirs, wantMainSkills)
	}

	opsCfg, err := gwCfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("ResolveAgentConfig(ops): %v", err)
	}
	if opsCfg.AgentName != "ops" || opsCfg.WorkDir != "/default/ws" ||
		opsCfg.Model.Model != "claude-sonnet-4-6" || !opsCfg.Model.Vision || opsCfg.Model.MaxTokens != config.DefaultMaxTokens {
		t.Fatalf("unexpected ops resolved config: %+v", opsCfg)
	}
	if !strings.Contains(opsCfg.AgentPrompt, "Ops persona.") {
		t.Fatalf("ops AgentPrompt = %q, want SOUL.md content", opsCfg.AgentPrompt)
	}
}

func TestConfigStoreSaveModelFieldsAndReload(t *testing.T) {
	dir := t.TempDir()
	cfgDir := layout.DefaultHome(dir).Dir()
	cfgPath := filepath.Join(cfgDir, layout.GatewayConfigFile)
	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		HomeDir:    cfgDir,
		WorkDir:    filepath.Join(dir, "ws"),
		OutputDir:  filepath.Join(dir, "out"),
	})

	if res, err := store.LoadOrInit(); err != nil || res.Config == nil || HasValidModels(res.Config) || len(res.Config.Models) != 0 {
		t.Fatalf("LoadOrInit(missing) = (%+v, %v), want empty ready cfg", res, err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("LoadOrInit(missing) must not touch disk, stat err = %v", err)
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
	if _, err := os.Stat(layout.NewHome(cfgDir).Agent(testAgentID).Config()); err != nil {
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
	if err := writeMCPFileAtomic(cfgDir, map[string]config.MCPServer{
		"docs": {Enabled: true, Type: config.MCPTypeSSE, Endpoint: "http://127.0.0.1:8080/sse"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeAgentManifestAtomic(cfgDir, "main", AgentConfig{
		Name:  "HyperBot",
		Model: DefaultModelPreset,
		MCPs:  []string{"docs"},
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
		len(afterPatch.Agents["main"].MCPs) != 1 || len(afterPatch.MCPs) != 1 {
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
	cfg.MCPs = map[string]config.MCPServer{
		"docs": {
			Enabled:  true,
			Type:     config.MCPTypeStreamableHTTP,
			Endpoint: "http://127.0.0.1/mcp",
		},
		"fetch": {
			Enabled: true,
			Type:    config.MCPTypeStdin,
			Command: "uvx",
			Args:    []string{"mcp-server-fetch"},
		},
	}
	ag := cfg.Agents[testAgentID]
	ag.MCPs = []string{" docs ", "fetch", "docs", ""}
	cfg.Agents[testAgentID] = ag
	cfg.Normalize()
	if got := cfg.Agents[testAgentID].MCPs; len(got) != 2 || got[0] != "docs" || got[1] != "fetch" {
		t.Fatalf("NormalizeAgentConfig must trim, drop empties, and deduplicate mcps, got %v", got)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if _, err := cfg.ResolveAgentConfig(testAgentID, StoreOptions{WorkDir: "/ws"}); err != nil {
		t.Fatalf("ResolveAgentConfig: %v", err)
	}
	if resolved := cfg.ResolveAgentMCPs(testAgentID); len(resolved) != 2 || resolved[0].ID != "docs" || resolved[1].ID != "fetch" {
		t.Fatalf("ResolveAgentMCPs = %+v, want [docs fetch]", resolved)
	}

	// mcp.json 校验：非法 ID、缺 endpoint/command、非法 type、负 timeout、Agent 引用未知 ID 均须报错
	for _, tc := range []struct {
		name string
		edit func(*GatewayConfig)
	}{
		{"invalid mcp id", func(c *GatewayConfig) {
			c.MCPs["bad id!"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1/mcp"}
		}},
		{"whitespace mcp id", func(c *GatewayConfig) {
			c.MCPs[" docs "] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1/mcp"}
		}},
		{"empty http endpoint", func(c *GatewayConfig) {
			c.MCPs["h1"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP}
		}},
		{"empty stdin command", func(c *GatewayConfig) {
			c.MCPs["s1"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStdin}
		}},
		{"unsupported type", func(c *GatewayConfig) {
			c.MCPs["g1"] = config.MCPServer{Enabled: true, Type: "grpc", Endpoint: "http://127.0.0.1/mcp"}
		}},
		{"negative timeout", func(c *GatewayConfig) {
			c.MCPs["t1"] = config.MCPServer{Enabled: true, Type: config.MCPTypeSSE, Endpoint: "http://127.0.0.1/sse", Timeout: -1}
		}},
		{"agent unknown mcp id", func(c *GatewayConfig) {
			a := c.Agents[testAgentID]
			a.MCPs = []string{"missing-mcp"}
			c.Agents[testAgentID] = a
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := cfg.Clone()
			tc.edit(bad)
			bad.Normalize()
			if err := bad.Validate(); err == nil {
				t.Fatalf("expected MCP validation error for %s", tc.name)
			}
		})
	}
}

func TestConfigStoreLoadOrInitScenarios(t *testing.T) {
	newStore := func(t *testing.T) (*ConfigStore, string, string) {
		t.Helper()
		dir := t.TempDir()
		homeDir := layout.DefaultHome(dir).Dir()
		cfgPath := filepath.Join(homeDir, layout.GatewayConfigFile)
		return NewConfigStore(StoreOptions{
			ConfigPath: cfgPath,
			HomeDir:    homeDir,
			WorkDir:    filepath.Join(dir, "ws"),
			OutputDir:  filepath.Join(dir, "out"),
		}), homeDir, cfgPath
	}

	// 1. 缺失 gateway.json：NeedsConfig=true 且不触盘建文件
	t.Run("missing_file", func(t *testing.T) {
		store, _, cfgPath := newStore(t)
		res, err := store.LoadOrInit()
		if err != nil || res.Config == nil || HasValidModels(res.Config) || len(res.Config.Models) != 0 {
			t.Fatalf("LoadOrInit(missing) = (%+v, %v)", res, err)
		}
		if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
			t.Fatalf("missing gateway.json must not be created, stat err=%v", statErr)
		}
	})

	// 2. 部分填写（如占位 apikey）：HasValidModels=false，不自动生成 main，且 ModelPresetFields 可预填已有字段（apikey 置空）
	t.Run("partial_model_prefill", func(t *testing.T) {
		store, homeDir, cfgPath := newStore(t)
		partial := DefaultGatewayConfig()
		m := partial.Models[DefaultModelPreset]
		m.Model = "my-partial-model"
		m.BaseURL = "https://partial.example/v1"
		partial.Models[DefaultModelPreset] = m
		raw, _ := json.MarshalIndent(partial, "", "  ")
		if err := os.MkdirAll(homeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := store.LoadOrInit()
		if err != nil || res.Config == nil || HasValidModels(res.Config) || len(res.Config.Agents) != 0 {
			t.Fatalf("LoadOrInit(partial) = (%+v, %v)", res, err)
		}
		fields, ok := store.ModelPresetFields(DefaultModelPreset)
		if !ok || fields["model"] != "my-partial-model" || fields["baseurl"] != "https://partial.example/v1" || fields["apikey"] != "" {
			t.Fatalf("ModelPresetFields did not prefill partial draft: (%+v, %v)", fields, ok)
		}
	})

	// 3. 模型完整但无任何 agent.json：自动创建默认 agents/main/agent.json 指向有效预设
	t.Run("valid_without_agents_creates_default_main", func(t *testing.T) {
		store, homeDir, cfgPath := newStore(t)
		cfg := DefaultGatewayConfig()
		m := cfg.Models[DefaultModelPreset]
		m.APIKey = "sk-boot"
		cfg.Models[DefaultModelPreset] = m
		raw, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.MkdirAll(homeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := store.LoadOrInit()
		if err != nil || res.Config == nil || !HasValidModels(res.Config) {
			t.Fatalf("LoadOrInit(empty-agents) = (%+v, %v)", res, err)
		}
		mainAg, ok := res.Config.Agents[DefaultAgentID]
		if !ok || mainAg.Name != DefaultAgentName || mainAg.Model != DefaultModelPreset {
			t.Fatalf("expected auto-created main agent, got %+v", res.Config.Agents)
		}
		if _, err := os.Stat(layout.NewHome(homeDir).Agent(DefaultAgentID).Config()); err != nil {
			t.Fatalf("agents/main/agent.json must be auto-created on disk, stat err=%v", err)
		}
	})

	// 4. 已有合法 agent 且含损坏兄弟目录：返回合法 Agent 与被忽略目录告警，不额外生成 main
	t.Run("valid_with_existing_agents_and_warning", func(t *testing.T) {
		store, homeDir, cfgPath := newStore(t)
		cfg := DefaultGatewayConfig()
		m := cfg.Models[DefaultModelPreset]
		m.APIKey = "sk-boot"
		cfg.Models[DefaultModelPreset] = m
		raw, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.MkdirAll(homeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeAgentManifestAtomic(homeDir, "ops", AgentConfig{Name: "Ops", Model: DefaultModelPreset}); err != nil {
			t.Fatal(err)
		}
		badDir := layout.NewHome(homeDir).Agent("badjson").Dir()
		if err := os.MkdirAll(badDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badDir, layout.AgentConfigFile), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := store.LoadOrInit()
		if err != nil || res.Config == nil || !HasValidModels(res.Config) {
			t.Fatalf("LoadOrInit(existing) = (%+v, %v)", res, err)
		}
		if _, ok := res.Config.Agents["ops"]; !ok || len(res.Config.Agents) != 1 {
			t.Fatalf("expected only ops agent (no auto main), got %+v", res.Config.Agents)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "badjson") {
			t.Fatalf("Warnings = %v, want badjson warning", res.Warnings)
		}
	})
}
