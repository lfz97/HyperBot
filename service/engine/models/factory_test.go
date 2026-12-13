package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestNewModelFactory(t *testing.T) {
	mOpenAI, err := New(config.Model{APIType: "OpenAI", Model: "gpt-4o"})
	if err != nil || mOpenAI == nil {
		t.Fatalf("New openai failed: mdl=%v err=%v", mOpenAI, err)
	}
	if got := mOpenAI.Info().Name; got != "gpt-4o" {
		t.Fatalf("openai model name = %q, want gpt-4o", got)
	}

	mAnthropic, err := New(config.Model{APIType: "anthropic", Model: "claude-sonnet-4-5"})
	if err != nil || mAnthropic == nil {
		t.Fatalf("New anthropic failed: mdl=%v err=%v", mAnthropic, err)
	}
	if got := mAnthropic.Info().Name; got != "claude-sonnet-4-5" {
		t.Fatalf("anthropic model name = %q, want claude-sonnet-4-5", got)
	}

	if mdl, err := New(config.Model{APIType: "unknown", Model: "x"}); err == nil || mdl != nil {
		t.Fatalf("New unknown apitype must return error, got mdl=%v err=%v", mdl, err)
	}
}

func captureModelHeaders(t *testing.T, cfg config.Model) http.Header {
	t.Helper()
	var mu sync.Mutex
	var captured http.Header

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		captured = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if cfg.APIType == config.APITypeAnthropic {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_1",
				"type":        "message",
				"role":        "assistant",
				"model":       cfg.Model,
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "ok"}},
				"usage":       map[string]any{"input_tokens": 1, "output_tokens": 1},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl_1",
			"object":  "chat.completion",
			"created": 1,
			"model":   cfg.Model,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "ok"},
			}},
		})
	}))
	defer srv.Close()

	cfg.BaseURL = srv.URL
	mdl, err := New(cfg)
	if err != nil {
		t.Fatalf("New(%+v): %v", cfg, err)
	}
	ch, err := mdl.GenerateContent(context.Background(), &model.Request{
		Messages: []model.Message{model.NewUserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
	for resp := range ch {
		if resp.Error != nil {
			t.Fatalf("response error: %+v", resp.Error)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if captured == nil {
		t.Fatal("server did not receive any HTTP request")
	}
	return captured
}

func TestOpenAIAuthHeaders(t *testing.T) {
	t.Run("default bearer", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "")
		hdr := captureModelHeaders(t, config.Model{
			APIType: config.APITypeOpenAI,
			Model:   "gpt-4o",
			APIKey:  "sk-default",
		})
		if got := hdr.Get("Authorization"); got != "Bearer sk-default" {
			t.Fatalf("Authorization = %q, want Bearer sk-default", got)
		}
	})

	t.Run("custom api-key header suppresses env OPENAI_API_KEY", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "sk-leaked-env")
		hdr := captureModelHeaders(t, config.Model{
			APIType:    config.APITypeOpenAI,
			Model:      "gpt-4o",
			APIKey:     "sk-custom",
			AuthHeader: "api-key",
		})
		if got := hdr.Get("api-key"); got != "sk-custom" {
			t.Fatalf("api-key = %q, want sk-custom", got)
		}
		if got := hdr.Get("Authorization"); got != "" {
			t.Fatalf("Authorization leaked: %q", got)
		}
	})
}

func TestAnthropicAuthHeaders(t *testing.T) {
	t.Run("default X-Api-Key", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
		hdr := captureModelHeaders(t, config.Model{
			APIType: config.APITypeAnthropic,
			Model:   "claude-sonnet-4-5",
			APIKey:  "sk-ant",
		})
		if got := hdr.Get("X-Api-Key"); got != "sk-ant" {
			t.Fatalf("X-Api-Key = %q, want sk-ant", got)
		}
	})

	t.Run("Authorization bearer without double prefix or X-Api-Key leak", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "sk-env-leak")
		for _, key := range []string{"sk-bearer", "Bearer sk-bearer"} {
			hdr := captureModelHeaders(t, config.Model{
				APIType:    config.APITypeAnthropic,
				Model:      "claude-sonnet-4-5",
				APIKey:     key,
				AuthHeader: "Authorization",
			})
			if got := hdr.Get("Authorization"); got != "Bearer sk-bearer" {
				t.Fatalf("key=%q: Authorization = %q, want Bearer sk-bearer", key, got)
			}
			if got := hdr.Get("X-Api-Key"); got != "" {
				t.Fatalf("key=%q: X-Api-Key leaked: %q", key, got)
			}
		}
	})

	t.Run("custom header bypasses noCredentialsSentinel without env creds", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
		hdr := captureModelHeaders(t, config.Model{
			APIType:    config.APITypeAnthropic,
			Model:      "claude-sonnet-4-5",
			APIKey:     "gw-secret",
			AuthHeader: "X-Gateway-Key",
		})
		if got := hdr.Get("X-Gateway-Key"); got != "gw-secret" {
			t.Fatalf("X-Gateway-Key = %q, want gw-secret", got)
		}
		if got := hdr.Get("X-Api-Key"); got != "" {
			t.Fatalf("X-Api-Key must be absent, got %q", got)
		}
		if got := hdr.Get("Authorization"); got != "" {
			t.Fatalf("Authorization must be absent, got %q", got)
		}
	})
}
