package boot

import (
	"HyperBot/service/engine"
	"HyperBot/service/gateway"
	"HyperBot/service/tui"
)

// Boot 按单向依赖顺序装配引擎与网关并启动 TUI，Init 失败直接返回错误。
func Boot() error {
	e := engine.GetEngineService("HyperBot")
	defer e.Shutdown()

	gw := gateway.New(e)
	defer gw.Close()

	if err := gw.Init(); err != nil {
		return err
	}
	tui.NewTui(gw).Run()
	return nil
}
