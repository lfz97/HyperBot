package toolsets

import (
	"HyperBot/service/engine/config"
	"testing"
	"time"
)

func TestMCPToolsetNameAndTimeoutDefaults(t *testing.T) {
	httpTS := HttpMCP(config.HttpMCP{
		Enabled:  true,
		Name:     "docs",
		Type:     config.Streamable_HTTP,
		Endpoint: "http://127.0.0.1:8080/mcp",
	})
	t.Cleanup(func() { _ = httpTS.Close() })
	if got := httpTS.Name(); got != "docs" {
		t.Fatalf("http Name() = %q, want docs", got)
	}
	if ft := httpTS.(*friendlyToolSet); ft.timeout != defaultMCPTimeout {
		t.Fatalf("http default timeout = %v, want %v", ft.timeout, defaultMCPTimeout)
	}

	stdinTS := StdinMCP(config.StdinMCP{
		Enabled: true,
		Name:    "fetch",
		Command: "uvx",
		Args:    []string{"mcp-server-fetch"},
		Timeout: 45,
	})
	t.Cleanup(func() { _ = stdinTS.Close() })
	if got := stdinTS.Name(); got != "fetch" {
		t.Fatalf("stdin Name() = %q, want fetch", got)
	}
	if ft := stdinTS.(*friendlyToolSet); ft.timeout != 45*time.Second {
		t.Fatalf("stdin custom timeout = %v, want 45s", ft.timeout)
	}
}
