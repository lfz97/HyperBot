package main

import (
	"fmt"
	"strings"

	"HyperBot/boot"
	"HyperBot/service/api"
	"HyperBot/service/sysservice"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

type cliRunners struct {
	runTUI     func(boot.EnvOptions) error
	runInit    func(boot.EnvOptions) error
	runServe   func(boot.ServeOptions) error
	runService func(sysservice.Action, boot.ServiceOptions) error
}

func defaultRunners() cliRunners {
	return cliRunners{
		runTUI:     boot.TUI,
		runInit:    boot.Init,
		runServe:   boot.Serve,
		runService: boot.ServeService,
	}
}

func mustBindEnv(v *viper.Viper, key, envVar string) {
	if err := v.BindEnv(key, envVar); err != nil {
		panic(fmt.Sprintf("bind env %q -> %q: %v", key, envVar, err))
	}
}

func newViper() *viper.Viper {
	v := viper.New()
	mustBindEnv(v, "home", boot.EnvHomeDir)
	mustBindEnv(v, "log-level", boot.EnvLogLevel)
	mustBindEnv(v, "addr", boot.EnvAddr)
	mustBindEnv(v, "token", boot.EnvToken)
	mustBindEnv(v, "workdir", boot.EnvWorkDir)
	return v
}

func mustBindFlag(v *viper.Viper, key string, flag *pflag.Flag) {
	if err := v.BindPFlag(key, flag); err != nil {
		panic(fmt.Sprintf("bind flag %q: %v", key, err))
	}
}

func resolveEnvOptions(v *viper.Viper) boot.EnvOptions {
	return boot.EnvOptions{
		HomeDir:  strings.TrimSpace(v.GetString("home")),
		LogLevel: strings.TrimSpace(v.GetString("log-level")),
	}
}

func flagOrEnvString(cmd *cobra.Command, v *viper.Viper, name string) string {
	if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
		return strings.TrimSpace(f.Value.String())
	}
	return strings.TrimSpace(v.GetString(name))
}

func newRootCmd(runners cliRunners) *cobra.Command {
	v := newViper()

	rootCmd := &cobra.Command{
		Use:           "HyperBot",
		Short:         "HyperBot AI agent TUI client and resident daemon",
		Long:          "HyperBot is an AI agent workbench. Run without subcommands to attach the interactive TUI client to a running 'HyperBot serve' daemon.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runners.runTUI(resolveEnvOptions(v))
		},
	}
	rootCmd.Version = api.CurrentBuildInfo().String()
	rootCmd.SetVersionTemplate("{{.Name}} {{.Version}}\n")
	rootCmd.CompletionOptions.HiddenDefaultCmd = true
	rootCmd.PersistentFlags().String("home", "", "Override data/config root directory (env: "+boot.EnvHomeDir+", default: ~/.hyperbot)")
	rootCmd.PersistentFlags().String("log-level", "", "Override log level: debug, info, warn, error (env: "+boot.EnvLogLevel+", default: debug)")
	mustBindFlag(v, "home", rootCmd.PersistentFlags().Lookup("home"))
	mustBindFlag(v, "log-level", rootCmd.PersistentFlags().Lookup("log-level"))

	initCmd := &cobra.Command{
		Use:     "init",
		Aliases: []string{"onboard"},
		Short:   "Interactive first-time setup wizard (model, optional IM channel, adapters/http/config.json & adapters/im/im.db)",
		Args:    cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runners.runInit(resolveEnvOptions(v))
		},
	}

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start resident HyperBot daemon (Gateway + HTTP/SSE + Scheduler + IM adapters)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runners.runServe(boot.ServeOptions{
				EnvOptions: resolveEnvOptions(v),
				Addr:       strings.TrimSpace(v.GetString("addr")),
				Token:      strings.TrimSpace(v.GetString("token")),
				WorkDir:    strings.TrimSpace(v.GetString("workdir")),
			})
		},
	}
	serveCmd.Flags().String("addr", "", "Override HTTP/SSE listen address (env: "+boot.EnvAddr+", overrides adapters/http/config.json)")
	serveCmd.Flags().String("token", "", "Override Bearer token (env: "+boot.EnvToken+", overrides adapters/http/config.json)")
	serveCmd.Flags().String("workdir", "", "Override daemon working directory (env: "+boot.EnvWorkDir+", default: current directory)")
	mustBindFlag(v, "addr", serveCmd.Flags().Lookup("addr"))
	mustBindFlag(v, "token", serveCmd.Flags().Lookup("token"))
	mustBindFlag(v, "workdir", serveCmd.Flags().Lookup("workdir"))

	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Register and start HyperBot daemon as an OS service (systemd / launchd / Windows Service)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			systemScope, _ := cmd.Flags().GetBool("system")
			return runners.runService(sysservice.ActionInstall, boot.ServiceOptions{
				ServeOptions: boot.ServeOptions{
					EnvOptions: resolveEnvOptions(v),
					Addr:       flagOrEnvString(cmd, v, "addr"),
					Token:      flagOrEnvString(cmd, v, "token"),
					WorkDir:    flagOrEnvString(cmd, v, "workdir"),
				},
				System: systemScope,
			})
		},
	}
	installCmd.Flags().Bool("system", false, "Install as a system-wide service on Linux/macOS (requires sudo; Windows is always system-level)")
	installCmd.Flags().String("addr", "", "Bake HTTP/SSE listen address override into the service (env: "+boot.EnvAddr+")")
	installCmd.Flags().String("token", "", "Bake Bearer token override into the service (env: "+boot.EnvToken+"; omit to use 0600 adapters/http/config.json)")
	installCmd.Flags().String("workdir", "", "Bake daemon working directory into the service (env: "+boot.EnvWorkDir+", default: current directory)")

	addLifecycleSubcmd := func(use, short string, action sysservice.Action) *cobra.Command {
		sub := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				systemScope, _ := cmd.Flags().GetBool("system")
				return runners.runService(action, boot.ServiceOptions{
					ServeOptions: boot.ServeOptions{
						EnvOptions: resolveEnvOptions(v),
					},
					System: systemScope,
				})
			},
		}
		sub.Flags().Bool("system", false, "Target system-wide service on Linux/macOS (requires sudo; Windows is always system-level)")
		return sub
	}

	serveCmd.AddCommand(
		installCmd,
		addLifecycleSubcmd("uninstall", "Stop and remove the registered OS service", sysservice.ActionUninstall),
		addLifecycleSubcmd("start", "Start the registered OS service", sysservice.ActionStart),
		addLifecycleSubcmd("stop", "Stop the running OS service", sysservice.ActionStop),
		addLifecycleSubcmd("restart", "Restart the registered OS service", sysservice.ActionRestart),
		addLifecycleSubcmd("status", "Show installation and runtime status of the OS service", sysservice.ActionStatus),
	)

	rootCmd.AddCommand(initCmd, serveCmd)
	return rootCmd
}
