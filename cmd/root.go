package main

import (
	"fmt"
	"strings"

	"HyperBot/boot"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

type cliRunners struct {
	runTUI   func(boot.EnvOptions) error
	runInit  func(boot.EnvOptions) error
	runServe func(boot.ServeOptions) error
}

func defaultRunners() cliRunners {
	return cliRunners{
		runTUI:   boot.TUI,
		runInit:  boot.Init,
		runServe: boot.Serve,
	}
}

func newViper() *viper.Viper {
	v := viper.New()
	v.SetEnvPrefix("HYPERBOT")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()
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
	rootCmd.CompletionOptions.HiddenDefaultCmd = true
	rootCmd.PersistentFlags().String("home", "", "Override data/config root directory (env: HYPERBOT_HOME, default: ~/.hyperbot)")
	rootCmd.PersistentFlags().String("log-level", "", "Override log level: debug, info, warn, error (env: HYPERBOT_LOG_LEVEL, default: debug)")
	mustBindFlag(v, "home", rootCmd.PersistentFlags().Lookup("home"))
	mustBindFlag(v, "log-level", rootCmd.PersistentFlags().Lookup("log-level"))

	initCmd := &cobra.Command{
		Use:     "init",
		Aliases: []string{"onboard"},
		Short:   "Interactive first-time setup wizard (model, optional IM channel, adapters.json)",
		Args:    cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runners.runInit(resolveEnvOptions(v))
		},
	}

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start resident HyperBot daemon (Gateway + HTTP/SSE + IM adapters)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runners.runServe(boot.ServeOptions{
				EnvOptions: resolveEnvOptions(v),
				Addr:       strings.TrimSpace(v.GetString("addr")),
				Token:      strings.TrimSpace(v.GetString("token")),
			})
		},
	}
	serveCmd.Flags().String("addr", "", "Override HTTP/SSE listen address (env: HYPERBOT_ADDR, overrides adapters.json)")
	serveCmd.Flags().String("token", "", "Override Bearer token (env: HYPERBOT_TOKEN, overrides adapters.json)")
	mustBindFlag(v, "addr", serveCmd.Flags().Lookup("addr"))
	mustBindFlag(v, "token", serveCmd.Flags().Lookup("token"))

	rootCmd.AddCommand(initCmd, serveCmd)
	return rootCmd
}
