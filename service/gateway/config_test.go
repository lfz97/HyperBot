package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"HyperBot/service/engine/config"
)

func TestDefaultGatewayConfigValidates(t *testing.T) {
	cfg := DefaultGatewayConfig("uid-default")
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultGatewayConfig Validate: %v", err)
	}
	if cfg.Agents.Default != DefaultAgentID {
		t.Fatalf("default agent = %q, want %q", cfg.Agents.Default, DefaultAgentID)
	}
	m := cfg.Models[DefaultModelPreset]
	if m.MaxTokens != config.DefaultMaxTokens || m.MaxViewImagesLimit() != config.DefaultMaxViewImages {
		t.Fatalf("unexpected model defaults: %+v", m)
	}
}

func TestLoadGatewayConfigMultiAgentAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DefaultConfigFile)
	raw := `{
  "user": {"userid": "  uid-gw  "},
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
  },
  "agents": {
    "default": "main",
    "items": {
      "main": {
        "name": "HyperBot",
        "model": "default",
        "http_mcp": [{"enabled": true, "name": "srv", "type": "streamable_http", "endpoint": "http://127.0.0.1:8080/mcp"}]
      },
      "ops": {
        "name": "OpsBot",
        "model": "claude",
        "workspace": "/tmp/ops-ws",
        "prompt": "Operate safely."
      }
    }
  },
  "channels": {"dingtalk": {"enabled": true}},
  "bindings": [
    {"channel": "dingtalk", "chat_id": "ops-room", "agent": "ops"},
    {"default": true, "agent": "main"}
  ]
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadGatewayConfig(path)
	if err != nil {
		t.Fatalf("LoadGatewayConfig: %v", err)
	}
	if cfg.User.UserID != "uid-gw" {
		t.Fatalf("UserID = %q, want uid-gw", cfg.User.UserID)
	}
	if got := cfg.Models["default"]; got.Model != "deepseek-reasoner" || got.APIType != config.APITypeOpenAI || got.MaxViewImagesLimit() != 0 {
		t.Fatalf("normalized default model = %+v", got)
	}
	if got := cfg.Models["claude"]; got.AuthHeader != "Authorization" || !got.Vision || got.MaxTokens != config.DefaultMaxTokens {
		t.Fatalf("normalized claude model = %+v", got)
	}
	if len(cfg.Agents.Items) != 2 {
		t.Fatalf("agents count = %d, want 2", len(cfg.Agents.Items))
	}

	cases := []struct {
		name string
		edit func(*GatewayConfig)
	}{
		{"missing default agent", func(c *GatewayConfig) { c.Agents.Default = "" }},
		{"unknown default agent", func(c *GatewayConfig) { c.Agents.Default = "missing" }},
		{"unknown model preset", func(c *GatewayConfig) {
			ag := c.Agents.Items["ops"]
			ag.Model = "missing-model"
			c.Agents.Items["ops"] = ag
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
		{"binding unknown agent", func(c *GatewayConfig) {
			c.Bindings = append(c.Bindings, BindingConfig{Channel: "slack", Agent: "ghost"})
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

func TestResolveAgentConfigHandlesPresetsOverridesPromptFileAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".hyperbot")
	if err := os.MkdirAll(filepath.Join(cfgDir, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "prompts", "ops.md"), []byte("From prompt file."), 0o600); err != nil {
		t.Fatal(err)
	}

	gwCfg := DefaultGatewayConfig("uid-1")
	gwCfg.Agents.Items["ops"] = AgentConfig{
		Model: "default",
		ModelOverride: &config.Model{
			Model:         "claude-sonnet-4-6",
			BaseURL:       "https://api.anthropic.com",
			APIKey:        "sk-override",
			APIType:       config.APITypeAnthropic,
			ContextWindow: 200000,
			Vision:        true,
		},
		Prompt:     "Inline instruction.",
		PromptFile: filepath.Join("prompts", "ops.md"),
	}
	gwCfg.Normalize()

	opts := StoreOptions{
		ConfigPath: filepath.Join(cfgDir, DefaultConfigFile),
		ConfigDir:  cfgDir,
		WorkDir:    "/default/ws",
		OutputDir:  filepath.Join(dir, "output"),
		LogFile:    DefaultLogFile,
	}

	mainCfg, err := gwCfg.ResolveAgentConfig("main", opts)
	if err != nil {
		t.Fatalf("ResolveAgentConfig(main): %v", err)
	}
	if mainCfg.Workspace != "/default/ws" || mainCfg.DataDir != filepath.Join(cfgDir, "agents", "main") ||
		!mainCfg.IncludeBuiltinGuide || mainCfg.AgentID != "main" {
		t.Fatalf("unexpected main resolved config: %+v", mainCfg)
	}
	wantMainSkills := []string{
		filepath.Join(cfgDir, "agents", "main", DefaultSkillsFolder),
		filepath.Join(cfgDir, DefaultSkillsFolder),
	}
	if !reflect.DeepEqual(mainCfg.SkillDirs, wantMainSkills) {
		t.Fatalf("main SkillDirs = %v, want private-then-global %v", mainCfg.SkillDirs, wantMainSkills)
	}

	opsCfg, err := gwCfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("ResolveAgentConfig(ops): %v", err)
	}
	if opsCfg.AgentName != "ops" || opsCfg.Model.Model != "claude-sonnet-4-6" || !opsCfg.Model.Vision || opsCfg.Model.MaxTokens != config.DefaultMaxTokens {
		t.Fatalf("unexpected ops model override: %+v", opsCfg.Model)
	}
	if opsCfg.IncludeBuiltinGuide {
		t.Fatal("non-default agent without admin flag must not enable builtin guide")
	}
	if !strings.Contains(opsCfg.AgentPrompt, "Inline instruction.") || !strings.Contains(opsCfg.AgentPrompt, "From prompt file.") {
		t.Fatalf("ops AgentPrompt = %q, want inline + file content", opsCfg.AgentPrompt)
	}
}

func TestConfigStoreSaveModelFieldsAndReloadIfChanged(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".hyperbot")
	cfgPath := filepath.Join(cfgDir, DefaultConfigFile)
	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		ConfigDir:  cfgDir,
		WorkDir:    filepath.Join(dir, "ws"),
		OutputDir:  filepath.Join(dir, "out"),
	})

	if exists, err := store.Exists(); err != nil || exists {
		t.Fatalf("Exists = (%v, %v), want (false, nil)", exists, err)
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
	if _, err := store.SaveModelFields("main", map[string]string{"model": ""}); err == nil {
		t.Fatal("invalid SaveModelFields must fail")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("failed SaveModelFields must not create file, stat err = %v", err)
	}

	// 首次保存从模板新建并保留高级段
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
	saved, err := store.SaveModelFields("main", firstVals)
	if err != nil {
		t.Fatalf("SaveModelFields(create): %v", err)
	}
	if saved.User.UserID == "" {
		t.Fatal("first SaveModelFields must generate UserID")
	}
	uid := saved.User.UserID

	// 在磁盘上补充第二组 agent、channels、bindings、observability 与 MCP，随后验证局部覆写保留全部其余段
	saved.Observability = config.Observability{Service: "langfuse", Host: "lf:4317", Enabled: true}
	saved.Models["secondary"] = config.Model{Model: "gpt-4o", BaseURL: "https://oai", APIKey: "sk-2", APIType: config.APITypeOpenAI, ContextWindow: 128000}
	agMain := saved.Agents.Items["main"]
	agMain.HttpMcp = []config.HttpMCP{{Enabled: true, Name: "docs", Type: config.SSE, Endpoint: "http://127.0.0.1:8080/sse"}}
	saved.Agents.Items["main"] = agMain
	saved.Agents.Items["ops"] = AgentConfig{Name: "OpsBot", Model: "secondary", Workspace: "/ws/ops"}
	saved.Channels = map[string]any{"slack": map[string]any{"token": "xoxb"}}
	saved.Bindings = []BindingConfig{{Channel: "slack", Agent: "ops"}, {Default: true, Agent: "main"}}
	raw, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 确保文件 mtime 变化可被 ReloadIfChanged 感知
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(cfgPath, future, future)

	reloaded, changed, err := store.ReloadIfChanged()
	if err != nil || !changed || reloaded == nil || len(reloaded.Agents.Items) != 2 {
		t.Fatalf("ReloadIfChanged = (%v, %v, %v)", reloaded, changed, err)
	}
	if _, unchanged, err := store.ReloadIfChanged(); err != nil || unchanged {
		t.Fatalf("second ReloadIfChanged = (%v, %v), want unchanged", unchanged, err)
	}

	// 局部更新 main 模型，不得破坏 userid/auth_header/maxtokens/mcp/observability/ops/channels/bindings
	updatedVals := map[string]string{
		"model":            "deepseek-chat",
		"baseurl":          "https://api.deepseek.com",
		"apikey":           "sk-new",
		"apitype":          "openai",
		"contextwindow":    "64000",
		"reasoning_effort": "",
		"vision":           "false",
	}
	afterPatch, err := store.SaveModelFields("main", updatedVals)
	if err != nil {
		t.Fatalf("SaveModelFields(patch): %v", err)
	}
	if afterPatch.User.UserID != uid || !afterPatch.Observability.Enabled || len(afterPatch.Agents.Items) != 2 ||
		afterPatch.Models["default"].AuthHeader != "Authorization" ||
		len(afterPatch.Agents.Items["main"].HttpMcp) != 1 ||
		afterPatch.Channels["slack"] == nil || len(afterPatch.Bindings) != 2 {
		t.Fatalf("SaveModelFields clobbered preserved sections: %+v", afterPatch)
	}

	// 写入非法 JSON 时 ReloadIfChanged 报错但保留原快照
	if err := os.WriteFile(cfgPath, []byte(`{"models":`), 0o600); err != nil {
		t.Fatal(err)
	}
	future2 := future.Add(2 * time.Second)
	_ = os.Chtimes(cfgPath, future2, future2)

	badReload, badChanged, badErr := store.ReloadIfChanged()
	if badErr == nil || !badChanged || badReload != nil {
		t.Fatalf("invalid ReloadIfChanged = (%v, %v, %v), want error", badReload, badChanged, badErr)
	}
	if snap := store.Snapshot(); snap == nil || snap.Models["default"].Model != "deepseek-chat" {
		t.Fatalf("invalid reload must keep previous valid snapshot, got %+v", snap)
	}
}

func TestCoreModelConfigValidationAndEnsureDefaultAgent(t *testing.T) {
	// DefaultGatewayConfig 使用占位 apikey：结构 Validate 可过，但 CoreModel 尚未配好
	cfg := DefaultGatewayConfig("u-1")
	if HasValidCoreModelConfig(cfg) {
		t.Fatal("placeholder apikey must not satisfy HasValidCoreModelConfig")
	}
	// 无任何模型或缺失 baseurl/model 均视为未配好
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

	// 补齐有效 apikey 后但没有 Agent：EnsureDefaultAgent 必须补全 main
	m := partial.Models[DefaultModelPreset]
	m.APIKey = "sk-real"
	partial.Models[DefaultModelPreset] = m
	if !HasValidCoreModelConfig(partial) {
		t.Fatal("complete model preset with empty agents must pass HasValidCoreModelConfig")
	}
	if !EnsureDefaultAgent(partial) {
		t.Fatal("EnsureDefaultAgent must populate default main agent when empty")
	}
	if partial.Agents.Default != DefaultAgentID || partial.Agents.Items[DefaultAgentID].Model != DefaultModelPreset || partial.User.UserID == "" {
		t.Fatalf("unexpected generated default agent: %+v", partial)
	}
	if err := partial.Validate(); err != nil {
		t.Fatalf("EnsureDefaultAgent produced invalid config: %v", err)
	}
	// 已有 Agent 时不再覆盖
	if EnsureDefaultAgent(partial) {
		t.Fatal("EnsureDefaultAgent must be a no-op when agents exist")
	}
}

func TestExplicitAdminFalseAndMCPValidation(t *testing.T) {
	cfg := DefaultGatewayConfig("u-admin")
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-real"
	cfg.Models[DefaultModelPreset] = m
	f := false
	cfg.Agents.Items[DefaultAgentID] = AgentConfig{
		Name:  "Restricted Main",
		Admin: &f,
		Model: DefaultModelPreset,
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	resolved, err := cfg.ResolveAgentConfig(DefaultAgentID, StoreOptions{WorkDir: "/ws"})
	if err != nil {
		t.Fatalf("ResolveAgentConfig: %v", err)
	}
	if resolved.IncludeBuiltinGuide {
		t.Fatal("explicit admin=false on main must disable builtin guide")
	}
	if IsAgentAdmin(DefaultAgentID, cfg.Agents.Items[DefaultAgentID]) {
		t.Fatal("IsAgentAdmin must honor explicit false on main")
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
			ag := bad.Agents.Items[DefaultAgentID]
			tc.edit(&ag)
			bad.Agents.Items[DefaultAgentID] = ag
			bad.Normalize()
			if err := bad.Validate(); err == nil {
				t.Fatalf("expected MCP validation error for %s", tc.name)
			}
		})
	}
}

func collectStructJSONKeys(t reflect.Type, visited map[reflect.Type]bool, out map[string]struct{}) {
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	if visited[t] {
		return
	}
	visited[t] = true

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		name := strings.TrimSpace(parts[0])
		if name != "" {
			out[name] = struct{}{}
		}
		collectStructJSONKeys(f.Type, visited, out)
	}
}

func TestBuiltinGuideCoversAllGatewayConfigJSONFields(t *testing.T) {
	bodyBytes, err := os.ReadFile(filepath.Join("..", "engine", "builtinskills", "hyperbot-guide", "SKILL.md"))
	if err != nil {
		t.Fatalf("read hyperbot-guide: %v", err)
	}
	body := string(bodyBytes)

	keys := make(map[string]struct{})
	collectStructJSONKeys(reflect.TypeOf(GatewayConfig{}), make(map[reflect.Type]bool), keys)
	if len(keys) == 0 {
		t.Fatal("failed to collect JSON keys from GatewayConfig")
	}
	for k := range keys {
		if !strings.Contains(body, "`"+k+"`") {
			t.Errorf("hyperbot-guide SKILL.md is missing documentation for gateway.json field `%s`", k)
		}
	}
}
