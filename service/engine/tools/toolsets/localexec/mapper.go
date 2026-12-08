package localexec

// 工具名遵循 command_* snake_case 规范；因工具集名为空，注册名直接暴露给模型。
const (
	commandRunToolName       = "command_run"
	commandStatusToolName    = "command_status"
	commandOutputToolName    = "command_output"
	commandInterveneToolName = "command_intervene"
	commandKillToolName      = "command_kill"
)

// Mappers 抽象参数映射注册器，避免 localexec 反向依赖 tools 包。
type Mappers interface {
	AddMapping(Name string, In []string, Out []string)
}

// InjectMapper 注册 localexec 各工具的渲染字段映射。
func InjectMapper(m Mappers) {
	m.AddMapping(commandRunToolName, []string{"Process", "Args"}, []string{"Status", "ExitCode", "Id", "Output", "Message", "Error", "OutputFile", "TotalBytes", "Note"})
	m.AddMapping(commandStatusToolName, []string{"Id", "WaitSeconds"}, []string{"Status", "ExitCode", "Id", "Pid", "Error", "Msg", "StatusAll"})
	m.AddMapping(commandOutputToolName, []string{"Id", "Stream"}, []string{"Id", "Output", "OutputFile", "TotalBytes", "Note"})
	m.AddMapping(commandInterveneToolName, []string{"Id", "Input", "Signal"}, []string{"Id", "Msg"})
	m.AddMapping(commandKillToolName, []string{"Id"}, []string{"Status"})
}
