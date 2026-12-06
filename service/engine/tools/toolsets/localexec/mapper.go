package localexec

// 工具名统一 command_* 家族前缀，与框架 snake_case 契约对齐；工具集名为空时框架
// 不再加 LocalExec_ 前缀，这里登记的名字就是模型看到的名字（MCP 仍带前缀）。
const (
	commandRunToolName       = "command_run"
	commandStatusToolName    = "command_status"
	commandOutputToolName    = "command_output"
	commandInterveneToolName = "command_intervene"
	commandKillToolName      = "command_kill"
)

// Mappers 由 tools 包实现（*tools.Mappers 满足本接口）；localexec 自定义同形接口，避免跨包依赖。
type Mappers interface {
	AddMapping(Name string, In []string, Out []string)
}

// InjectMapper 注册 localexec 各工具的参数/结果提取字段。
func InjectMapper(m Mappers) {
	// command_run：标量字段在前、Output 块殿后（渲染层块独立于标量行，旧的
	// "Id 放前防截断"考量已不适用）
	m.AddMapping(commandRunToolName, []string{"Process", "Args"}, []string{"Status", "ExitCode", "Id", "Output"})
	m.AddMapping(commandStatusToolName, []string{"Id"}, []string{"Status", "ExitCode", "Id", "Pid", "StatusAll"})
	// command_output：工具的本体就是取输出，Out 必须含 Output；落盘超阈值时
	// Note/OutputFile 告知 agent 完整内容的位置
	m.AddMapping(commandOutputToolName, []string{"Id", "Stream"}, []string{"Id", "Output", "Note", "OutputFile"})
	m.AddMapping(commandInterveneToolName, []string{"Id", "Signal"}, []string{"Msg"})
	m.AddMapping(commandKillToolName, []string{"Id"}, []string{"Status"})
}
