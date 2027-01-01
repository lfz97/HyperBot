package tui

// paramMappers 汇总内置工具的展示字段顺序。展示策略属于 TUI 层，
// 引擎只透传工具调用参数与结果，不参与决定如何渲染。
//
// In/Out 为 nil 时按 JSON 实际键排序兜底；为空切片表示有意不展示任何字段。
var paramMappers = []ToolMapper{
	// 文件操作。
	{Name: "write_file", In: []string{"Path"}, Out: []string{"BytesWritten"}},
	{Name: "read_file", In: []string{"Path", "StartLine", "Limit", "Offset", "Bytes"}, Out: []string{"StartLine", "EndLine", "TotalLines", "ReadLength", "EOF", "Note"}},
	{Name: "edit_file", In: []string{"Path"}, Out: []string{"Diff"}},
	{Name: "grep", In: []string{"Path", "Regex"}}, // 结果为数字键（"0"~"N"），Out 留 nil 走数值排序兜底
	{Name: "delete_file", In: []string{"Path"}, Out: []string{"Deleted"}},
	{Name: "file_stat", In: []string{"Path"}, Out: []string{"Name", "Size", "IsDir", "Mode", "ModTime"}},
	{Name: "diff_files", In: []string{"PathA", "PathB"}, Out: []string{"Diff", "Message"}},
	{Name: "list_dir", In: []string{"Path"}, Out: []string{"Files"}},
	{Name: "make_dir", In: []string{}, Out: []string{"Created"}},
	{Name: "copy_path", In: []string{"Src", "Dst"}, Out: []string{"Copied"}},
	{Name: "move_path", In: []string{"OldPath", "NewPath"}, Out: []string{"OldPath", "NewPath"}},
	{Name: "glob", In: []string{"Regex", "Root", "Depth"}, Out: []string{"Matches"}},
	// todo_write 入参为整份清单数组，In 留空仅展示返回的 nudge 文案。
	{Name: "todo_write", In: []string{}, Out: []string{"message"}},
	{Name: "view_image", In: []string{"Path"}, Out: []string{"Path", "Format", "Note", "Failed"}},
	{Name: "send_message", In: []string{"text", "file_path", "media_type"}, Out: []string{"status", "channel_id", "message_id"}},

	// 本地命令。
	{Name: "command_run", In: []string{"Process", "Args"}, Out: []string{"Status", "ExitCode", "Id", "Output", "Message", "Error", "OutputFile", "TotalBytes", "Note"}},
	{Name: "command_status", In: []string{"Id", "WaitSeconds"}, Out: []string{"Status", "ExitCode", "Id", "Pid", "Error", "Msg", "StatusAll"}},
	{Name: "command_output", In: []string{"Id", "Stream"}, Out: []string{"Id", "Output", "OutputFile", "TotalBytes", "Note"}},
	{Name: "command_intervene", In: []string{"Id", "Input", "Signal"}, Out: []string{"Id", "Msg"}},
	{Name: "command_kill", In: []string{"Id"}, Out: []string{"Status"}},

	// 后台任务（以裸名挂载）。
	{Name: "start_task_run", In: []string{"task", "mode"}, Out: []string{"id", "status", "summary"}},
	{Name: "list_task_runs", In: []string{}, Out: []string{"runs"}},
	{Name: "get_task_run", In: []string{"id"}, Out: []string{"id", "status", "summary", "result"}},
	{Name: "cancel_task_run", In: []string{"id"}, Out: []string{"id", "status"}},
	{Name: "wait_task_run", In: []string{"id", "timeout_seconds"}, Out: []string{"id", "status", "elapsed", "note", "summary"}},
	{Name: "read_task_run_transcript", In: []string{"id", "limit"}, Out: []string{"id", "status", "child_session_id"}},

	// 定时任务。
	{Name: "schedule_upsert", In: []string{"id", "name", "cron", "run_at", "run_after", "command", "enabled"}, Out: []string{"id", "name", "enabled", "cron", "run_at", "next_run_at"}},
	{Name: "schedule_list", In: []string{}, Out: []string{"agent_id", "jobs"}},
	{Name: "schedule_delete", In: []string{"id"}, Out: []string{"status", "id"}},

	// 宿主管理。
	{Name: "gateway_list_agents", In: []string{}, Out: []string{"agents", "models"}},
	{Name: "gateway_add_agent", In: []string{"agent_id", "name", "model_preset", "mcps"}, Out: []string{"status", "agent_id", "name", "model_preset", "mcps", "data_dir"}},
	{Name: "gateway_update_agent", In: []string{"agent_id", "name", "model_preset", "mcps"}, Out: []string{"status", "agent_id", "name", "model_preset", "mcps"}},
	{Name: "gateway_list_im_channels", In: []string{"agent_id"}, Out: []string{"agent_id", "channels"}},
	{Name: "mcp_list", In: []string{}, Out: []string{"servers"}},
	{Name: "mcp_upsert", In: []string{"id", "type", "enabled", "endpoint", "command"}, Out: []string{"status", "id", "type"}},
	{Name: "mcp_remove", In: []string{"id"}, Out: []string{"status", "id"}},

	// 按需 MCP Broker（发现与调用）。
	{Name: "mcp_list_servers", In: []string{}, Out: []string{"servers"}},
	{Name: "mcp_list_tools", In: []string{"selector"}, Out: []string{"tools"}},
	{Name: "mcp_inspect_tools", In: []string{"selector", "tools"}, Out: []string{"tools"}},
	{Name: "mcp_call", In: []string{"selector", "arguments"}, Out: []string{"content", "structured_content", "is_error"}},
}

// ParamMappers 返回展示字段映射的副本，供契约测试校验字段与真实工具声明一致。
func ParamMappers() []ToolMapper { return append([]ToolMapper(nil), paramMappers...) }
