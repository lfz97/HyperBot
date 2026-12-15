package boot

import (
	"path/filepath"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"
	"HyperBot/service/gateway"
	"HyperBot/service/tui"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

// Boot 按单向依赖顺序装配进程环境、配置存储、多 Agent 网关与 TUI，Init 失败直接返回错误。
func Boot() error {
	env, err := PrepareProcessEnv()
	if err != nil {
		return err
	}
	defer env.Close()

	tuiCfg, err := tui.LoadOrCreateConfig(filepath.Join(env.ConfigDir, tui.DefaultConfigFile))
	if err != nil {
		return err
	}

	var ob observability.ObserverService
	defer func() {
		if ob != nil {
			if stopErr := ob.Stop(); stopErr != nil {
				log.Default.Warnf("observability shutdown: %v", stopErr)
			}
		}
	}()

	store := gateway.NewConfigStore(gateway.StoreOptions{
		ConfigPath: env.ConfigPath,
		ConfigDir:  env.ConfigDir,
		WorkDir:    env.CWD,
		OutputDir:  env.OutputDir,
		LogFile:    gateway.DefaultLogFile,
	})

	gw := gateway.New(gateway.Options{
		Store: store,
		EngineFactory: func(_ string, opts gateway.EngineOptions) gateway.Engine {
			return engine.New(
				engine.WithHostTools(opts.HostTools...),
				engine.WithBuiltinSkills(opts.BuiltinSkills),
			)
		},
		InitialNotices: env.Notices,
		OnObservability: func(obs config.Observability) []engine.Notice {
			if ob != nil {
				return nil
			}
			var notices []engine.Notice
			ob, notices = StartObservability(obs)
			return notices
		},
	})
	defer gw.Close()

	if err := gw.Init(); err != nil {
		return err
	}
	tui.NewTui(gw, tui.WithUserID(tuiCfg.UserID)).Run()
	return nil
}
