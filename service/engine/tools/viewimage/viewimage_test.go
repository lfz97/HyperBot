package viewimage

import (
	"context"
	"testing"
)

func TestDeclaration(t *testing.T) {
	decl := New().Declaration()
	if decl == nil {
		t.Fatal("Declaration() = nil")
	}
	if decl.Name != ToolName {
		t.Fatalf("name=%q, want %q", decl.Name, ToolName)
	}
	if decl.InputSchema == nil || decl.InputSchema.Type != "object" {
		t.Fatalf("input schema=%+v, want object", decl.InputSchema)
	}
	if !contains(decl.InputSchema.Required, "paths") {
		t.Fatalf("required=%v, want paths", decl.InputSchema.Required)
	}
	paths := decl.InputSchema.Properties["paths"]
	if paths == nil || paths.Type != "array" || paths.Items == nil || paths.Items.Type != "string" {
		t.Fatalf("paths schema=%+v, want string array", paths)
	}
	detail := decl.InputSchema.Properties["detail"]
	if detail == nil || len(detail.Enum) != 3 {
		t.Fatalf("detail schema=%+v, want 3 enum values", detail)
	}
}

func TestCallReportsEngineOwnership(t *testing.T) {
	if _, err := New().Call(context.Background(), []byte(`{"paths":["x.png"]}`)); err == nil {
		t.Fatal("Call() must fail because view is executed by the engine")
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
