package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

func TestLoadConfigMaxViewImages(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want int
	}{
		{"omitted uses default", "model:\n  model: test\n", DefaultMaxViewImages},
		{"explicit zero means unlimited", "model:\n  max_view_images: 0\n", 0},
		{"explicit value is kept", "model:\n  max_view_images: 42\n", 42},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hyperbot.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if got := cfg.Model.MaxViewImagesLimit(); got != tc.want {
				t.Fatalf("MaxViewImagesLimit() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestConfigNormalizeAndValidate(t *testing.T) {
	cfg := Config{
		Model: Model{
			Model:   "  deepseek-chat  ",
			APIType: "  OpenAI ",
		},
	}
	cfg.Normalize()
	if cfg.Model.Model != "deepseek-chat" || cfg.Model.APIType != APITypeOpenAI {
		t.Fatalf("Normalize did not clean fields: %+v", cfg.Model)
	}
	if cfg.Model.MaxTokens != DefaultMaxTokens {
		t.Fatalf("MaxTokens = %d, want %d", cfg.Model.MaxTokens, DefaultMaxTokens)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate valid config: %v", err)
	}

	bad := cfg
	bad.Model.APIType = "unknown"
	if err := bad.Validate(); err == nil {
		t.Fatal("Validate must reject unsupported apitype")
	}

	emptyModel := cfg
	emptyModel.Model.Model = "  "
	if err := emptyModel.Validate(); err == nil {
		t.Fatal("Validate must reject empty model name")
	}
}

func TestLoadTemplate(t *testing.T) {
	cfg, err := LoadTemplate()
	if err != nil {
		t.Fatalf("LoadTemplate: %v", err)
	}
	if cfg.Model.Model == "" || cfg.Model.BaseURL == "" || cfg.Model.APIType != APITypeOpenAI {
		t.Fatalf("unexpected template model defaults: %+v", cfg.Model)
	}
	if cfg.Model.ContextWindow != 1000000 || cfg.Model.MaxTokens != DefaultMaxTokens {
		t.Fatalf("unexpected template sizing: %+v", cfg.Model)
	}
	if cfg.Model.AuthHeader != "" || cfg.Model.LegacyAnthropicAuthHeaderTransfer {
		t.Fatalf("unexpected auth header defaults: %+v", cfg.Model)
	}
}

func TestAuthHeaderAndLegacyCompat(t *testing.T) {
	raw := `
model:
  model: "claude-opus-4-6"
  apitype: "anthropic"
  apikey: "sk-ant"
  anthropicAuthHeaderTransfer: true
`
	path := filepath.Join(t.TempDir(), "hyperbot.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Model.AuthHeader != "Authorization" {
		t.Fatalf("AuthHeader = %q, want Authorization", cfg.Model.AuthHeader)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if strings.Contains(string(out), "anthropicAuthHeaderTransfer") {
		t.Fatalf("normalized YAML must omit legacy key, got:\n%s", out)
	}

	// 显式配置了 auth_header 时不得被 legacy 字段覆盖
	both := `
model:
  model: "claude-opus-4-6"
  apitype: "anthropic"
  apikey: "sk-ant"
  auth_header: "X-Custom-Key"
  anthropicAuthHeaderTransfer: true
`
	if err := os.WriteFile(path, []byte(both), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgBoth, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig(both): %v", err)
	}
	if cfgBoth.Model.AuthHeader != "X-Custom-Key" {
		t.Fatalf("explicit AuthHeader overwritten: %q", cfgBoth.Model.AuthHeader)
	}
}
