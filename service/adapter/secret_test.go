package adapter

import "testing"

func TestResolveSecretAndEnvRef(t *testing.T) {
	t.Setenv("TEST_QQ_SECRET", "  env-secret-value  ")
	if got := ResolveSecret("literal-secret"); got != "literal-secret" {
		t.Fatalf("ResolveSecret literal = %q", got)
	}
	if got := ResolveSecret(" ${TEST_QQ_SECRET} "); got != "env-secret-value" {
		t.Fatalf("ResolveSecret env = %q", got)
	}
	if got := ResolveSecret("${MISSING_ENV_FOR_TEST}"); got != "" {
		t.Fatalf("ResolveSecret missing env = %q, want empty", got)
	}

	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"${FOO_1}", true},
		{"  ${_BAR}  ", true},
		{"${1BAD}", false},
		{"${}", false},
		{"literal-secret", false},
		{"$FOO", false},
	} {
		if got := IsSecretEnvRef(tc.raw); got != tc.want {
			t.Errorf("IsSecretEnvRef(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}
