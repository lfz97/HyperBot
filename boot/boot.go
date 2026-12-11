package boot

import (
	"HyperBot/service/engine"
	"HyperBot/service/tui"
)

// Boot 同步初始化引擎并启动 TUI，Init 失败直接返回错误。
func Boot() error {
	e := engine.GetEngineService("HyperBot")
	defer e.Shutdown()
	if err := e.Init(); err != nil {
		return err
	}
	tui.NewTui(e).Run()
	return nil
}
