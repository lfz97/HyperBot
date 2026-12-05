package functionTools

type Mappers interface {
	AddMapping(Name string, In []string, Out []string)
}

func InjectMapper(m Mappers) {
	m.AddMapping(writeFileToolName, []string{"Path"}, []string{"BytesWritten"})
	m.AddMapping(readFileToolName, []string{"Path", "StartLine", "EndLine"}, []string{"StartLine", "EndLine", "TotalLines", "EOF", "Entries", "TotalEntries", "Note"})
	m.AddMapping(editFileToolName, []string{"Path"}, []string{"Diff"})
	// Grep 返回 Matches/Truncated/Note（同时传 Out=nil 兼容历史会话里 "0"~"N" 逐条匹配渲染）
	m.AddMapping(grepToolName, []string{"Path", "Regex", "Glob"}, nil)
	m.AddMapping(globToolName, []string{"Pattern", "Root"}, []string{"Matches", "Truncated", "Note"})
	// 框架内置工具：todo_write 的入参是整份清单（JSON 数组，逐字段提取无意义），
	// 只展示工具返回的 nudge 文案。
	m.AddMapping(todoWriteToolName, []string{}, []string{"message"})
	// view 一次一张图：结果是 Path/Format/Note 标量；投递失败时只有 Failed。
	m.AddMapping(ViewToolName, []string{"Path"}, []string{"Path", "Format", "Note", "Failed"})
}
