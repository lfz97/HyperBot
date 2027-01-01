package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/layout"

	"gorm.io/gorm"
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

func TestLoadObservabilityConfig(t *testing.T) {
	dir := t.TempDir()
	path := layout.NewHome(dir).ObservabilityConfig()

	// Missing file returns disabled default without creating a file.
	obs, err := LoadObservabilityConfig(path)
	if err != nil || obs.Enabled || obs.Service != "langfuse" {
		t.Fatalf("LoadObservabilityConfig(missing) = (%+v, %v)", obs, err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("missing observability.json must not be created, stat err=%v", statErr)
	}

	// Valid file trims fields.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"service":" langfuse ","host":" lf:4317 ","public":" pk ","secret":" sk ","insecure":true,"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	obs, err = LoadObservabilityConfig(path)
	if err != nil || !obs.Enabled || !obs.Insecure || obs.Service != "langfuse" || obs.Host != "lf:4317" || obs.Public != "pk" || obs.Secret != "sk" {
		t.Fatalf("LoadObservabilityConfig(valid) = (%+v, %v)", obs, err)
	}

	// Corrupt JSON fails loud.
	if err := os.WriteFile(path, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadObservabilityConfig(path); err == nil {
		t.Fatal("LoadObservabilityConfig(corrupt) must fail")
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
	gwCfg.Agents["ops"] = AgentConfig{Model: "claude"}
	gwCfg.Normalize()

	opts := StoreOptions{
		DBPath:    layout.NewHome(cfgDir).GatewayDB(),
		HomeDir:   cfgDir,
		WorkDir:   "/default/ws",
		OutputDir: filepath.Join(dir, "output"),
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
	if mainCfg.WorkDir != "/default/ws" || mainCfg.DataDir != filepath.Join(cfgDir, layout.AgentsFolder, "main") || mainCfg.AgentID != "main" {
		t.Fatalf("unexpected main resolved config: %+v", mainCfg)
	}
	wantMainSkills := []string{filepath.Join(cfgDir, layout.AgentsFolder, "main", layout.SkillsFolder)}
	if !reflect.DeepEqual(mainCfg.SkillDirs, wantMainSkills) {
		t.Fatalf("main SkillDirs = %v, want private-only %v", mainCfg.SkillDirs, wantMainSkills)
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

func TestConfigStoreSQLiteCRUDZeroValuesFKAndDeletes(t *testing.T) {
	dir := t.TempDir()
	homeDir := layout.DefaultHome(dir).Dir()
	home := layout.NewHome(homeDir)
	store := NewConfigStore(StoreOptions{
		DBPath:    home.GatewayDB(),
		HomeDir:   homeDir,
		WorkDir:   filepath.Join(dir, "ws"),
		OutputDir: home.CacheDir(),
	})
	t.Cleanup(func() { _ = store.Close() })

	// 1. Empty DB starts cleanly with no valid models and no agents.
	cfg, err := store.LoadOrInit()
	if err != nil || cfg == nil || HasValidModels(cfg) || len(cfg.Models) != 0 || len(cfg.Agents) != 0 {
		t.Fatalf("LoadOrInit(empty) = (%+v, %v)", cfg, err)
	}
	// Failed save does not leave dirty state.
	if _, err := store.saveModelPreset(DefaultModelPreset, map[string]string{"model": ""}, presetSaveUpsert); err == nil {
		t.Fatal("invalid saveModelPreset must fail")
	}

	// 2. First valid save creates default main agent and preserves zero-value updates on edit.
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
	if mainAg, ok := saved.Agents[testAgentID]; !ok || mainAg.Model != DefaultModelPreset || mainAg.Name != DefaultAgentName {
		t.Fatalf("auto-created main agent = (%+v, %v)", mainAg, ok)
	}
	if info, err := os.Stat(home.GatewayDB()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("gateway.db perm = %v (err=%v), want 0600", info, err)
	}

	// Save model with MaxViewImages = 0 explicitly and verify reload keeps &0.
	zeroImg := 0
	if _, err := store.SaveModel("zero-img", config.Model{
		Model:         "gpt-4o",
		BaseURL:       "https://api.openai.com/v1",
		APIKey:        "sk-2",
		APIType:       config.APITypeOpenAI,
		Stream:        false,
		ContextWindow: 128000,
		Vision:        true,
		MaxViewImages: &zeroImg,
	}); err != nil {
		t.Fatalf("SaveModel(zero-img): %v", err)
	}
	reloaded, err := store.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if zm := reloaded.Models["zero-img"]; zm.MaxViewImages == nil || *zm.MaxViewImages != 0 || zm.Stream {
		t.Fatalf("zero values not preserved across Reload: %+v", zm)
	}

	// Toggle Vision true -> false and clear reasoning_effort while preserving auth_header.
	afterPatch, err := store.saveModelPreset(DefaultModelPreset, map[string]string{
		"model":            "deepseek-chat",
		"baseurl":          "https://api.deepseek.com",
		"apikey":           "sk-new",
		"apitype":          "openai",
		"contextwindow":    "64000",
		"reasoning_effort": "",
		"vision":           "false",
	}, presetSaveUpdate)
	if err != nil {
		t.Fatalf("saveModelPreset(patch): %v", err)
	}
	if dm := afterPatch.Models[DefaultModelPreset]; dm.Vision || dm.ReasoningEffort != "" || dm.AuthHeader != "Authorization" {
		t.Fatalf("patch failed zero-value or preserve semantics: %+v", dm)
	}

	// 3. MCP CRUD + zero-value updates (Enabled true -> false, Timeout 120 -> 0, Description -> "").
	if _, err := store.UpsertMCPServer("docs", func(*config.MCPServer, bool) (config.MCPServer, error) {
		return config.MCPServer{
			Enabled:     true,
			Type:        config.MCPTypeSSE,
			Endpoint:    "http://127.0.0.1:8080/sse",
			Description: "docs server",
			Timeout:     120,
			Headers:     map[string]string{"Authorization": "Bearer secret"},
			Args:        []string{"--flag"},
		}, nil
	}); err != nil {
		t.Fatalf("UpsertMCPServer(create): %v", err)
	}
	if _, err := store.UpsertMCPServer("docs", func(existing *config.MCPServer, exists bool) (config.MCPServer, error) {
		if !exists || existing == nil {
			t.Fatal("expected docs to exist")
		}
		cp := existing.Clone()
		cp.Enabled = false
		cp.Timeout = 0
		cp.Description = ""
		return cp, nil
	}); err != nil {
		t.Fatalf("UpsertMCPServer(zero update): %v", err)
	}
	if got := store.Snapshot().MCPs["docs"]; got.Enabled || got.Timeout != 0 || got.Description != "" || got.Headers["Authorization"] != "Bearer secret" {
		t.Fatalf("MCP zero-value update failed: %+v", got)
	}

	// Attach docs to main and add secondary agent ops referencing zero-img.
	if _, err := store.PatchAgent("main", func(a *AgentConfig) error {
		a.MCPs = []string{"docs"}
		return nil
	}); err != nil {
		t.Fatalf("PatchAgent(main): %v", err)
	}
	if _, err := store.CreateAgent("ops", AgentConfig{Name: "Ops", Model: "zero-img", MCPs: []string{"docs"}}, "ops soul", "", ""); err != nil {
		t.Fatalf("CreateAgent(ops): %v", err)
	}
	if _, err := store.RemoveMCPServer("docs"); err == nil {
		t.Fatal("RemoveMCPServer must refuse while referenced by agents")
	}

	// 4. Verify FK DDL, zero empty-PK rows, and raw SQLite FK enforcement.
	store.mu.Lock()
	db := store.db
	store.mu.Unlock()
	var ddl string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type='table' AND name='agent_mcps'`).Scan(&ddl).Error; err != nil {
		t.Fatalf("inspect agent_mcps DDL: %v", err)
	}
	if !strings.Contains(ddl, "REFERENCES `agents`") && !strings.Contains(ddl, "REFERENCES agents") {
		t.Fatalf("agent_mcps DDL missing agents FK: %s", ddl)
	}
	if !strings.Contains(ddl, "REFERENCES `mcp_servers`") && !strings.Contains(ddl, "REFERENCES mcp_servers") {
		t.Fatalf("agent_mcps DDL missing mcp_servers FK: %s", ddl)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM models WHERE preset = ''`,
		`SELECT COUNT(*) FROM mcp_servers WHERE id = ''`,
		`SELECT COUNT(*) FROM agents WHERE id = ''`,
	} {
		var cnt int64
		if err := db.Raw(q).Scan(&cnt).Error; err != nil || cnt != 0 {
			t.Fatalf("%s = (%d, %v), want 0", q, cnt, err)
		}
	}
	// Orphan agent insert must violate FK.
	if err := db.Omit("ModelRef").Create(&gatewayAgentRow{
		ID:          "orphan",
		Name:        "Orphan",
		ModelPreset: "no-such-model",
		UpdatedAt:   time.Now().UTC(),
	}).Error; err == nil || (!errors.Is(err, gorm.ErrForeignKeyViolated) && !strings.Contains(err.Error(), "FOREIGN KEY")) {
		t.Fatalf("orphan agent insert err = %v, want FK violation", err)
	}
	// Raw delete of referenced model must violate FK.
	if err := db.Where("preset = ?", DefaultModelPreset).Delete(&gatewayModelRow{}).Error; err == nil || (!errors.Is(err, gorm.ErrForeignKeyViolated) && !strings.Contains(err.Error(), "FOREIGN KEY")) {
		t.Fatalf("raw delete of referenced model err = %v, want FK violation", err)
	}
	// Raw delete of referenced MCP must violate FK.
	if err := db.Where("id = ?", "docs").Delete(&gatewayMCPRow{}).Error; err == nil || (!errors.Is(err, gorm.ErrForeignKeyViolated) && !strings.Contains(err.Error(), "FOREIGN KEY")) {
		t.Fatalf("raw delete of referenced mcp err = %v, want FK violation", err)
	}

	// 5. DeleteModelPreset refuses while referenced, succeeds once detached.
	if _, err := store.DeleteModelPreset("zero-img"); err == nil {
		t.Fatal("DeleteModelPreset must refuse while referenced by ops")
	}

	// DeleteAgent removes ops from DB (cascading agent_mcps) and preserves agents/ops/ directory on disk.
	if _, err := store.DeleteAgent("ops"); err != nil {
		t.Fatalf("DeleteAgent(ops): %v", err)
	}
	var opsLinks int64
	if err := db.Model(&gatewayAgentMCPRow{}).Where("agent_id = ?", "ops").Count(&opsLinks).Error; err != nil || opsLinks != 0 {
		t.Fatalf("agent_mcps for deleted ops = (%d, %v), want 0 (cascade)", opsLinks, err)
	}
	if _, err := os.Stat(home.Agent("ops").Soul()); err != nil {
		t.Fatalf("DeleteAgent must preserve agents/ops/SOUL.md: %v", err)
	}
	// Last agent guard.
	if _, err := store.DeleteAgent("main"); err == nil {
		t.Fatal("DeleteAgent must refuse deleting the last remaining agent")
	}
	// Now zero-img is unreferenced and can be deleted.
	if _, err := store.DeleteModelPreset("zero-img"); err != nil {
		t.Fatalf("DeleteModelPreset(zero-img): %v", err)
	}
	if _, ok := store.Snapshot().Models["zero-img"]; ok {
		t.Fatal("deleted model preset still present in snapshot")
	}
	// Detach docs from main and delete docs.
	if _, err := store.PatchAgent("main", func(a *AgentConfig) error {
		a.MCPs = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RemoveMCPServer("docs"); err != nil {
		t.Fatalf("RemoveMCPServer(docs): %v", err)
	}
}

func TestCoreModelConfigValidation(t *testing.T) {
	cfg := DefaultGatewayConfig()
	if HasValidModels(cfg) {
		t.Fatal("placeholder apikey must not satisfy HasValidModels")
	}
	if HasValidModels(&GatewayConfig{}) {
		t.Fatal("empty config must not satisfy HasValidModels")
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
	if HasValidModels(partial) {
		t.Fatal("missing apikey must fail HasValidModels")
	}
	m := partial.Models[DefaultModelPreset]
	m.APIKey = "sk-real"
	partial.Models[DefaultModelPreset] = m
	if !HasValidModels(partial) {
		t.Fatal("complete model preset with empty agents must pass HasValidModels")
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
		"docs":  {Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1/mcp"},
		"fetch": {Enabled: true, Type: config.MCPTypeStdin, Command: "uvx", Args: []string{"mcp-server-fetch"}},
	}
	ag := cfg.Agents[testAgentID]
	ag.MCPs = []string{" docs ", "fetch", "docs", ""}
	cfg.Agents[testAgentID] = ag
	cfg.Normalize()
	if got := cfg.Agents[testAgentID].MCPs; !slices.Equal(got, []string{"docs", "fetch"}) {
		t.Fatalf("NormalizeAgentConfig must trim, drop empties, and deduplicate mcps, got %v", got)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	resolvedCfg, err := cfg.ResolveAgentConfig(testAgentID, StoreOptions{WorkDir: "/ws"})
	if err != nil {
		t.Fatalf("ResolveAgentConfig: %v", err)
	}
	if len(resolvedCfg.MCPs) != 2 || resolvedCfg.MCPs[0].ID != "docs" || resolvedCfg.MCPs[1].ID != "fetch" {
		t.Fatalf("ResolveAgentConfig MCPs = %+v, want [docs fetch]", resolvedCfg.MCPs)
	}
	if resolved := cfg.ResolveAgentMCPs(testAgentID); len(resolved) != 2 || resolved[0].ID != "docs" || resolved[1].ID != "fetch" {
		t.Fatalf("ResolveAgentMCPs = %+v, want [docs fetch]", resolved)
	}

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
		{"missing scheme endpoint", func(c *GatewayConfig) {
			c.MCPs["h2"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "127.0.0.1:8080/mcp"}
		}},
		{"empty host endpoint", func(c *GatewayConfig) {
			c.MCPs["h3"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://"}
		}},
		{"slash path empty host endpoint", func(c *GatewayConfig) {
			c.MCPs["h4"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http:///mcp"}
		}},
		{"port only empty hostname endpoint", func(c *GatewayConfig) {
			c.MCPs["h5"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://:8080/mcp"}
		}},
		{"non-http scheme endpoint", func(c *GatewayConfig) {
			c.MCPs["h6"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "ws://127.0.0.1:8080/mcp"}
		}},
		{"malformed endpoint url", func(c *GatewayConfig) {
			c.MCPs["h7"] = config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://bad host/mcp"}
		}},
		{"sse missing scheme endpoint", func(c *GatewayConfig) {
			c.MCPs["e1"] = config.MCPServer{Enabled: true, Type: config.MCPTypeSSE, Endpoint: "127.0.0.1/sse"}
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
	if err := ValidateMCPServer("ipv6", config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://[::1]:8080/mcp"}); err != nil {
		t.Fatalf("valid IPv6 endpoint rejected: %v", err)
	}
}

func TestConfigStoreLoadOrInitScenarios(t *testing.T) {
	newStore := func(t *testing.T) (*ConfigStore, string, string) {
		t.Helper()
		dir := t.TempDir()
		home := layout.DefaultHome(dir)
		store := NewConfigStore(StoreOptions{
			DBPath:    home.GatewayDB(),
			HomeDir:   home.Dir(),
			WorkDir:   filepath.Join(dir, "ws"),
			OutputDir: home.CacheDir(),
		})
		t.Cleanup(func() { _ = store.Close() })
		return store, home.Dir(), home.GatewayDB()
	}

	t.Run("partial_model_prefill", func(t *testing.T) {
		store, _, _ := newStore(t)
		if _, err := store.SaveModel(DefaultModelPreset, config.Model{
			Model:   "my-partial-model",
			BaseURL: "https://partial.example/v1",
			APIKey:  PlaceholderAPIKey,
			APIType: config.APITypeOpenAI,
		}); err != nil {
			t.Fatal(err)
		}
		cfg, err := store.LoadOrInit()
		if err != nil || cfg == nil || HasValidModels(cfg) || len(cfg.Agents) != 0 {
			t.Fatalf("LoadOrInit(partial) = (%+v, %v)", cfg, err)
		}
		fields, ok := store.ModelPresetFields(DefaultModelPreset)
		if !ok || fields["model"] != "my-partial-model" || fields["baseurl"] != "https://partial.example/v1" || fields["apikey"] != "" {
			t.Fatalf("ModelPresetFields did not prefill partial draft: (%+v, %v)", fields, ok)
		}
	})

	t.Run("valid_without_agents_creates_default_main", func(t *testing.T) {
		store, homeDir, _ := newStore(t)
		m := DefaultGatewayConfig().Models[DefaultModelPreset]
		m.APIKey = "sk-boot"
		if _, err := store.SaveModel(DefaultModelPreset, m); err != nil {
			t.Fatal(err)
		}
		cfg, err := store.LoadOrInit()
		if err != nil || cfg == nil || !HasValidModels(cfg) {
			t.Fatalf("LoadOrInit(empty-agents) = (%+v, %v)", cfg, err)
		}
		mainAg, ok := cfg.Agents[DefaultAgentID]
		if !ok || mainAg.Name != DefaultAgentName || mainAg.Model != DefaultModelPreset {
			t.Fatalf("expected auto-created main agent, got %+v", cfg.Agents)
		}
		if info, err := os.Stat(layout.NewHome(homeDir).Agent(DefaultAgentID).Dir()); err != nil || !info.IsDir() {
			t.Fatalf("agents/main dir must be created, err=%v", err)
		}
	})

	t.Run("valid_with_existing_agent_skips_auto_main", func(t *testing.T) {
		store, _, _ := newStore(t)
		m := DefaultGatewayConfig().Models[DefaultModelPreset]
		m.APIKey = "sk-boot"
		if _, err := store.SaveModel(DefaultModelPreset, m); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateAgent("ops", AgentConfig{Name: "Ops", Model: DefaultModelPreset}, "", "", ""); err != nil {
			t.Fatal(err)
		}
		cfg, err := store.LoadOrInit()
		if err != nil || cfg == nil || !HasValidModels(cfg) {
			t.Fatalf("LoadOrInit(existing) = (%+v, %v)", cfg, err)
		}
		if _, ok := cfg.Agents["ops"]; !ok || len(cfg.Agents) != 1 {
			t.Fatalf("expected only ops agent (no auto main), got %+v", cfg.Agents)
		}
	})

	t.Run("corrupt_db_refused", func(t *testing.T) {
		store, _, dbPath := newStore(t)
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath, []byte("not-a-sqlite-db"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.LoadOrInit(); err == nil {
			t.Fatal("LoadOrInit must refuse corrupt gateway.db")
		}
	})
}
