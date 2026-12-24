package api

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestResolveBuildInfoAndString(t *testing.T) {
	t.Run("explicit release tag includes all metadata", func(t *testing.T) {
		got := resolveBuildInfo("v5.0.0", "abc1234", "2026-12-24T10:00:00Z", "go1.26.4", "linux/amd64", nil)
		want := BuildInfo{
			Version:   "v5.0.0",
			Commit:    "abc1234",
			BuildTime: "2026-12-24T10:00:00Z",
			GoVersion: "go1.26.4",
			Platform:  "linux/amd64",
		}
		if got != want {
			t.Fatalf("resolveBuildInfo = %+v, want %+v", got, want)
		}
		wantStr := "v5.0.0 (abc1234, 2026-12-24T10:00:00Z, go1.26.4, linux/amd64)"
		if got.String() != wantStr {
			t.Fatalf("String() = %q, want %q", got.String(), wantStr)
		}
	})

	t.Run("git describe version skips duplicate commit", func(t *testing.T) {
		got := resolveBuildInfo("v4.0.0-55-g938bb52", "938bb52", "2026-12-24T10:00:00Z", "go1.26.4", "linux/amd64", nil)
		wantStr := "v4.0.0-55-g938bb52 (2026-12-24T10:00:00Z, go1.26.4, linux/amd64)"
		if got.String() != wantStr {
			t.Fatalf("String() = %q, want %q", got.String(), wantStr)
		}
		dirty := resolveBuildInfo("v4.0.0-55-g938bb52-dirty", "938bb52-dirty", "", "", "", nil)
		if dirty.String() != "v4.0.0-55-g938bb52-dirty" {
			t.Fatalf("dirty String() = %q, want bare version", dirty.String())
		}
	})

	t.Run("debug build info VCS fallback", func(t *testing.T) {
		bi := &debug.BuildInfo{
			GoVersion: "go1.26.4",
			Main:      debug.Module{Version: "v5.0.1"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "1234567890abcdef"},
				{Key: "vcs.modified", Value: "true"},
				{Key: "vcs.time", Value: "2026-12-24T09:30:00Z"},
			},
		}
		got := resolveBuildInfo("dev", "", "", "", "darwin/arm64", bi)
		if got.Version != "v5.0.1" || got.Commit != "1234567-dirty" || got.BuildTime != "2026-12-24T09:30:00Z" || got.GoVersion != "go1.26.4" || got.Platform != "darwin/arm64" {
			t.Fatalf("unexpected fallback BuildInfo: %+v", got)
		}
		wantStr := "v5.0.1 (1234567-dirty, 2026-12-24T09:30:00Z, go1.26.4, darwin/arm64)"
		if got.String() != wantStr {
			t.Fatalf("String() = %q, want %q", got.String(), wantStr)
		}
	})

	t.Run("bare dev fallback with nil build info", func(t *testing.T) {
		got := resolveBuildInfo("", "", "", "", "", nil)
		if got.Version != "dev" || got.String() != "dev" {
			t.Fatalf("got = %+v (%q), want dev", got, got.String())
		}
		if (BuildInfo{}).String() != "dev" {
			t.Fatalf("zero BuildInfo.String() = %q, want dev", (BuildInfo{}).String())
		}
	})

	t.Run("CurrentBuildInfo populates runtime fields", func(t *testing.T) {
		got := CurrentBuildInfo()
		if strings.TrimSpace(got.Version) == "" || strings.TrimSpace(got.GoVersion) == "" || strings.TrimSpace(got.Platform) == "" {
			t.Fatalf("CurrentBuildInfo() missing required fields: %+v", got)
		}
	})
}
