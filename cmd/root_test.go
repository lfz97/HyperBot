package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"HyperBot/boot"
	"HyperBot/service/api"
	"HyperBot/service/sysservice"
)

func TestCLIModesAndFlags(t *testing.T) {
	t.Run("default launches TUI", func(t *testing.T) {
		t.Setenv(boot.EnvHomeDir, "")
		t.Setenv(boot.EnvLogLevel, "")

		var got boot.EnvOptions
		called := false
		cmd := newRootCmd(cliRunners{
			runTUI: func(opts boot.EnvOptions) error {
				called = true
				got = opts
				return nil
			},
			runInit:    func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe:   func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
			runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
		})
		cmd.SetArgs([]string{})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if !called {
			t.Fatal("expected runTUI to be called")
		}
		if got != (boot.EnvOptions{}) {
			t.Fatalf("EnvOptions = %+v, want empty", got)
		}
	})

	t.Run("init and onboard alias", func(t *testing.T) {
		for _, sub := range []string{"init", "onboard"} {
			t.Setenv(boot.EnvHomeDir, "")
			t.Setenv(boot.EnvLogLevel, "")

			var got boot.EnvOptions
			called := false
			cmd := newRootCmd(cliRunners{
				runTUI: func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
				runInit: func(opts boot.EnvOptions) error {
					called = true
					got = opts
					return nil
				},
				runServe:   func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
				runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
			})
			cmd.SetArgs([]string{sub, "--home", " /tmp/hb-init ", "--log-level", "warn"})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("%s Execute() error = %v", sub, err)
			}
			if !called {
				t.Fatalf("%s: expected runInit to be called", sub)
			}
			if got.HomeDir != "/tmp/hb-init" || got.LogLevel != "warn" {
				t.Fatalf("%s EnvOptions = %+v", sub, got)
			}
		}
	})

	t.Run("serve explicit flags", func(t *testing.T) {
		t.Setenv(boot.EnvHomeDir, "")
		t.Setenv(boot.EnvLogLevel, "")
		t.Setenv(boot.EnvAddr, "")
		t.Setenv(boot.EnvToken, "")
		t.Setenv(boot.EnvWorkDir, "")

		var got boot.ServeOptions
		called := false
		cmd := newRootCmd(cliRunners{
			runTUI:  func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit: func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe: func(opts boot.ServeOptions) error {
				called = true
				got = opts
				return nil
			},
			runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
		})
		cmd.SetArgs([]string{
			"serve",
			"--addr", "0.0.0.0:19000",
			"--token=secret-tok",
			"--workdir", "/srv/workspace",
			"--home", "/var/lib/hyperbot",
			"--log-level", "info",
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if !called {
			t.Fatal("expected runServe to be called")
		}
		want := boot.ServeOptions{
			EnvOptions: boot.EnvOptions{
				HomeDir:  "/var/lib/hyperbot",
				LogLevel: "info",
			},
			Addr:    "0.0.0.0:19000",
			Token:   "secret-tok",
			WorkDir: "/srv/workspace",
		}
		if got != want {
			t.Fatalf("ServeOptions = %+v, want %+v", got, want)
		}
	})
}

func TestServeServiceSubcommands(t *testing.T) {
	t.Run("serve install forwards flags and env fallback", func(t *testing.T) {
		t.Setenv(boot.EnvHomeDir, "/env/home")
		t.Setenv(boot.EnvLogLevel, "warn")
		t.Setenv(boot.EnvAddr, "127.0.0.1:28789")
		t.Setenv(boot.EnvToken, "env-token")
		t.Setenv(boot.EnvWorkDir, "/env/work")

		var gotAction sysservice.Action
		var gotOpts boot.ServiceOptions
		cmd := newRootCmd(cliRunners{
			runTUI:   func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:  func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe: func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
			runService: func(action sysservice.Action, opts boot.ServiceOptions) error {
				gotAction = action
				gotOpts = opts
				return nil
			},
		})
		cmd.SetArgs([]string{"serve", "install", "--system", "--addr", "0.0.0.0:18790", "--workdir", "/cli/work"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		want := boot.ServiceOptions{
			ServeOptions: boot.ServeOptions{
				EnvOptions: boot.EnvOptions{
					HomeDir:  "/env/home",
					LogLevel: "warn",
				},
				Addr:    "0.0.0.0:18790",
				Token:   "env-token",
				WorkDir: "/cli/work",
			},
			System: true,
		}
		if gotAction != sysservice.ActionInstall || gotOpts != want {
			t.Fatalf("got (%q, %+v), want (%q, %+v)", gotAction, gotOpts, sysservice.ActionInstall, want)
		}
	})

	t.Run("lifecycle actions dispatch correctly", func(t *testing.T) {
		cases := []struct {
			sub    string
			action sysservice.Action
			system bool
		}{
			{"uninstall", sysservice.ActionUninstall, false},
			{"start", sysservice.ActionStart, true},
			{"stop", sysservice.ActionStop, false},
			{"restart", sysservice.ActionRestart, true},
			{"status", sysservice.ActionStatus, false},
		}
		for _, tc := range cases {
			var gotAction sysservice.Action
			var gotSystem bool
			cmd := newRootCmd(cliRunners{
				runTUI:   func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
				runInit:  func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
				runServe: func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
				runService: func(action sysservice.Action, opts boot.ServiceOptions) error {
					gotAction = action
					gotSystem = opts.System
					return nil
				},
			})
			args := []string{"serve", tc.sub}
			if tc.system {
				args = append(args, "--system")
			}
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("serve %s error = %v", tc.sub, err)
			}
			if gotAction != tc.action || gotSystem != tc.system {
				t.Fatalf("serve %s got (%q, system=%t), want (%q, system=%t)", tc.sub, gotAction, gotSystem, tc.action, tc.system)
			}
		}
	})
}

func TestViperEnvBindingAndFlagPrecedence(t *testing.T) {
	t.Run("env vars applied when flags omitted", func(t *testing.T) {
		t.Setenv(boot.EnvHomeDir, "/env/home")
		t.Setenv(boot.EnvLogLevel, "error")
		t.Setenv(boot.EnvAddr, "127.0.0.1:28789")
		t.Setenv(boot.EnvToken, "env-token")
		t.Setenv(boot.EnvWorkDir, "/env/ws")

		var got boot.ServeOptions
		cmd := newRootCmd(cliRunners{
			runTUI:     func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:    func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe:   func(opts boot.ServeOptions) error { got = opts; return nil },
			runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
		})
		cmd.SetArgs([]string{"serve"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		want := boot.ServeOptions{
			EnvOptions: boot.EnvOptions{
				HomeDir:  "/env/home",
				LogLevel: "error",
			},
			Addr:    "127.0.0.1:28789",
			Token:   "env-token",
			WorkDir: "/env/ws",
		}
		if got != want {
			t.Fatalf("ServeOptions = %+v, want %+v", got, want)
		}
	})

	t.Run("cli flags override env vars", func(t *testing.T) {
		t.Setenv(boot.EnvHomeDir, "/env/home")
		t.Setenv(boot.EnvLogLevel, "error")
		t.Setenv(boot.EnvAddr, "127.0.0.1:28789")
		t.Setenv(boot.EnvToken, "env-token")
		t.Setenv(boot.EnvWorkDir, "/env/ws")

		var got boot.ServeOptions
		cmd := newRootCmd(cliRunners{
			runTUI:     func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:    func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe:   func(opts boot.ServeOptions) error { got = opts; return nil },
			runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
		})
		cmd.SetArgs([]string{
			"--home", "/cli/home",
			"serve",
			"--addr", "0.0.0.0:18888",
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		want := boot.ServeOptions{
			EnvOptions: boot.EnvOptions{
				HomeDir:  "/cli/home",
				LogLevel: "error",
			},
			Addr:    "0.0.0.0:18888",
			Token:   "env-token",
			WorkDir: "/env/ws",
		}
		if got != want {
			t.Fatalf("ServeOptions = %+v, want %+v", got, want)
		}
	})
}

func TestCLIValidationHelpAndErrorPropagation(t *testing.T) {
	invalidCases := [][]string{
		{"unknown-cmd"},
		{"init", "extra"},
		{"serve", "extra"},
		{"serve", "install", "extra"},
		{"serve", "status", "--addr", ":8080"},
		{"serve", "--unknown-flag"},
		{"serve", "--addr"},
		{"--unknown-global"},
	}
	for _, args := range invalidCases {
		cmd := newRootCmd(cliRunners{
			runTUI:   func(boot.EnvOptions) error { t.Fatalf("unexpected tui for %v", args); return nil },
			runInit:  func(boot.EnvOptions) error { t.Fatalf("unexpected init for %v", args); return nil },
			runServe: func(boot.ServeOptions) error { t.Fatalf("unexpected serve for %v", args); return nil },
			runService: func(sysservice.Action, boot.ServiceOptions) error {
				t.Fatalf("unexpected service for %v", args)
				return nil
			},
		})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("args %v: expected error, got nil", args)
		}
	}

	t.Run("help output lists flags and service subcommands without running command", func(t *testing.T) {
		var out bytes.Buffer
		cmd := newRootCmd(cliRunners{
			runTUI:     func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:    func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe:   func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
			runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
		})
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"serve", "--help"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("serve --help error = %v", err)
		}
		text := out.String()
		for _, want := range []string{
			"--addr", "--token", "--workdir", "--home", "--log-level",
			"HYPERBOT_ADDR", "HYPERBOT_TOKEN", "HYPERBOT_WORKDIR", "HYPERBOT_HOME", "HYPERBOT_LOG_LEVEL",
			"install", "uninstall", "start", "stop", "restart", "status",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("serve --help missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("runner error propagated", func(t *testing.T) {
		wantErr := errors.New("daemon unavailable")
		cmd := newRootCmd(cliRunners{
			runTUI:     func(boot.EnvOptions) error { return wantErr },
			runInit:    func(boot.EnvOptions) error { return nil },
			runServe:   func(boot.ServeOptions) error { return nil },
			runService: func(sysservice.Action, boot.ServiceOptions) error { return nil },
		})
		cmd.SetArgs([]string{})
		if err := cmd.Execute(); !errors.Is(err, wantErr) {
			t.Fatalf("Execute() err = %v, want %v", err, wantErr)
		}
	})
}

func TestCLIVersionFlag(t *testing.T) {
	want := "HyperBot " + api.CurrentBuildInfo().String() + "\n"
	for _, flag := range []string{"--version", "-v"} {
		t.Run(flag, func(t *testing.T) {
			var out bytes.Buffer
			cmd := newRootCmd(cliRunners{
				runTUI:     func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
				runInit:    func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
				runServe:   func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
				runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
			})
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{flag})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("%s Execute() error = %v", flag, err)
			}
			if out.String() != want {
				t.Fatalf("%s output = %q, want %q", flag, out.String(), want)
			}
		})
	}

	t.Run("root help lists --version", func(t *testing.T) {
		var out bytes.Buffer
		cmd := newRootCmd(cliRunners{
			runTUI:     func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:    func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe:   func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
			runService: func(sysservice.Action, boot.ServiceOptions) error { t.Fatal("unexpected service"); return nil },
		})
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--help"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("--help error = %v", err)
		}
		if !strings.Contains(out.String(), "--version") {
			t.Fatalf("--help missing --version:\n%s", out.String())
		}
	})
}
