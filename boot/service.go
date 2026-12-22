package boot

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/sysservice"
)

const serviceActionTimeout = 30 * time.Second

// ServiceOptions 控制 HyperBot serve install|uninstall|start|stop|restart|status 的行为。
type ServiceOptions struct {
	ServeOptions
	System bool
}

// ServeService 执行系统服务的注册、卸载、启停、重启或状态查询，并将可读摘要输出到 stdout。
func ServeService(action sysservice.Action, opts ServiceOptions) error {
	return serveServiceTo(os.Stdout, action, opts)
}

func serveServiceTo(w io.Writer, action sysservice.Action, opts ServiceOptions) error {
	ctx, cancel := context.WithTimeout(context.Background(), serviceActionTimeout)
	defer cancel()

	scope := sysservice.DefaultScope()
	if opts.System {
		scope = sysservice.ScopeSystem
	}

	switch action {
	case sysservice.ActionInstall:
		cfg, err := buildServiceConfig(scope, opts.ServeOptions)
		if err != nil {
			return err
		}
		res, err := sysservice.Install(ctx, cfg)
		if err != nil {
			return err
		}
		printInstallResult(w, res, cfg)
		return nil

	case sysservice.ActionUninstall:
		st, err := sysservice.Uninstall(ctx, scope)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "HyperBot service uninstalled (%s, scope=%s, name=%s)\n", st.Backend, st.Scope, st.ServiceName)
		if st.UnitPath != "" {
			fmt.Fprintf(w, "Unit file removed: %s\n", st.UnitPath)
		}
		return nil

	case sysservice.ActionStart:
		st, err := sysservice.Start(ctx, scope)
		if err != nil {
			return err
		}
		printServiceStatus(w, st)
		return nil

	case sysservice.ActionStop:
		st, err := sysservice.Stop(ctx, scope)
		if err != nil {
			return err
		}
		printServiceStatus(w, st)
		return nil

	case sysservice.ActionRestart:
		st, err := sysservice.Restart(ctx, scope)
		if err != nil {
			return err
		}
		printServiceStatus(w, st)
		return nil

	case sysservice.ActionStatus:
		st, err := sysservice.QueryStatus(ctx, scope)
		if err != nil {
			return err
		}
		printServiceStatus(w, st)
		if !st.Installed && scope == sysservice.ScopeUser {
			fmt.Fprintln(w, "Hint: if installed system-wide, re-run with --system.")
		}
		return nil

	default:
		return fmt.Errorf("unsupported service action %q", action)
	}
}

func buildServiceConfig(scope sysservice.Scope, opts ServeOptions) (sysservice.Config, error) {
	effUser, effHome := sysservice.ResolveEffectiveUser(scope)

	var homeDir string
	if strings.TrimSpace(opts.HomeDir) != "" || strings.TrimSpace(os.Getenv(EnvHomeDir)) != "" {
		resolved, err := ResolveHomeDirWith(opts.HomeDir)
		if err != nil {
			return sysservice.Config{}, err
		}
		homeDir = resolved
	} else if effHome != "" {
		homeDir = filepath.Join(effHome, api.DefaultConfigFolder)
	} else {
		resolved, err := ResolveHomeDir()
		if err != nil {
			return sysservice.Config{}, err
		}
		homeDir = resolved
	}
	absHome, err := filepath.Abs(homeDir)
	if err != nil {
		return sysservice.Config{}, fmt.Errorf("resolve absolute home directory: %w", err)
	}

	var workDir string
	if rawWD := strings.TrimSpace(opts.WorkDir); rawWD != "" {
		absWD, err := resolveExistingDir(rawWD)
		if err != nil {
			return sysservice.Config{}, fmt.Errorf("invalid workdir %q: %w", rawWD, err)
		}
		workDir = absWD
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			cwd = absHome
		}
		workDir = cwd
	}

	return sysservice.Config{
		Scope:    scope,
		HomeDir:  absHome,
		WorkDir:  workDir,
		LogsDir:  filepath.Join(absHome, api.DefaultLogsFolder),
		LogLevel: strings.TrimSpace(opts.LogLevel),
		Addr:     strings.TrimSpace(opts.Addr),
		Token:    strings.TrimSpace(opts.Token),
		EnvPath:  os.Getenv("PATH"),
		UserHome: effHome,
		UserName: effUser,
	}.NormalizeForInstall()
}

func resolveExistingDir(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if raw == "~" {
			raw = home
		} else {
			raw = filepath.Join(home, raw[2:])
		}
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	return abs, nil
}

func printInstallResult(w io.Writer, res sysservice.InstallResult, cfg sysservice.Config) {
	fmt.Fprintf(w, "HyperBot service installed and started (%s)\n", res.Backend)
	fmt.Fprintf(w, "  Name:    %s\n", res.ServiceName)
	fmt.Fprintf(w, "  Scope:   %s\n", res.Scope)
	if res.UnitPath != "" {
		fmt.Fprintf(w, "  Unit:    %s\n", res.UnitPath)
	}
	fmt.Fprintf(w, "  Binary:  %s\n", cfg.Executable)
	fmt.Fprintf(w, "  Home:    %s\n", cfg.HomeDir)
	fmt.Fprintf(w, "  WorkDir: %s\n", cfg.WorkDir)
	fmt.Fprintf(w, "  State:   %s\n", res.State)
	for _, note := range res.Notes {
		fmt.Fprintln(w, note)
	}
}

func printServiceStatus(w io.Writer, st sysservice.Status) {
	fmt.Fprintf(w, "Service:   %s (%s, scope=%s)\n", st.ServiceName, st.Backend, st.Scope)
	if st.UnitPath != "" {
		fmt.Fprintf(w, "Unit:      %s\n", st.UnitPath)
	}
	fmt.Fprintf(w, "Installed: %t\n", st.Installed)
	fmt.Fprintf(w, "Enabled:   %t\n", st.Enabled)
	fmt.Fprintf(w, "Running:   %t\n", st.Running)
	fmt.Fprintf(w, "State:     %s\n", st.State)
	if st.Detail != "" {
		fmt.Fprintf(w, "Detail:    %s\n", st.Detail)
	}
}
