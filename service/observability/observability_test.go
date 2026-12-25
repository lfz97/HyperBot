package observability

import "testing"

func TestNewService(t *testing.T) {
	if got := New(ServiceType("unknown"), "pk", "sk", "https://example.com", false); got != nil {
		t.Fatalf("New(unknown) = %#v, want nil", got)
	}

	svc := New(ServiceTypeLangfuse, "pk-123", "sk-456", "https://langfuse.example.com", true)
	if svc == nil {
		t.Fatal("New(ServiceTypeLangfuse) returned nil")
	}

	lfSvc, ok := svc.(*langfuse)
	if !ok {
		t.Fatalf("New(ServiceTypeLangfuse) type = %T, want *langfuse", svc)
	}
	if lfSvc.publicKey != "pk-123" || lfSvc.secretKey != "sk-456" || lfSvc.host != "https://langfuse.example.com" || !lfSvc.insecure {
		t.Fatalf("unexpected langfuse config: %+v", lfSvc)
	}

	if err := svc.Stop(); err != nil {
		t.Fatalf("Stop() before Start() returned error: %v", err)
	}
}
