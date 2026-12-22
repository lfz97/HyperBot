package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"HyperBot/boot"
)

func TestCLIModesAndFlags(t *testing.T) {
	t.Run("default launches TUI", func(t *testing.T) {
		t.Setenv("HYPERBOT_HOME", "")
		t.Setenv("HYPERBOT_LOG_LEVEL", "")

		var got boot.EnvOptions
		called := false
		cmd := newRootCmd(cliRunners{
			runTUI: func(opts boot.EnvOptions) error {
				called = true
				got = opts
				return nil
			},
			runInit:  func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe: func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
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
			t.Setenv("HYPERBOT_HOME", "")
			t.Setenv("HYPERBOT_LOG_LEVEL", "")

			var got boot.EnvOptions
			called := false
			cmd := newRootCmd(cliRunners{
				runTUI: func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
				runInit: func(opts boot.EnvOptions) error {
					called = true
					got = opts
					return nil
				},
				runServe: func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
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
		t.Setenv("HYPERBOT_HOME", "")
		t.Setenv("HYPERBOT_LOG_LEVEL", "")
		t.Setenv("HYPERBOT_ADDR", "")
		t.Setenv("HYPERBOT_TOKEN", "")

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
		})
		cmd.SetArgs([]string{
			"serve",
			"--addr", "0.0.0.0:19000",
			"--token=secret-tok",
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
			Addr:  "0.0.0.0:19000",
			Token: "secret-tok",
		}
		if got != want {
			t.Fatalf("ServeOptions = %+v, want %+v", got, want)
		}
	})
}

func TestViperEnvBindingAndFlagPrecedence(t *testing.T) {
	t.Run("env vars applied when flags omitted", func(t *testing.T) {
		t.Setenv("HYPERBOT_HOME", "/env/home")
		t.Setenv("HYPERBOT_LOG_LEVEL", "error")
		t.Setenv("HYPERBOT_ADDR", "127.0.0.1:28789")
		t.Setenv("HYPERBOT_TOKEN", "env-token")

		var got boot.ServeOptions
		cmd := newRootCmd(cliRunners{
			runTUI:   func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:  func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe: func(opts boot.ServeOptions) error { got = opts; return nil },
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
			Addr:  "127.0.0.1:28789",
			Token: "env-token",
		}
		if got != want {
			t.Fatalf("ServeOptions = %+v, want %+v", got, want)
		}
	})

	t.Run("cli flags override env vars", func(t *testing.T) {
		t.Setenv("HYPERBOT_HOME", "/env/home")
		t.Setenv("HYPERBOT_LOG_LEVEL", "error")
		t.Setenv("HYPERBOT_ADDR", "127.0.0.1:28789")
		t.Setenv("HYPERBOT_TOKEN", "env-token")

		var got boot.ServeOptions
		cmd := newRootCmd(cliRunners{
			runTUI:   func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:  func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe: func(opts boot.ServeOptions) error { got = opts; return nil },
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
			Addr:  "0.0.0.0:18888",
			Token: "env-token",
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
		{"serve", "--unknown-flag"},
		{"serve", "--addr"},
		{"--unknown-global"},
	}
	for _, args := range invalidCases {
		cmd := newRootCmd(cliRunners{
			runTUI:   func(boot.EnvOptions) error { t.Fatalf("unexpected tui for %v", args); return nil },
			runInit:  func(boot.EnvOptions) error { t.Fatalf("unexpected init for %v", args); return nil },
			runServe: func(boot.ServeOptions) error { t.Fatalf("unexpected serve for %v", args); return nil },
		})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("args %v: expected error, got nil", args)
		}
	}

	t.Run("help output lists flags without running command", func(t *testing.T) {
		var out bytes.Buffer
		cmd := newRootCmd(cliRunners{
			runTUI:   func(boot.EnvOptions) error { t.Fatal("unexpected tui"); return nil },
			runInit:  func(boot.EnvOptions) error { t.Fatal("unexpected init"); return nil },
			runServe: func(boot.ServeOptions) error { t.Fatal("unexpected serve"); return nil },
		})
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"serve", "--help"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("serve --help error = %v", err)
		}
		text := out.String()
		for _, want := range []string{"--addr", "--token", "--home", "--log-level"} {
			if !strings.Contains(text, want) {
				t.Errorf("serve --help missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("runner error propagated", func(t *testing.T) {
		wantErr := errors.New("daemon unavailable")
		cmd := newRootCmd(cliRunners{
			runTUI:   func(boot.EnvOptions) error { return wantErr },
			runInit:  func(boot.EnvOptions) error { return nil },
			runServe: func(boot.ServeOptions) error { return nil },
		})
		cmd.SetArgs([]string{})
		if err := cmd.Execute(); !errors.Is(err, wantErr) {
			t.Fatalf("Execute() err = %v, want %v", err, wantErr)
		}
	})
}
