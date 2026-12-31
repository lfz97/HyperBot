package functions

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

	res, err := writeFileInDir(context.Background(), "", writeFileRequest{
		Path:    path,
		Content: "hello world",
	})
	if err != nil {
		t.Fatalf("writeFileInDir: %v", err)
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

func TestReadFileShrinksWindowToBudget(t *testing.T) {
	dir := t.TempDir()

	// 64KB 纯文本加上 JSON 引号恰好超限 2 字节，应触发窗口减半
	text := make([]byte, modeltext.MaxInlineBytes)
	for i := range text {
		text[i] = 'a'
	}
	textPath := filepath.Join(dir, "text.txt")
	if err := os.WriteFile(textPath, text, 0644); err != nil {
		t.Fatal(err)
	}
	res, err := readFileInDir(context.Background(), "", readFileRequest{Path: textPath, Bytes: 1 << 20})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if size := inlineJSONSize(t, res); size > modeltext.MaxInlineBytes+64 {
		t.Fatalf("text page serialized to %d bytes, over budget %d", size, modeltext.MaxInlineBytes)
	}
	if res["ReadLength"] == strconv.Itoa(modeltext.MaxInlineBytes) {
		t.Fatal("window should have been shrunk for the over-budget page")
	}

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
		res2, err := readFileInDir(context.Background(), "", readFileRequest{Path: binPath, Bytes: modeltext.MaxInlineBytes, Offset: offset})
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

	res, err := readFileInDir(context.Background(), "", readFileRequest{Path: path})
	if err != nil {
		t.Fatalf("ReadFile default: %v", err)
	}
	if res["StartLine"] != "1" || res["EndLine"] != "12" || res["TotalLines"] != "12" || res["EOF"] != "true" {
		t.Fatalf("unexpected metadata: %#v", res)
	}
	if !strings.Contains(res["Content"], " 1 | line 1 content\n") || !strings.Contains(res["Content"], "12 | line 12 content") {
		t.Fatalf("unexpected numbered content:\n%s", res["Content"])
	}

	resLimit, err := readFileInDir(context.Background(), "", readFileRequest{Path: path, StartLine: 9, Limit: 3})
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

	resTail, err := readFileInDir(context.Background(), "", readFileRequest{Path: path, StartLine: 10, Limit: 10})
	if err != nil {
		t.Fatalf("ReadFile tail: %v", err)
	}
	if resTail["EndLine"] != "12" || resTail["EOF"] != "true" || resTail["NextLine"] != "" {
		t.Fatalf("unexpected tail metadata: %#v", resTail)
	}

	resPast, err := readFileInDir(context.Background(), "", readFileRequest{Path: path, StartLine: 20})
	if err != nil {
		t.Fatalf("ReadFile past EOF: %v", err)
	}
	if resPast["EndLine"] != "0" || resPast["EOF"] != "true" || resPast["Content"] != "" || resPast["Note"] == "" {
		t.Fatalf("unexpected past-EOF result: %#v", resPast)
	}

	if _, err := readFileInDir(context.Background(), "", readFileRequest{Path: path, StartLine: 1, Offset: 10}); err == nil {
		t.Fatal("expected error when combining StartLine and Offset")
	}
	if _, err := readFileInDir(context.Background(), "", readFileRequest{Path: path, Limit: 5, Bytes: 100}); err == nil {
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
	res, err := readFileInDir(context.Background(), "", readFileRequest{Path: path, StartLine: 1})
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

	oneLinePath := filepath.Join(dir, "oneline.txt")
	if err := os.WriteFile(oneLinePath, []byte(strings.Repeat("y", modeltext.MaxInlineBytes*2)), 0644); err != nil {
		t.Fatal(err)
	}
	resOne, err := readFileInDir(context.Background(), "", readFileRequest{Path: oneLinePath})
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

func TestGrepTruncatesToBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "many.txt")
	content := "unique first line\n"
	for i := 0; i < 2000; i++ {
		content += "match something\n"
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := grepInDir(context.Background(), "", grepRequest{Path: path, Regex: "match"})
	if err != nil {
		t.Fatalf("Grep: %v", err)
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

	res2, err := grepInDir(context.Background(), "", grepRequest{Path: path, Regex: "unique"})
	if err != nil {
		t.Fatalf("Grep: %v", err)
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

func TestGrepFullLineAndLongLineTruncation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "long.txt")

	line1 := "prefix foo middle foo suffix\r\n"
	longLeft := strings.Repeat("字", 1200)
	longRight := strings.Repeat("b", 1200)
	longMid := strings.Repeat("c", 5000)
	line2 := longLeft + "NEEDLE" + longRight + longMid + "FAR_HIT" + strings.Repeat("d", 1200) + "\n"
	if err := os.WriteFile(path, []byte(line1+line2), 0644); err != nil {
		t.Fatal(err)
	}

	resDup, err := grepInDir(context.Background(), "", grepRequest{Path: path, Regex: "foo"})
	if err != nil {
		t.Fatalf("Grep foo: %v", err)
	}
	if _, extra := resDup["1"]; extra {
		t.Fatalf("expected same-line matches deduplicated into 1 entry, got %#v", resDup)
	}
	var info1 matchInfo
	if err := json.Unmarshal([]byte(resDup["0"]), &info1); err != nil {
		t.Fatal(err)
	}
	if info1.StartLineNum != 1 || info1.EndLineNum != 1 || info1.MatchContent != "prefix foo middle foo suffix" {
		t.Fatalf("unexpected line1 match: %+v", info1)
	}

	resLong, err := grepInDir(context.Background(), "", grepRequest{Path: path, Regex: "NEEDLE|FAR_HIT"})
	if err != nil {
		t.Fatalf("Grep long: %v", err)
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
	if _, err := editFileInDir(context.Background(), "", editFileRequest{Path: path, Old: "alpha", New: "beta"}); err == nil || !strings.Contains(err.Error(), "`ReplaceAll`") {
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
	for _, tl := range append(append(append(GetFileOperationsTools(), GetFileSystemTools()...), GetViewImageTools()...), GetTodoTools()...) {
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

func TestGlobDepthPreservesSiblings(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"00.txt", "a/01.txt", "a/b/02.txt", "zz.txt"} {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := globInDir(context.Background(), dir, globRequest{Regex: `\.txt$`, Root: ".", Depth: 0}, nil)
	if err != nil {
		t.Fatalf("globInDir: %v", err)
	}
	var got []string
	if err := json.Unmarshal([]byte(res["Matches"]), &got); err != nil {
		t.Fatalf("unmarshal Matches: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Depth=0 matches = %v, want [00.txt zz.txt]", got)
	}

	res1, err := globInDir(context.Background(), dir, globRequest{Regex: `\.txt$`, Root: ".", Depth: 1}, nil)
	if err != nil {
		t.Fatalf("globInDir Depth=1: %v", err)
	}
	var got1 []string
	if err := json.Unmarshal([]byte(res1["Matches"]), &got1); err != nil {
		t.Fatalf("unmarshal Matches Depth=1: %v", err)
	}
	if len(got1) != 3 {
		t.Fatalf("Depth=1 matches = %v, want 3 entries", got1)
	}

	// 验证 WithGlobSkipFunc 跳过受保护目录与文件，同时保留其余匹配项。
	secretDir := filepath.Join(dir, "secret")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "hidden.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(dir, "zz.txt")
	resSkip, err := globInDir(context.Background(), dir, globRequest{Regex: `\.txt$`, Root: ".", Depth: -1}, func(abs string) bool {
		return abs == secretDir || abs == secretFile
	})
	if err != nil {
		t.Fatalf("globInDir skip: %v", err)
	}
	var gotSkip []string
	if err := json.Unmarshal([]byte(resSkip["Matches"]), &gotSkip); err != nil {
		t.Fatalf("unmarshal Matches skip: %v", err)
	}
	if len(gotSkip) != 3 {
		t.Fatalf("skip matches = %v, want 3 entries without secret/hidden.txt and zz.txt", gotSkip)
	}
	for _, p := range gotSkip {
		if p == secretFile || filepath.Dir(p) == secretDir {
			t.Fatalf("skipped path leaked in glob matches: %q", p)
		}
	}
}

func TestMoveCrossDeviceNonDestructiveOnMissingSource(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "existing.txt")
	if err := os.WriteFile(dst, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := moveCrossDevice(filepath.Join(dir, "missing.txt"), dst)
	if err == nil {
		t.Fatal("expected error for missing source")
	}
	raw, readErr := os.ReadFile(dst)
	if readErr != nil || string(raw) != "keep-me" {
		t.Fatalf("destination was destroyed on failed moveCrossDevice: %q err=%v", string(raw), readErr)
	}
}

func TestWriteAndEditFileAtomicPreservePerm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := writeFileInDir(context.Background(), dir, writeFileRequest{Path: "secret.txt", Content: "alpha beta"}); err != nil {
		t.Fatalf("writeFileInDir: %v", err)
	}
	if _, err := editFileInDir(context.Background(), dir, editFileRequest{Path: "secret.txt", Old: "alpha", New: "gamma"}); err != nil {
		t.Fatalf("editFileInDir: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o, want 0600", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "gamma beta" {
		t.Fatalf("content = %q, want %q", string(raw), "gamma beta")
	}
}

func TestEditAndDiffTruncatesOversizedDiffToBudget(t *testing.T) {
	dir := t.TempDir()

	// 1. 常规小编辑只返回 Diff，不附加 Truncated/Note
	smallPath := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(smallPath, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	smallRes, err := editFileInDir(context.Background(), "", editFileRequest{
		Path: smallPath,
		Old:  "hello",
		New:  "hi",
	})
	if err != nil {
		t.Fatalf("small editFileInDir: %v", err)
	}
	if _, hasTrunc := smallRes["Truncated"]; hasTrunc {
		t.Fatalf("small edit should not set Truncated: %#v", smallRes)
	}
	if _, hasNote := smallRes["Note"]; hasNote {
		t.Fatalf("small edit should not set Note: %#v", smallRes)
	}

	// 2. 超过 64KB 预算的大 edit_file：仍原子写入磁盘完整内容，并返回截断后的 Diff 与 Note
	editTarget := filepath.Join(dir, "edit_huge.txt")
	if err := os.WriteFile(editTarget, []byte(strings.Repeat("MARKER\n", 5000)), 0o644); err != nil {
		t.Fatal(err)
	}
	newToken := "REPLACED_" + strings.Repeat("z", 20)
	editRes, err := editFileInDir(context.Background(), "", editFileRequest{
		Path:       editTarget,
		Old:        "MARKER",
		New:        newToken,
		ReplaceAll: true,
	})
	if err != nil {
		t.Fatalf("editFileInDir huge diff: %v", err)
	}
	if size := inlineJSONSize(t, editRes); size > modeltext.MaxInlineBytes {
		t.Fatalf("edit diff JSON exceeded 64KB budget: %d", size)
	}
	if modeltext.Size(editRes["Diff"]) > modeltext.MaxInlineBytes {
		t.Fatalf("edit Diff exceeded 64KB budget: %d", modeltext.Size(editRes["Diff"]))
	}
	if editRes["Truncated"] != "true" || editRes["Note"] == "" {
		t.Fatalf("expected Truncated=true and Note for huge edit diff, got %#v", editRes)
	}
	written, err := os.ReadFile(editTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != strings.Repeat(newToken+"\n", 5000) {
		t.Fatalf("full edit must be persisted to disk even when diff is truncated")
	}

	// 3. 超过 64KB 预算的 diff_files 也应安全截断到预算内
	var oldSB, newSB strings.Builder
	for i := 0; i < 1500; i++ {
		fmt.Fprintf(&oldSB, "old-line-%04d %s\n", i, strings.Repeat("a", 60))
		fmt.Fprintf(&newSB, "new-line-%04d %s\n", i, strings.Repeat("b", 60))
	}
	pathA := filepath.Join(dir, "a.txt")
	pathB := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(pathA, []byte(oldSB.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, []byte(newSB.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	diffRes, err := diffFilesInDir(context.Background(), "", diffFilesRequest{PathA: pathA, PathB: pathB})
	if err != nil {
		t.Fatalf("diffFilesInDir: %v", err)
	}
	if size := inlineJSONSize(t, diffRes); size > modeltext.MaxInlineBytes {
		t.Fatalf("diff result exceeded 64KB budget: %d", size)
	}
	if modeltext.Size(diffRes["Diff"]) > modeltext.MaxInlineBytes {
		t.Fatalf("diff Diff exceeded 64KB budget: %d", modeltext.Size(diffRes["Diff"]))
	}
	if diffRes["Truncated"] != "true" || diffRes["Note"] == "" {
		t.Fatalf("expected Truncated=true and Note for huge diff, got %#v", diffRes)
	}
}

func TestListDirTruncatesToBudget(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 1200; i++ {
		name := fmt.Sprintf("entry-%04d-%s.txt", i, strings.Repeat("x", 32))
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := listDirInDir(context.Background(), dir, listDirRequest{Path: "."})
	if err != nil {
		t.Fatalf("listDirInDir: %v", err)
	}
	if size := inlineJSONSize(t, res); size > modeltext.MaxInlineBytes {
		t.Fatalf("listDir result exceeded 64KB budget: %d", size)
	}
	if res["Truncated"] != "true" || res["TotalEntries"] != "1200" || res["Note"] == "" {
		t.Fatalf("unexpected truncation metadata: Truncated=%q TotalEntries=%q Note=%q", res["Truncated"], res["TotalEntries"], res["Note"])
	}
	var infos []fileInfo
	if err := json.Unmarshal([]byte(res["Files"]), &infos); err != nil {
		t.Fatalf("unmarshal Files: %v", err)
	}
	if len(infos) == 0 || len(infos) >= 1200 {
		t.Fatalf("expected partial entries between 1 and 1199, got %d", len(infos))
	}
}

