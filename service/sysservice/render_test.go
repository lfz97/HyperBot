package sysservice

import (
	"encoding/xml"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestBuildServeArgs(t *testing.T) {
	got := BuildServeArgs(Config{
		HomeDir:  "/home/alice/.hyperbot",
		WorkDir:  "/home/alice/projects",
		LogLevel: "info",
		Addr:     "127.0.0.1:18789",
		Token:    "tok-1",
	})
	want := []string{
		"serve",
		"--home", "/home/alice/.hyperbot",
		"--workdir", "/home/alice/projects",
		"--log-level", "info",
		"--addr", "127.0.0.1:18789",
		"--token", "tok-1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BuildServeArgs = %#v, want %#v", got, want)
	}

	minimal := BuildServeArgs(Config{
		HomeDir: "/home/alice/.hyperbot",
		WorkDir: "/home/alice",
	})
	wantMin := []string{"serve", "--home", "/home/alice/.hyperbot", "--workdir", "/home/alice"}
	if !reflect.DeepEqual(minimal, wantMin) {
		t.Fatalf("minimal BuildServeArgs = %#v, want %#v", minimal, wantMin)
	}
}

func TestRenderSystemdUnitUserAndSystem(t *testing.T) {
	t.Run("user scope with spaces and percent escaping", func(t *testing.T) {
		unit, err := RenderSystemdUnit(Config{
			Scope:      ScopeUser,
			Executable: `/opt/My Apps/HyperBot`,
			HomeDir:    `/home/alice/100%data/.hyperbot`,
			WorkDir:    `/home/alice/work dir`,
			UserHome:   `/home/alice`,
			EnvPath:    `/usr/local/bin:/usr/bin`,
		})
		if err != nil {
			t.Fatalf("RenderSystemdUnit: %v", err)
		}
		for _, want := range []string{
			"Type=simple",
			`WorkingDirectory="/home/alice/work dir"`,
			`ExecStart="/opt/My Apps/HyperBot" "serve" "--home" "/home/alice/100%%data/.hyperbot" "--workdir" "/home/alice/work dir"`,
			"Restart=on-failure",
			`Environment="HOME=/home/alice"`,
			`Environment="PATH=/usr/local/bin:/usr/bin"`,
			"WantedBy=default.target",
		} {
			if !strings.Contains(unit, want) {
				t.Errorf("unit missing %q:\n%s", want, unit)
			}
		}
		if strings.Contains(unit, "\nUser=") {
			t.Errorf("user-scope unit must not set User=:\n%s", unit)
		}
	})

	t.Run("system scope sets User and multi-user.target", func(t *testing.T) {
		unit, err := RenderSystemdUnit(Config{
			Scope:      ScopeSystem,
			Executable: "/usr/local/bin/HyperBot",
			HomeDir:    "/home/alice/.hyperbot",
			WorkDir:    "/home/alice",
			UserHome:   "/home/alice",
			UserName:   "alice",
		})
		if err != nil {
			t.Fatalf("RenderSystemdUnit: %v", err)
		}
		for _, want := range []string{
			"User=alice",
			"WantedBy=multi-user.target",
		} {
			if !strings.Contains(unit, want) {
				t.Errorf("system unit missing %q:\n%s", want, unit)
			}
		}
	})

	userPath, err := SystemdUnitPath(ScopeUser, "/home/alice")
	if err != nil || userPath != filepath.Join("/home/alice", ".config", "systemd", "user", DefaultLinuxUnitName) {
		t.Fatalf("SystemdUnitPath(user) = (%q, %v)", userPath, err)
	}
	sysPath, err := SystemdUnitPath(ScopeSystem, "")
	if err != nil || sysPath != filepath.Join("/etc/systemd/system", DefaultLinuxUnitName) {
		t.Fatalf("SystemdUnitPath(system) = (%q, %v)", sysPath, err)
	}
}

func TestRenderLaunchdPlistValidXMLAndPaths(t *testing.T) {
	plist, err := RenderLaunchdPlist(Config{
		Scope:      ScopeSystem,
		Executable: "/Applications/HyperBot & Co/HyperBot",
		HomeDir:    "/Users/alice/.hyperbot",
		WorkDir:    "/Users/alice/workspace",
		LogsDir:    "/Users/alice/.hyperbot/logs",
		UserHome:   "/Users/alice",
		UserName:   "alice",
		EnvPath:    "/custom/bin:/usr/bin",
		Addr:       "127.0.0.1:18789",
	})
	if err != nil {
		t.Fatalf("RenderLaunchdPlist: %v", err)
	}

	// Verify well-formed XML (all special characters escaped).
	var parsed any
	if err := xml.Unmarshal([]byte(plist), &parsed); err != nil {
		t.Fatalf("rendered plist is not valid XML: %v\n%s", err, plist)
	}

	for _, want := range []string{
		"<string>" + DefaultDarwinLabel + "</string>",
		"<string>/Applications/HyperBot &amp; Co/HyperBot</string>",
		"<key>UserName</key>\n  <string>alice</string>",
		"<key>WorkingDirectory</key>\n  <string>/Users/alice/workspace</string>",
		"<key>RunAtLoad</key>\n  <true/>",
		"<key>SuccessfulExit</key>\n    <false/>",
		"/opt/homebrew/bin",
		"/custom/bin",
		filepath.Join("/Users/alice/.hyperbot/logs", "launchd.stderr.log"),
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q:\n%s", want, plist)
		}
	}

	agentPath, err := LaunchdPlistPath(ScopeUser, "/Users/alice")
	if err != nil || agentPath != filepath.Join("/Users/alice", "Library", "LaunchAgents", DefaultDarwinLabel+".plist") {
		t.Fatalf("LaunchdPlistPath(user) = (%q, %v)", agentPath, err)
	}
	daemonPath, err := LaunchdPlistPath(ScopeSystem, "")
	if err != nil || daemonPath != filepath.Join("/Library/LaunchDaemons", DefaultDarwinLabel+".plist") {
		t.Fatalf("LaunchdPlistPath(system) = (%q, %v)", daemonPath, err)
	}
}

func TestIsLikelyTempGoRunBinary(t *testing.T) {
	if !IsLikelyTempGoRunBinary("/tmp/go-build123456/b001/exe/cmd") {
		t.Fatal("expected go-build path to be flagged")
	}
	if IsLikelyTempGoRunBinary("/usr/local/bin/HyperBot") {
		t.Fatal("permanent binary must not be flagged")
	}
}
