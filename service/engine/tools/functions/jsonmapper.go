package functionTools

type Mappers interface {
	AddMapping(Name string, In []string, Out []string)
}

func InjectMapper(m Mappers) {
	m.AddMapping(writeFileToolName, []string{"Path"}, []string{"BytesWritten"})
	m.AddMapping(readFileToolName, []string{"Path", "StartLine", "Limit", "Offset", "Bytes"}, []string{"StartLine", "EndLine", "TotalLines", "ReadLength", "EOF", "Note"})
	m.AddMapping(editFileToolName, []string{"Path"}, []string{"Diff"})
	// grep 结果为数字键（"0"~"N"），Out 传 nil 走数字键自然排序兜底渲染
	m.AddMapping(grepToolName, []string{"Path", "Regex"}, nil)
	m.AddMapping(deleteFileToolName, []string{"Path"}, []string{"Deleted"})
	m.AddMapping(fileStatToolName, []string{"Path"}, []string{"Name", "Size", "IsDir", "Mode", "ModeTime"})
	m.AddMapping(diffFilesToolName, []string{"PathA", "PathB"}, []string{"Diff", "Message"})
	m.AddMapping(listDirToolName, []string{"Path"}, []string{"Files"})
	m.AddMapping(makeDirToolName, []string{}, []string{"Created"})
	m.AddMapping(copyPathToolName, []string{"Src", "Dst"}, []string{"Copied"})
	m.AddMapping(movePathToolName, []string{"OldPath", "NewPath"}, []string{"OldPath", "NewPath"})
	m.AddMapping(globToolName, []string{"Regex", "Root", "Depth"}, []string{"Matches"})
	// todo_write 入参为整份清单数组，In 留空仅展示返回的 nudge 文案
	m.AddMapping(todoWriteToolName, []string{}, []string{"message"})
	m.AddMapping(ViewImageToolName, []string{"Path"}, []string{"Path", "Format", "Note", "Failed"})
}
