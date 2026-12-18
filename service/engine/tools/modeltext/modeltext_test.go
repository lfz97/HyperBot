package modeltext

import "testing"

func TestSize(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"empty", "", 2},
		{"ascii", "hello\n", 9},
		{"chinese", "中文", 8},
		{"invalid", "\xB4\xB4", 14},
		{"nul", "\x00\x00", 14},
	}
	for _, tc := range cases {
		if got := Size(tc.in); got != tc.want {
			t.Errorf("%s: Size(%q) = %d, want %d", tc.name, tc.in, got, tc.want)
		}
	}
	for _, s := range []string{"a\nb", "\xB4", "\x00\x00\x00", "中文"} {
		if Size(s) < len(s)+2 {
			t.Errorf("Size(%q) = %d, smaller than raw %d", s, Size(s), len(s))
		}
	}
}

func TestTrimPartialRune(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"clean ascii", "abc", "abc"},
		{"clean chinese", "中", "中"},
		{"split rune", string([]byte{0xE4, 0xB8}), ""},
		{"split then clean", "a\xe4\xb8", "a"},
		{"invalid bytes kept", "\xB4\xB4", "\xB4\xB4"},
		{"invalid rune dropped", "\xE4\xB8\xB4\xB4", ""},
	}
	for _, tc := range cases {
		if got := string(TrimPartialRune([]byte(tc.in))); got != tc.want {
			t.Errorf("%s: TrimPartialRune(% x) = % x, want % x", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestTrimPartialRuneNonEmpty(t *testing.T) {
	split := []byte{0xE4, 0xB8}
	if got := TrimPartialRuneNonEmpty(split); string(got) != string(split) {
		t.Errorf("split only: got % x, want % x", got, split)
	}
	if got := TrimPartialRuneNonEmpty([]byte("a\xe4\xb8")); string(got) != "a" {
		t.Errorf("split after ascii: got %q, want %q", got, "a")
	}
	if got := TrimPartialRuneNonEmpty(nil); len(got) != 0 {
		t.Errorf("empty: got % x, want empty", got)
	}
}

func TestShrinkToBudget(t *testing.T) {
	if got := ShrinkToBudget("1 | ", nil, 64); got != "1 | " {
		t.Errorf("empty raw: got %q, want %q", got, "1 | ")
	}
	raw := []byte("中文测试数据abcdef0123456789中文测试数据abcdef0123456789")
	got := ShrinkToBudget("1 | ", raw, 32)
	if Size(got) > 32 {
		t.Errorf("ShrinkToBudget exceeded budget: Size(%q)=%d > 32", got, Size(got))
	}
	if len(got) <= len("1 | ") {
		t.Errorf("ShrinkToBudget returned empty payload: %q", got)
	}
}
