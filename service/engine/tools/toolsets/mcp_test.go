package toolsets

import (
	"HyperBot/service/engine/config"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type fingerprinted interface {
	ConfigFingerprint() string
}

func fingerprintOf(t *testing.T, ts tool.ToolSet) string {
	t.Helper()
	t.Cleanup(func() { _ = ts.Close() })
	fp, ok := ts.(fingerprinted)
	if !ok {
		t.Fatalf("%T does not implement ConfigFingerprint()", ts)
	}
	return fp.ConfigFingerprint()
}

func TestHttpMCPConfigFingerprint(t *testing.T) {
	base := config.HttpMCP{
		Enabled:     true,
		Name:        "docs",
		Type:        config.Streamable_HTTP,
		Endpoint:    "http://127.0.0.1:8080/mcp",
		Headers:     map[string]string{"Authorization": "Bearer a", "X-Env": "dev"},
		Description: "docs server",
		Timeout:     0,
	}
	baseFP := fingerprintOf(t, HttpMCP(base))

	// 不同插入顺序的 map 与等效默认超时 (0 == 120) 应产出相同指纹。
	equiv := base
	equiv.Timeout = 120
	equiv.Headers = map[string]string{"X-Env": "dev", "Authorization": "Bearer a"}
	if got := fingerprintOf(t, HttpMCP(equiv)); got != baseFP {
		t.Fatalf("equivalent config fingerprint mismatch:\ngot:  %s\nwant: %s", got, baseFP)
	}

	// nil headers 与 empty map 应等价。
	nilHeaders := config.HttpMCP{Name: "docs", Type: config.SSE, Endpoint: "http://127.0.0.1:8080/sse"}
	emptyHeaders := nilHeaders
	emptyHeaders.Headers = map[string]string{}
	if fingerprintOf(t, HttpMCP(nilHeaders)) != fingerprintOf(t, HttpMCP(emptyHeaders)) {
		t.Fatal("nil and empty headers should produce identical fingerprints")
	}

	// 任一有效字段变更都必须改变指纹。
	mutations := []struct {
		name string
		edit func(*config.HttpMCP)
	}{
		{"name", func(c *config.HttpMCP) { c.Name = "docs2" }},
		{"type", func(c *config.HttpMCP) { c.Type = config.SSE }},
		{"endpoint", func(c *config.HttpMCP) { c.Endpoint = "http://127.0.0.1:9090/mcp" }},
		{"headers", func(c *config.HttpMCP) { c.Headers = map[string]string{"Authorization": "Bearer b", "X-Env": "dev"} }},
		{"description", func(c *config.HttpMCP) { c.Description = "updated" }},
		{"timeout", func(c *config.HttpMCP) { c.Timeout = 300 }},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			cfg := base
			m.edit(&cfg)
			if got := fingerprintOf(t, HttpMCP(cfg)); got == baseFP {
				t.Fatalf("mutating %s did not change fingerprint", m.name)
			}
		})
	}
}

func TestStdinMCPConfigFingerprint(t *testing.T) {
	base := config.StdinMCP{
		Enabled:     true,
		Name:        "fetch",
		Command:     "uvx",
		Args:        []string{"mcp-server-fetch", "--port", "0"},
		Description: "fetch server",
		Timeout:     0,
	}
	baseFP := fingerprintOf(t, StdinMCP(base))

	// 默认超时 0 与 120 等价。
	equiv := base
	equiv.Timeout = 120
	if got := fingerprintOf(t, StdinMCP(equiv)); got != baseFP {
		t.Fatalf("equivalent timeout fingerprint mismatch:\ngot:  %s\nwant: %s", got, baseFP)
	}

	// nil args 与 empty slice 等价。
	nilArgs := config.StdinMCP{Name: "fetch", Command: "uvx"}
	emptyArgs := nilArgs
	emptyArgs.Args = []string{}
	if fingerprintOf(t, StdinMCP(nilArgs)) != fingerprintOf(t, StdinMCP(emptyArgs)) {
		t.Fatal("nil and empty args should produce identical fingerprints")
	}

	mutations := []struct {
		name string
		edit func(*config.StdinMCP)
	}{
		{"name", func(c *config.StdinMCP) { c.Name = "fetch2" }},
		{"command", func(c *config.StdinMCP) { c.Command = "npx" }},
		{"args", func(c *config.StdinMCP) { c.Args = []string{"mcp-server-fetch", "--port", "1"} }},
		{"description", func(c *config.StdinMCP) { c.Description = "updated" }},
		{"timeout", func(c *config.StdinMCP) { c.Timeout = 45 }},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			cfg := base
			m.edit(&cfg)
			if got := fingerprintOf(t, StdinMCP(cfg)); got == baseFP {
				t.Fatalf("mutating %s did not change fingerprint", m.name)
			}
		})
	}
}

func TestHttpAndStdinWithSameNameHaveDifferentFingerprints(t *testing.T) {
	httpFP := fingerprintOf(t, HttpMCP(config.HttpMCP{Name: "shared"}))
	stdinFP := fingerprintOf(t, StdinMCP(config.StdinMCP{Name: "shared"}))
	if httpFP == stdinFP {
		t.Fatal("HttpMCP and StdinMCP with the same name must produce distinct fingerprints")
	}
}
