package toolsets

import (
	"HyperBot/service/engine/config"
	"testing"
	"time"
)

func TestMCPToolsetNameTypeAndTimeoutDefaults(t *testing.T) {
	httpTS := MCP("docs", config.MCPServer{
		Enabled:  true,
		Type:     config.MCPTypeStreamableHTTP,
		Endpoint: "http://127.0.0.1:8080/mcp",
	})
	t.Cleanup(func() { _ = httpTS.Close() })
	if got := httpTS.Name(); got != "docs" {
		t.Fatalf("http Name() = %q, want docs", got)
	}
	if ft := httpTS.(*friendlyToolSet); ft.timeout != defaultMCPTimeout {
		t.Fatalf("http default timeout = %v, want %v", ft.timeout, defaultMCPTimeout)
	}

	sseTS := MCP("events", config.MCPServer{
		Enabled:  true,
		Type:     config.MCPTypeSSE,
		Endpoint: "http://127.0.0.1:8081/sse",
		Timeout:  30,
	})
	t.Cleanup(func() { _ = sseTS.Close() })
	if got := sseTS.Name(); got != "events" {
		t.Fatalf("sse Name() = %q, want events", got)
	}
	if ft := sseTS.(*friendlyToolSet); ft.timeout != 30*time.Second {
		t.Fatalf("sse custom timeout = %v, want 30s", ft.timeout)
	}

	stdinTS := MCP("fetch", config.MCPServer{
		Enabled: true,
		Type:    config.MCPTypeStdin,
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

	// Equivalent normalized timeout (0 vs 120) produces the same fingerprint; args/headers/type/desc differ.
	baseHTTP := config.MCPServer{
		Enabled:     true,
		Type:        config.MCPTypeStreamableHTTP,
		Endpoint:    "http://127.0.0.1:8080/mcp",
		Description: "docs",
	}
	equivHTTP := baseHTTP
	equivHTTP.Timeout = 120
	if mcpFingerprint("docs", baseHTTP) != mcpFingerprint("docs", equivHTTP) {
		t.Fatal("default timeout 0 and 120 must share fingerprint")
	}
	sseHTTP := baseHTTP
	sseHTTP.Type = config.MCPTypeSSE
	if mcpFingerprint("docs", baseHTTP) == mcpFingerprint("docs", sseHTTP) {
		t.Fatal("type change must change fingerprint")
	}
	descHTTP := baseHTTP
	descHTTP.Description = "changed"
	if mcpFingerprint("docs", baseHTTP) == mcpFingerprint("docs", descHTTP) {
		t.Fatal("description change must change fingerprint")
	}
	baseStdin := config.MCPServer{
		Enabled: true,
		Type:    config.MCPTypeStdin,
		Command: "uvx",
		Args:    []string{"mcp-server-fetch"},
	}
	argsStdin := baseStdin
	argsStdin.Args = []string{"mcp-server-fetch", "--debug"}
	if mcpFingerprint("fetch", baseStdin) == mcpFingerprint("fetch", argsStdin) {
		t.Fatal("stdin args change must change fingerprint")
	}
}
