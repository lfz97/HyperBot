package toolsets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type stubBrokerCallable struct {
	decl     *tool.Declaration
	metadata tool.ToolMetadata
	callFn   func(context.Context, []byte) (any, error)
}

func (s *stubBrokerCallable) Declaration() *tool.Declaration  { return s.decl }
func (s *stubBrokerCallable) ToolMetadata() tool.ToolMetadata { return s.metadata }
func (s *stubBrokerCallable) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	return s.callFn(ctx, jsonArgs)
}

func findBrokerTool(t *testing.T, tools []tool.Tool, name string) tool.CallableTool {
	t.Helper()
	for _, tl := range tools {
		if tl != nil && tl.Declaration() != nil && tl.Declaration().Name == name {
			ct, ok := tl.(tool.CallableTool)
			if !ok {
				t.Fatalf("broker tool %q does not implement CallableTool", name)
			}
			return ct
		}
	}
	t.Fatalf("broker tool %q not found", name)
	return nil
}

func TestMCPBrokerToolsEmptyAndRegistration(t *testing.T) {
	if got := MCPBrokerTools(nil); got != nil {
		t.Fatalf("MCPBrokerTools(nil) = %v, want nil", got)
	}
	if got := MCPBrokerTools([]NamedMCP{
		{ID: "off", Config: config.MCPServer{Enabled: false, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:8080/mcp"}},
		{ID: "   ", Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:8080/mcp"}},
	}); got != nil {
		t.Fatalf("MCPBrokerTools with only disabled/empty-id entries = %v, want nil", got)
	}

	tools := MCPBrokerTools([]NamedMCP{
		{
			ID: "  docs  ",
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeStreamableHTTP,
				Endpoint:    "http://127.0.0.1:8080/mcp",
				Description: "docs search",
			},
		},
		{
			ID: "disabled",
			Config: config.MCPServer{
				Enabled:  false,
				Type:     config.MCPTypeStreamableHTTP,
				Endpoint: "http://127.0.0.1:8081/mcp",
			},
		},
		{
			ID: "events",
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeSSE,
				Endpoint:    "http://127.0.0.1:8082/sse",
				Description: "sse stream",
				Timeout:     30,
			},
		},
		{
			ID: "docs", // duplicate must be skipped preserving first-seen
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeStreamableHTTP,
				Endpoint:    "http://127.0.0.1:9999/mcp",
				Description: "duplicate ignored",
			},
		},
		{
			ID: "fetch",
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeStdin,
				Command:     "uvx",
				Args:        []string{"mcp-server-fetch"},
				Description: "fetch helper",
				Timeout:     45,
			},
		},
	})
	if len(tools) != 4 {
		t.Fatalf("MCPBrokerTools returned %d tools, want 4", len(tools))
	}

	wantNames := []string{
		MCPListServersToolName,
		MCPListToolsToolName,
		MCPInspectToolsToolName,
		MCPCallToolName,
	}
	gotNames := make([]string, len(tools))
	for i, tl := range tools {
		gotNames[i] = tl.Declaration().Name
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("broker tool names = %v, want %v", gotNames, wantNames)
	}

	listServers := findBrokerTool(t, tools, MCPListServersToolName)
	rawRes, err := listServers.Call(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatalf("mcp_list_servers failed: %v", err)
	}
	rawJSON, err := json.Marshal(rawRes)
	if err != nil {
		t.Fatalf("marshal list_servers output: %v", err)
	}
	var parsed struct {
		Servers []struct {
			Name        string `json:"name"`
			Transport   string `json:"transport"`
			Description string `json:"description"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatalf("unmarshal list_servers output: %v", err)
	}
	if len(parsed.Servers) != 3 {
		t.Fatalf("mcp_list_servers count = %d, want 3 (%+v)", len(parsed.Servers), parsed.Servers)
	}
	// mcpbroker sorts named servers lexicographically.
	if parsed.Servers[0].Name != "docs" || parsed.Servers[0].Transport != "streamable" || parsed.Servers[0].Description != "docs search" ||
		parsed.Servers[1].Name != "events" || parsed.Servers[1].Transport != "sse" || parsed.Servers[1].Description != "sse stream" ||
		parsed.Servers[2].Name != "fetch" || parsed.Servers[2].Transport != "stdio" || parsed.Servers[2].Description != "fetch helper" {
		t.Fatalf("unexpected mcp_list_servers output: %+v", parsed.Servers)
	}

	// SSRF guard: ad-hoc HTTP selectors must be rejected across discovery/inspection/call tools.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{MCPListToolsToolName, `{"selector":"http://127.0.0.1:1/mcp"}`},
		{MCPInspectToolsToolName, `{"selector":"http://127.0.0.1:1/mcp","tools":["ping"]}`},
		{MCPCallToolName, `{"selector":"http://127.0.0.1:1/mcp.ping","arguments":{}}`},
	} {
		tl := findBrokerTool(t, tools, tc.tool)
		_, callErr := tl.Call(context.Background(), []byte(tc.args))
		if callErr == nil || !strings.Contains(callErr.Error(), "ad-hoc HTTP MCP is disabled") {
			t.Fatalf("%s ad-hoc call err = %v, want substring %q", tc.tool, callErr, "ad-hoc HTTP MCP is disabled")
		}
	}
}

func TestNamedMCPToConnectionConfigSeparation(t *testing.T) {
	stdioConn := namedMCPToConnectionConfig(config.MCPServer{
		Enabled:     true,
		Type:        config.MCPTypeStdin,
		Endpoint:    "http://should-be-omitted.example/mcp",
		Headers:     map[string]string{"Authorization": "Bearer secret"},
		Command:     "uvx",
		Args:        []string{"mcp-server-fetch"},
		Description: "stdio server",
		Timeout:     45,
	})
	if stdioConn.Transport != "stdio" || stdioConn.Command != "uvx" || !slices.Equal(stdioConn.Args, []string{"mcp-server-fetch"}) ||
		stdioConn.Timeout != 45*time.Second || stdioConn.Description != "stdio server" {
		t.Fatalf("unexpected stdio ConnectionConfig: %+v", stdioConn)
	}
	if stdioConn.ServerURL != "" || stdioConn.Headers != nil {
		t.Fatalf("stdio ConnectionConfig must never set ServerURL or Headers: %+v", stdioConn)
	}

	httpConn := namedMCPToConnectionConfig(config.MCPServer{
		Enabled:     true,
		Type:        config.MCPTypeStreamableHTTP,
		Endpoint:    "https://mcp.example.com/mcp",
		Headers:     map[string]string{"Authorization": "Bearer tok"},
		Command:     "should-be-omitted",
		Args:        []string{"--ignored"},
		Description: "http server",
	})
	if httpConn.Transport != string(config.MCPTypeStreamableHTTP) || httpConn.ServerURL != "https://mcp.example.com/mcp" ||
		httpConn.Headers["Authorization"] != "Bearer tok" || httpConn.Timeout != defaultMCPTimeout || httpConn.Description != "http server" {
		t.Fatalf("unexpected http ConnectionConfig: %+v", httpConn)
	}
	if httpConn.Command != "" || httpConn.Args != nil {
		t.Fatalf("http ConnectionConfig must never set Command or Args: %+v", httpConn)
	}
}

func TestFriendlyBrokerToolTimeoutAndCancelHandling(t *testing.T) {
	wantMeta := tool.ToolMetadata{ReadOnly: true, OpenWorld: true}
	var retErr error
	ft := &friendlyBrokerTool{
		inner: &stubBrokerCallable{
			decl:     &tool.Declaration{Name: MCPCallToolName},
			metadata: wantMeta,
			callFn: func(context.Context, []byte) (any, error) {
				return "partial", retErr
			},
		},
		timeouts: map[string]time.Duration{
			"docs":    2 * time.Minute,
			"docs.v2": 45 * time.Second,
			"events":  30 * time.Second,
		},
	}
	if ft.Declaration().Name != MCPCallToolName || ft.ToolMetadata() != wantMeta {
		t.Fatalf("wrapper did not forward Declaration/ToolMetadata: decl=%+v meta=%+v", ft.Declaration(), ft.ToolMetadata())
	}

	// 1. Exact server name match (e.g. mcp_list_tools).
	retErr = fmt.Errorf("rpc failed: %w", context.DeadlineExceeded)
	_, err := ft.Call(context.Background(), []byte(`{"selector":"events"}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exact match must wrap context.DeadlineExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "30s") || !strings.Contains(err.Error(), "'timeout'") {
		t.Fatalf("unexpected friendly timeout message: %v", err)
	}

	// 2. Longest name+"." prefix match (docs.v2.run -> docs.v2 45s, not docs 2m0s).
	_, err = ft.Call(context.Background(), []byte(`{"selector":"docs.v2.run"}`))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "45s") {
		t.Fatalf("longest prefix match failed, got %v", err)
	}

	// 3. No matching selector falls back to generic timeout guidance still wrapping DeadlineExceeded.
	_, err = ft.Call(context.Background(), []byte(`{"selector":"unknown.tool"}`))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "'timeout'") {
		t.Fatalf("fallback timeout message mismatch, got %v", err)
	}

	// 4. context.Canceled (ESC interrupt) must pass through untouched.
	retErr = fmt.Errorf("aborted: %w", context.Canceled)
	_, err = ft.Call(context.Background(), []byte(`{"selector":"events"}`))
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("context.Canceled must pass through untouched, got %v", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Fatalf("context.Canceled must not be rewritten as timeout, got %v", err)
	}
}

func TestMCPFingerprintAndResolveEnabledMCPs(t *testing.T) {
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

	h1 := baseHTTP
	h1.Headers = map[string]string{"Authorization": "Bearer super-secret-token", "X-Env": "prod"}
	h2 := baseHTTP
	h2.Headers = map[string]string{"authorization": "Bearer super-secret-token", "x-env": "prod"}
	fp1 := mcpFingerprint("docs", h1)
	fp2 := mcpFingerprint("docs", h2)
	if fp1 != fp2 {
		t.Fatalf("header key casing must not change fingerprint: %q vs %q", fp1, fp2)
	}
	if len(fp1) != 64 {
		t.Fatalf("fingerprint should be SHA-256 hex (64 chars), got len=%d (%q)", len(fp1), fp1)
	}
	if strings.Contains(fp1, "super-secret-token") {
		t.Fatalf("fingerprint leaked raw secret header value: %q", fp1)
	}

	enabledEmpty, fpEmpty := resolveEnabledMCPs([]NamedMCP{
		{ID: "off", Config: config.MCPServer{Enabled: false, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:1/mcp"}},
	})
	if len(enabledEmpty) != 0 || fpEmpty != "" {
		t.Fatalf("expected empty enabled list and empty fingerprint, got (%+v, %q)", enabledEmpty, fpEmpty)
	}

	enabledA, fpA := resolveEnabledMCPs([]NamedMCP{
		{ID: "  docs  ", Config: h1},
		{ID: "fetch", Config: baseStdin},
		{ID: "docs", Config: sseHTTP},
	})
	enabledB, fpB := resolveEnabledMCPs([]NamedMCP{
		{ID: "docs", Config: h2},
		{ID: "fetch", Config: baseStdin},
	})
	if len(enabledA) != 2 || enabledA[0].ID != "docs" || enabledA[1].ID != "fetch" {
		t.Fatalf("unexpected resolved order/dedup: %+v", enabledA)
	}
	if fpA != fpB || len(fpA) != 64 || strings.Contains(fpA, "super-secret-token") {
		t.Fatalf("combined fingerprint determinism/safety failed: fpA=%q fpB=%q", fpA, fpB)
	}
	_, fpReordered := resolveEnabledMCPs([]NamedMCP{
		{ID: "fetch", Config: baseStdin},
		{ID: "docs", Config: h2},
	})
	if fpReordered == fpA {
		t.Fatal("combined fingerprint must reflect server ordering")
	}
	_ = enabledB
}
