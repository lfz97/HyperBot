package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveModelFieldsCreatesFromTemplate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hyperbot.yaml")
	vals := map[string]string{
		"model":            "claude-opus-4-6",
		"baseurl":          "https://proxy.example.com/v1",
		"apikey":           "sk-test \"quoted\" # not comment",
		"apitype":          "Anthropic",
		"contextwindow":    "200000",
		"reasoning_effort": "high",
		"vision":           "True",
		"auth_header":      "X-Gateway-Key",
	}
	if err := SaveModelFields(path, "uid-99", vals); err != nil {
		t.Fatalf("SaveModelFields: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), "anthropicAuthHeaderTransfer") {
		t.Fatalf("written config must omit legacy key:\n%s", raw)
	}
	if !strings.Contains(string(raw), "auth_header:") {
		t.Fatalf("written config must contain auth_header:\n%s", raw)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.User.UserID != "uid-99" {
		t.Fatalf("UserID = %q, want uid-99", cfg.User.UserID)
	}
	if cfg.Model.Model != "claude-opus-4-6" || cfg.Model.BaseURL != vals["baseurl"] ||
		cfg.Model.APIKey != vals["apikey"] || cfg.Model.APIType != APITypeAnthropic ||
		cfg.Model.ContextWindow != 200000 || cfg.Model.ReasoningEffort != "high" ||
		!cfg.Model.Vision || cfg.Model.AuthHeader != "X-Gateway-Key" {
		t.Fatalf("unexpected model fields: %+v", cfg.Model)
	}
	if !cfg.Model.Stream || cfg.Model.MaxTokens != DefaultMaxTokens || cfg.Observability.Service != "langfuse" {
		t.Fatalf("template defaults lost: %+v %+v", cfg.Model, cfg.Observability)
	}
}

func TestSaveModelFieldsPreservesExistingSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hyperbot.yaml")
	existing := `user:
  userid: "existing-user"
model:
  model: "old-model"
  baseurl: "https://old.example.com"
  apikey: "sk-old"
  apitype: "openai"
  auth_header: "X-Custom-Auth"
  stream: false
  contextwindow: 64000
  maxtokens: 8192
  reasoning_effort: "low"
  vision: false
  max_view_images: 12
  httptimeout: 180
http_mcp:
  - enabled: true
    name: "mcp1"
    type: "streamable_http"
    endpoint: "http://127.0.0.1:9999/mcp"
stdin_mcp:
  - enabled: true
    name: "stdio1"
    command: "node"
    args: ["server.js"]
observability:
  service: "langfuse"
  host: "trace.local:3000"
  public: "pk"
  secret: "sk"
  insecure: true
  enabled: true
`
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	vals := map[string]string{
		"model":            "claude-opus-4-6",
		"baseurl":          "https://new.example.com",
		"apikey":           "sk-new",
		"apitype":          "anthropic",
		"contextwindow":    "200000",
		"reasoning_effort": "max",
		"vision":           "true",
	}
	if err := SaveModelFields(path, "should-not-overwrite-uid", vals); err != nil {
		t.Fatalf("SaveModelFields(existing): %v", err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.User.UserID != "existing-user" {
		t.Fatalf("UserID overwritten: %q", cfg.User.UserID)
	}
	if cfg.Model.AuthHeader != "X-Custom-Auth" || cfg.Model.MaxTokens != 8192 || cfg.Model.Stream ||
		cfg.Model.HttpTimeout != 180 || cfg.Model.MaxViewImagesLimit() != 12 {
		t.Fatalf("non-form model fields clobbered: %+v", cfg.Model)
	}
	if cfg.Model.Model != "claude-opus-4-6" || cfg.Model.APIType != APITypeAnthropic ||
		cfg.Model.ContextWindow != 200000 || cfg.Model.ReasoningEffort != "max" || !cfg.Model.Vision {
		t.Fatalf("updated form fields not applied: %+v", cfg.Model)
	}
	if len(cfg.HttpMcp) != 1 || cfg.HttpMcp[0].Name != "mcp1" ||
		len(cfg.StdinMcp) != 1 || cfg.StdinMcp[0].Name != "stdio1" ||
		!cfg.Observability.Enabled || cfg.Observability.Host != "trace.local:3000" {
		t.Fatalf("advanced sections lost: http=%+v stdin=%+v obs=%+v", cfg.HttpMcp, cfg.StdinMcp, cfg.Observability)
	}
}

func TestSaveModelFieldsClearsReasoningEffortWhenEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hyperbot.yaml")
	vals := map[string]string{
		"model":            "gpt-4o",
		"baseurl":          "https://api.openai.com/v1",
		"apikey":           "sk-1",
		"apitype":          "openai",
		"contextwindow":    "128000",
		"reasoning_effort": "   ",
		"vision":           "false",
	}
	if err := SaveModelFields(path, "uid-1", vals); err != nil {
		t.Fatalf("SaveModelFields: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Model.ReasoningEffort != "" || cfg.Model.ReasoningEffortPtr() != nil {
		t.Fatalf("empty reasoning_effort must override template default, got %q", cfg.Model.ReasoningEffort)
	}
	if cfg.Model.Vision {
		t.Fatal("vision=false should keep Vision false")
	}
}

func TestSaveModelFieldsValidationDoesNotTouchDisk(t *testing.T) {
	base := map[string]string{
		"model":         "deepseek-chat",
		"baseurl":       "https://api.deepseek.com",
		"apikey":        "sk-1",
		"apitype":       "openai",
		"contextwindow": "64000",
		"vision":        "false",
	}

	clone := func(overrideKey, overrideVal string) map[string]string {
		out := make(map[string]string, len(base))
		for k, v := range base {
			out[k] = v
		}
		if overrideVal == "<delete>" {
			delete(out, overrideKey)
		} else {
			out[overrideKey] = overrideVal
		}
		return out
	}

	cases := []struct {
		name string
		vals map[string]string
	}{
		{"missing model", clone("model", "")},
		{"missing baseurl", clone("baseurl", "  ")},
		{"missing apikey", clone("apikey", "")},
		{"missing apitype", clone("apitype", "<delete>")},
		{"bad apitype", clone("apitype", "gemini")},
		{"empty contextwindow", clone("contextwindow", "")},
		{"non-numeric contextwindow", clone("contextwindow", "abc")},
		{"zero contextwindow", clone("contextwindow", "0")},
		{"negative contextwindow", clone("contextwindow", "-10")},
		{"bad vision", clone("vision", "yes")},
	}

	for _, tc := range cases {
		t.Run("missing/"+tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hyperbot.yaml")
			if err := SaveModelFields(path, "uid-x", tc.vals); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("failed SaveModelFields must not create file, stat err = %v", err)
			}
		})
	}

	// 已存在文件在校验失败时必须保持原字节不变
	existingPath := filepath.Join(t.TempDir(), "hyperbot.yaml")
	orig := []byte("user:\n  userid: uid-keep\nmodel:\n  model: keep-me\n  apitype: openai\n")
	if err := os.WriteFile(existingPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveModelFields(existingPath, "uid-x", clone("contextwindow", "not-a-number")); err == nil {
		t.Fatal("expected error for invalid contextwindow")
	}
	after, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(orig, after) {
		t.Fatalf("existing config mutated on validation failure:\ngot:\n%s", after)
	}
}
