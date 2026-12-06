package functionTools

// 模型侧体量预算的回归测试：结果经 JSON 序列化后会被放大，ReadFile 的窗口与
// SearchInFile 的匹配列表都按 modeltext.Size 度量设防。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"HyperBot/service/engine/tools/modeltext"
)

// inlineJSONSize 返回工具结果经 JSON 序列化后的大小，即模型实际收到的字节数。
func inlineJSONSize(t *testing.T, res map[string]string) int {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	return len(b)
}

func TestWriteFileNoContentEcho(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")

	res, err := WriteFile(context.Background(), struct {
		Path    string `json:"Path" jsonschema:"description=Path of the file to write."`
		Content string `json:"Content" jsonschema:"description=Content to write into the file."`
		Append  bool   `json:"Append" jsonschema:"description=Enable append mode. Defaults to false which overwrites the whole file; true appends to the end of the file."`
	}{
		Path:    path,
		Content: "hello world",
	})
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if res["BytesWritten"] != "11" {
		t.Fatalf("BytesWritten = %q, want 11", res["BytesWritten"])
	}
	if _, ok := res["content"]; ok {
		t.Fatal("WriteFile should not echo content in result")
	}
	if _, ok := res["Content"]; ok {
		t.Fatal("WriteFile should not echo Content in result")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "hello world" {
		t.Fatalf("file content = %q, err = %v", string(got), err)
	}
}

// 请求超大窗口时页体量按序列化后大小收缩到预算内；NextOffset 保持分页语义，数据不丢。
func TestReadFileShrinksWindowToBudget(t *testing.T) {
	dir := t.TempDir()

	// 64KB 的 'a'：序列化 1:1，64KB 窗口恰好超限 2 字节（引号），减半到 32KB。
	text := make([]byte, modeltext.MaxInlineBytes)
	for i := range text {
		text[i] = 'a'
	}
	textPath := filepath.Join(dir, "text.txt")
	if err := os.WriteFile(textPath, text, 0644); err != nil {
		t.Fatal(err)
	}
	res, err := ReadFile(context.Background(), readFileRequest{Path: textPath, Bytes: 1 << 20})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if size := inlineJSONSize(t, res); size > modeltext.MaxInlineBytes+64 {
		t.Fatalf("text page serialized to %d bytes, over budget %d", size, modeltext.MaxInlineBytes)
	}
	if res["ReadLength"] == strconv.Itoa(modeltext.MaxInlineBytes) {
		t.Fatal("window should have been shrunk for the over-budget page")
	}

	// 分页语义：从 NextOffset 连续续读（trim 掉的截断字节下一页补回）直至 EOF，
	// 每一页都在预算内、页偏移严格前进。
	binPath := filepath.Join(dir, "bin.dat")
	bin := make([]byte, 16<<10)
	for i := range bin {
		bin[i] = 0xFF
	}
	if err := os.WriteFile(binPath, bin, 0644); err != nil {
		t.Fatal(err)
	}
	offset := 0
	prevNext := -1
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatal("pagination did not reach EOF within 10 pages")
		}
		res2, err := ReadFile(context.Background(), readFileRequest{Path: binPath, Bytes: modeltext.MaxInlineBytes, Offset: offset})
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if size := inlineJSONSize(t, res2); size > modeltext.MaxInlineBytes+64 {
			t.Fatalf("binary page serialized to %d bytes, over budget %d", size, modeltext.MaxInlineBytes)
		}
		if n, _ := strconv.Atoi(res2["ReadLength"]); n >= modeltext.MaxInlineBytes {
			t.Fatalf("binary page should be far smaller than the window, got %d bytes", n)
		}
		next, _ := strconv.Atoi(res2["NextOffset"])
		if next <= prevNext {
			t.Fatalf("NextOffset did not advance: %d after %d", next, prevNext)
		}
		prevNext = next
		if res2["EOF"] == "true" {
			if next != len(bin) {
				t.Fatalf("EOF at NextOffset %d, want %d", next, len(bin))
			}
			break
		}
		offset = next
	}
}

func TestReadFileLineModeWithLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.txt")
	var lines []string
	for i := 1; i <= 12; i++ {
		lines = append(lines, fmt.Sprintf("line %d content", i))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1) 默认模式（无参数）走带行号整文件读取
	res, err := ReadFile(context.Background(), readFileRequest{Path: path})
	if err != nil {
		t.Fatalf("ReadFile default: %v", err)
	}
	if res["StartLine"] != "1" || res["EndLine"] != "12" || res["TotalLines"] != "12" || res["EOF"] != "true" {
		t.Fatalf("unexpected metadata: %#v", res)
	}
	if !strings.Contains(res["Content"], " 1 | line 1 content\n") || !strings.Contains(res["Content"], "12 | line 12 content") {
		t.Fatalf("unexpected numbered content:\n%s", res["Content"])
	}

	// 2) StartLine + Limit（从第 9 行起读 3 行 -> [9..11]）
	resLimit, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 9, Limit: 3})
	if err != nil {
		t.Fatalf("ReadFile limit: %v", err)
	}
	if resLimit["StartLine"] != "9" || resLimit["EndLine"] != "11" || resLimit["EOF"] != "false" || resLimit["NextLine"] != "12" {
		t.Fatalf("unexpected limit metadata: %#v", resLimit)
	}
	wantLimit := " 9 | line 9 content\n10 | line 10 content\n11 | line 11 content"
	if resLimit["Content"] != wantLimit {
		t.Fatalf("Content = %q, want %q", resLimit["Content"], wantLimit)
	}

	// 3) Limit 超出文件末尾时 EOF=true，无 NextLine
	resTail, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 10, Limit: 10})
	if err != nil {
		t.Fatalf("ReadFile tail: %v", err)
	}
	if resTail["EndLine"] != "12" || resTail["EOF"] != "true" || resTail["NextLine"] != "" {
		t.Fatalf("unexpected tail metadata: %#v", resTail)
	}

	// 4) StartLine 越过 EOF
	resPast, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 20})
	if err != nil {
		t.Fatalf("ReadFile past EOF: %v", err)
	}
	if resPast["EndLine"] != "0" || resPast["EOF"] != "true" || resPast["Content"] != "" || resPast["Note"] == "" {
		t.Fatalf("unexpected past-EOF result: %#v", resPast)
	}

	// 5) 禁止混用行模式与字节模式
	if _, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 1, Offset: 10}); err == nil {
		t.Fatal("expected error when combining StartLine and Offset")
	}
	if _, err := ReadFile(context.Background(), readFileRequest{Path: path, Limit: 5, Bytes: 100}); err == nil {
		t.Fatal("expected error when combining Limit and Bytes")
	}
}

func TestReadFileLineModeBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.txt")
	var sb strings.Builder
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(&sb, "line %04d: %s\n", i, strings.Repeat("x", 80))
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 1})
	if err != nil {
		t.Fatalf("ReadFile big: %v", err)
	}
	if size := inlineJSONSize(t, res); size > modeltext.MaxInlineBytes {
		t.Fatalf("line mode exceeded 64KB budget: %d", size)
	}
	if res["EOF"] != "false" || res["NextLine"] == "" || res["Note"] == "" {
		t.Fatalf("expected truncated pagination metadata, got %#v", res)
	}
	nextLine, _ := strconv.Atoi(res["NextLine"])
	endLine, _ := strconv.Atoi(res["EndLine"])
	if nextLine != endLine+1 {
		t.Fatalf("NextLine %d != EndLine+1 (%d)", nextLine, endLine+1)
	}

	// 单行本身超过 64KB 时也能安全截断在预算内
	oneLinePath := filepath.Join(dir, "oneline.txt")
	if err := os.WriteFile(oneLinePath, []byte(strings.Repeat("y", modeltext.MaxInlineBytes*2)), 0644); err != nil {
		t.Fatal(err)
	}
	resOne, err := ReadFile(context.Background(), readFileRequest{Path: oneLinePath})
	if err != nil {
		t.Fatalf("ReadFile one big line: %v", err)
	}
	if size := inlineJSONSize(t, resOne); size > modeltext.MaxInlineBytes {
		t.Fatalf("single-line truncation exceeded 64KB budget: %d", size)
	}
	if resOne["EOF"] != "false" || resOne["Note"] == "" {
		t.Fatalf("expected Note and EOF=false for truncated single line, got %#v", resOne)
	}
}

// 匹配列表超预算时截断，并附 Truncated/TotalMatches/Note；单条返回完整行与超长行居中截断。
func TestSearchInFileTruncatesToBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "many.txt")
	// 2000 行 "match"：每条匹配序列化后 ~60 字节，总量远超 64KB 预算；
	// 首行放一个唯一的 token 供「少量匹配」用例使用。
	content := "unique first line\n"
	for i := 0; i < 2000; i++ {
		content += "match something\n"
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := SearchInFile(context.Background(), searchInFileRequest{Path: path, Regex: "match"})
	if err != nil {
		t.Fatalf("SearchInFile: %v", err)
	}
	if size := inlineJSONSize(t, res); size > modeltext.MaxInlineBytes {
		t.Fatalf("search result serialized to %d bytes, over budget %d", size, modeltext.MaxInlineBytes)
	}
	if res["Truncated"] != "true" {
		t.Fatal("expected Truncated = true")
	}
	if total, _ := strconv.Atoi(res["TotalMatches"]); total != 2000 {
		t.Fatalf("TotalMatches = %q, want 2000", res["TotalMatches"])
	}

	// 少量匹配不受影响：无 Truncated 标记，且返回完整行内容。
	res2, err := SearchInFile(context.Background(), searchInFileRequest{Path: path, Regex: "unique"})
	if err != nil {
		t.Fatalf("SearchInFile: %v", err)
	}
	if _, ok := res2["Truncated"]; ok {
		t.Fatal("small result should not be truncated")
	}
	var info matchInfo
	if err := json.Unmarshal([]byte(res2["0"]), &info); err != nil {
		t.Fatalf("unmarshal matchInfo: %v", err)
	}
	if info.MatchContent != "unique first line" {
		t.Fatalf("MatchContent = %q, want full line %q", info.MatchContent, "unique first line")
	}
}

func TestSearchInFileFullLineAndLongLineTruncation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "long.txt")

	// 第 1 行：普通代码行（含 CRLF 和同行的两次命中，应合并为 1 条完整行）
	// 第 2 行：超长压缩单行（左侧 1200 个中文 rune，中间 NEEDLE，右侧 1200 个英文 rune）
	// 第 3 行：同一超长行远端第二个命中 FAR_HIT 应保留各自局部上下文
	line1 := "prefix foo middle foo suffix\r\n"
	longLeft := strings.Repeat("字", 1200)
	longRight := strings.Repeat("b", 1200)
	longMid := strings.Repeat("c", 5000)
	line2 := longLeft + "NEEDLE" + longRight + longMid + "FAR_HIT" + strings.Repeat("d", 1200) + "\n"
	if err := os.WriteFile(path, []byte(line1+line2), 0644); err != nil {
		t.Fatal(err)
	}

	// 同行多次命中去重并返回完整行（剥掉 \r）
	resDup, err := SearchInFile(context.Background(), searchInFileRequest{Path: path, Regex: "foo"})
	if err != nil {
		t.Fatalf("SearchInFile foo: %v", err)
	}
	if _, extra := resDup["1"]; extra {
		t.Fatalf("expected same-line matches deduplicated into 1 entry, got %#v", resDup)
	}
	var info1 matchInfo
	if err := json.Unmarshal([]byte(resDup["0"]), &info1); err != nil {
		t.Fatal(err)
	}
	if info1.StartlineNum != 1 || info1.EndlineNum != 1 || info1.MatchContent != "prefix foo middle foo suffix" {
		t.Fatalf("unexpected line1 match: %+v", info1)
	}

	// 超长单行：向前后有界寻找 \n，超出 rune 界限按 rune 边界截断并带 '…'，匹配文本本身保留完整且合法 UTF-8
	resLong, err := SearchInFile(context.Background(), searchInFileRequest{Path: path, Regex: "NEEDLE|FAR_HIT"})
	if err != nil {
		t.Fatalf("SearchInFile long: %v", err)
	}
	if _, ok := resLong["0"]; !ok {
		t.Fatalf("missing match 0: %#v", resLong)
	}
	if _, ok := resLong["1"]; !ok {
		t.Fatalf("expected distant match on same minified line to be preserved: %#v", resLong)
	}
	var m0, m1 matchInfo
	_ = json.Unmarshal([]byte(resLong["0"]), &m0)
	_ = json.Unmarshal([]byte(resLong["1"]), &m1)
	if !strings.HasPrefix(m0.MatchContent, "…") || !strings.HasSuffix(m0.MatchContent, "…") || !strings.Contains(m0.MatchContent, "NEEDLE") {
		t.Fatalf("unexpected NEEDLE snippet: len=%d prefix=%q suffix=%q",
			len(m0.MatchContent), m0.MatchContent[:min(20, len(m0.MatchContent))], m0.MatchContent[max(0, len(m0.MatchContent)-20):])
	}
	if !utf8.ValidString(m0.MatchContent) {
		t.Fatalf("NEEDLE snippet split a UTF-8 rune: %q", m0.MatchContent)
	}
	if !strings.Contains(m1.MatchContent, "FAR_HIT") || !strings.HasPrefix(m1.MatchContent, "…") || !strings.HasSuffix(m1.MatchContent, "…") {
		t.Fatalf("unexpected FAR_HIT snippet: %q", m1.MatchContent)
	}
}

func TestEditFileErrorMatchesSchemaFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dup.txt")
	if err := os.WriteFile(path, []byte("alpha\nalpha\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := EditFile(context.Background(), struct {
		Path       string `json:"Path" jsonschema:"description=Path of the file to edit."`
		Old        string `json:"Old" jsonschema:"description=The old content to be replaced."`
		New        string `json:"New" jsonschema:"description=The new content to replace it with."`
		ReplaceAll bool   `json:"ReplaceAll" jsonschema:"description=Replace every match in the file. Defaults to false which only allows a unique match (multiple matches return an error); set true to replace all occurrences."`
	}{Path: path, Old: "alpha", New: "beta"}); err == nil || !strings.Contains(err.Error(), "`ReplaceAll`") {
		t.Fatalf("expected error referencing `ReplaceAll`, got %v", err)
	}
}

func TestRegisteredFunctionToolNamesSnakeCase(t *testing.T) {
	want := map[string]bool{
		"write_file":  true,
		"read_file":   true,
		"edit_file":   true,
		"grep":        true,
		"delete_file": true,
		"file_stat":   true,
		"diff_files":  true,
		"list_dir":    true,
		"make_dir":    true,
		"copy_path":   true,
		"move_path":   true,
		"glob":        true,
		"view_image":  true,
		"todo_write":  true,
	}
	got := map[string]bool{}
	for _, tl := range append(append(append(GetFileOperationsTools(), GetFileSystemTools()...), GetViewTools()...), GetTodoTools()...) {
		name := tl.Declaration().Name
		if got[name] {
			t.Fatalf("duplicate tool name %q", name)
		}
		got[name] = true
	}
	if len(got) != len(want) {
		t.Fatalf("tool count = %d, want %d; got=%v", len(got), len(want), got)
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("missing expected tool %q (got=%v)", k, got)
		}
	}
}
