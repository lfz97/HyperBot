package functionTools

type Mappers interface {
	AddMapping(Name string, In []string, Out []string)
}

func InjectMapper(m Mappers) {
	m.AddMapping(writeFileToolName, []string{"Path"}, []string{"BytesWritten"})
	m.AddMapping(readFileToolName, []string{"Path", "StartLine", "Limit", "Offset", "Bytes"}, []string{"StartLine", "EndLine", "TotalLines", "ReadLength", "EOF", "Note"})
	m.AddMapping(editFileToolName, []string{"Path"}, []string{"Diff"})
	// grep 的结果是数字键（"0"~"N" 的逐条匹配），无法逐字段登记，
	// Out 传 nil 走兜底：数字键自然排序、每条匹配一行
	m.AddMapping(grepToolName, []string{"Path", "Regex"}, nil)
	m.AddMapping(deleteFileToolName, []string{"Path"}, []string{"Deleted"})
	m.AddMapping(fileStatToolName, []string{"Path"}, []string{"Name", "Size", "IsDir", "Mode", "ModeTime"})
	m.AddMapping(diffFilesToolName, []string{"PathA", "PathB"}, []string{"Diff"})
	// list_dir/glob 的值是"JSON 套 JSON"（数组字符串），渲染层会展开成每元素一行
	m.AddMapping(listDirToolName, []string{"Path"}, []string{"Files"})
	m.AddMapping(makeDirToolName, []string{}, []string{"Created"})
	m.AddMapping(copyPathToolName, []string{}, []string{"Copied"})
	m.AddMapping(movePathToolName, []string{}, []string{"Moved", "OldPath", "NewPath"})
	m.AddMapping(globToolName, []string{"Regex", "Root", "Depth"}, []string{"Matches"})
	// 框架内置工具：todo_write 的入参是整份清单（JSON 数组，逐字段提取无意义），
	// 只展示工具返回的 nudge 文案。
	m.AddMapping(todoWriteToolName, []string{}, []string{"message"})
	// view_image 一次一张图：结果是 Path/Format/Note 标量；投递失败时只有 Failed。
	m.AddMapping(ViewImageToolName, []string{"Path"}, []string{"Path", "Format", "Note", "Failed"})
}
