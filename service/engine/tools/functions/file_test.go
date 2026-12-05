package functionTools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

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

func TestWriteFileAutoCreatesDirsAndNoEcho(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "sub", "out.txt")

	res, err := WriteFile(context.Background(), writeFileRequest{
		Path:    path,
		Content: "hello",
	})
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if res["BytesWritten"] != "5" {
		t.Fatalf("BytesWritten = %q, want 5", res["BytesWritten"])
	}
	if _, ok := res["content"]; ok {
		t.Fatal("WriteFile must not echo content")
	}
	if _, ok := res["Content"]; ok {
		t.Fatal("WriteFile must not echo Content")
	}

	if _, err := WriteFile(context.Background(), writeFileRequest{
		Path:    path,
		Content: " world",
		Append:  true,
	}); err != nil {
		t.Fatalf("WriteFile append: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "hello world" {
		t.Fatalf("file content = %q, err = %v", string(got), err)
	}

	if _, err := WriteFile(context.Background(), writeFileRequest{Path: dir, Content: "x"}); err == nil {
		t.Fatal("expected error writing to directory path")
	}
}

func TestReadFileLineModeAndPagination(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.txt")
	var lines []string
	for i := 1; i <= 12; i++ {
		lines = append(lines, fmt.Sprintf("line %d content", i))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Whole file
	res, err := ReadFile(context.Background(), readFileRequest{Path: path})
	if err != nil {
		t.Fatalf("ReadFile default: %v", err)
	}
	if res["StartLine"] != "1" || res["EndLine"] != "12" || res["TotalLines"] != "12" || res["EOF"] != "true" {
		t.Fatalf("unexpected metadata: %#v", res)
	}
	if !strings.Contains(res["Content"], "1 | line 1 content\n") || !strings.Contains(res["Content"], "12 | line 12 content") {
		t.Fatalf("unexpected numbered content:\n%s", res["Content"])
	}

	// Range [9, 11]
	resRange, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 9, EndLine: 11})
	if err != nil {
		t.Fatalf("ReadFile range: %v", err)
	}
	if resRange["StartLine"] != "9" || resRange["EndLine"] != "11" || resRange["EOF"] != "false" || resRange["NextLine"] != "12" {
		t.Fatalf("unexpected range metadata: %#v", resRange)
	}
	wantRange := "9 | line 9 content\n10 | line 10 content\n11 | line 11 content"
	if resRange["Content"] != wantRange {
		t.Fatalf("Content = %q, want %q", resRange["Content"], wantRange)
	}

	// Exact end of file
	resEnd, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 10, EndLine: 12})
	if err != nil {
		t.Fatalf("ReadFile exact end: %v", err)
	}
	if resEnd["EOF"] != "true" || resEnd["TotalLines"] != "12" {
		t.Fatalf("expected EOF=true at end of file, got %#v", resEnd)
	}

	// Past EOF
	resPast, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 20})
	if err != nil {
		t.Fatalf("ReadFile past EOF: %v", err)
	}
	if resPast["EndLine"] != "0" || resPast["EOF"] != "true" || resPast["Content"] != "" || resPast["Note"] == "" {
		t.Fatalf("unexpected past-EOF result: %#v", resPast)
	}

	// Validation errors
	if _, err := ReadFile(context.Background(), readFileRequest{Path: path, EndLine: -1}); err == nil {
		t.Fatal("expected error for negative EndLine")
	}
	if _, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: 5, EndLine: 3}); err == nil {
		t.Fatal("expected error when EndLine < StartLine")
	}
	if _, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: -5, EndLine: 10}); err == nil {
		t.Fatal("expected error combining negative StartLine and EndLine")
	}
}

func TestReadFileTailMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.txt")
	var sb strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&sb, "log line %02d\n", i)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: -5})
	if err != nil {
		t.Fatalf("ReadFile tail: %v", err)
	}
	if res["StartLine"] != "46" || res["EndLine"] != "50" || res["TotalLines"] != "50" || res["EOF"] != "true" {
		t.Fatalf("unexpected tail metadata: %#v", res)
	}
	if !strings.HasPrefix(res["Content"], "46 | log line 46\n") || !strings.HasSuffix(res["Content"], "50 | log line 50") {
		t.Fatalf("unexpected tail content:\n%s", res["Content"])
	}

	// Tail request larger than total lines returns the whole file
	resAll, err := ReadFile(context.Background(), readFileRequest{Path: path, StartLine: -200})
	if err != nil {
		t.Fatalf("ReadFile tail all: %v", err)
	}
	if resAll["StartLine"] != "1" || resAll["EndLine"] != "50" {
		t.Fatalf("expected 1..50, got %s..%s", resAll["StartLine"], resAll["EndLine"])
	}

	// Huge tail shrinks from the top so the very last line always survives under 64KB
	bigTail := filepath.Join(dir, "bigtail.txt")
	var big strings.Builder
	for i := 1; i <= 1500; i++ {
		fmt.Fprintf(&big, "line %04d: %s\n", i, strings.Repeat("z", 80))
	}
	if err := os.WriteFile(bigTail, []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	resBig, err := ReadFile(context.Background(), readFileRequest{Path: bigTail, StartLine: -1500})
	if err != nil {
		t.Fatalf("ReadFile big tail: %v", err)
	}
	if size := inlineJSONSize(t, resBig); size > modeltext.MaxInlineBytes {
		t.Fatalf("tail exceeded budget: %d > %d", size, modeltext.MaxInlineBytes)
	}
	if !strings.Contains(resBig["Content"], "1500 | line 1500:") {
		t.Fatalf("expected final line 1500 in tail output")
	}
	if resBig["Note"] == "" {
		t.Fatal("expected truncation note when tail exceeded budget")
	}
}

func TestReadFileDirectoryAndGuards(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "z.txt"), []byte("z"), 0o644); err != nil {
		t.Fatal(err)
	}

	dirRes, err := ReadFile(context.Background(), readFileRequest{Path: dir})
	if err != nil {
		t.Fatalf("ReadFile dir: %v", err)
	}
	if dirRes["TotalEntries"] != "3" || dirRes["EOF"] != "true" {
		t.Fatalf("unexpected dir metadata: %#v", dirRes)
	}
	if dirRes["Entries"] != "a.txt\nsub/\nz.txt" {
		t.Fatalf("Entries = %q, want %q", dirRes["Entries"], "a.txt\nsub/\nz.txt")
	}

	// Empty file
	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	emptyRes, err := ReadFile(context.Background(), readFileRequest{Path: emptyPath})
	if err != nil || emptyRes["TotalLines"] != "0" || emptyRes["EOF"] != "true" {
		t.Fatalf("unexpected empty file result: %#v, err=%v", emptyRes, err)
	}

	// Empty lines over 64KB stay within inline JSON budget without rescanning
	emptyLinesPath := filepath.Join(dir, "emptylines.txt")
	if err := os.WriteFile(emptyLinesPath, []byte(strings.Repeat("\n", modeltext.MaxInlineBytes)), 0o644); err != nil {
		t.Fatal(err)
	}
	resEmptyLines, err := ReadFile(context.Background(), readFileRequest{Path: emptyLinesPath})
	if err != nil {
		t.Fatalf("ReadFile empty lines: %v", err)
	}
	if size := inlineJSONSize(t, resEmptyLines); size > modeltext.MaxInlineBytes {
		t.Fatalf("empty lines exceeded budget: %d", size)
	}
	if resEmptyLines["EOF"] != "false" || resEmptyLines["NextLine"] == "" {
		t.Fatalf("expected truncated EOF=false and NextLine, got %#v", resEmptyLines)
	}

	// HTML-escaped content (6x expansion) stays within 64KB budget
	escapedPath := filepath.Join(dir, "escaped.html")
	if err := os.WriteFile(escapedPath, []byte(strings.Repeat("<div>&amp;</div>\n", 4000)), 0o644); err != nil {
		t.Fatal(err)
	}
	resEsc, err := ReadFile(context.Background(), readFileRequest{Path: escapedPath})
	if err != nil {
		t.Fatalf("ReadFile escaped: %v", err)
	}
	if size := inlineJSONSize(t, resEsc); size > modeltext.MaxInlineBytes {
		t.Fatalf("escaped lines exceeded budget: %d", size)
	}

	// Single giant 128KB line clips cleanly and stays within 64KB
	oneLinePath := filepath.Join(dir, "oneline.txt")
	if err := os.WriteFile(oneLinePath, []byte(strings.Repeat("y", modeltext.MaxInlineBytes*2)), 0o644); err != nil {
		t.Fatal(err)
	}
	resOne, err := ReadFile(context.Background(), readFileRequest{Path: oneLinePath})
	if err != nil {
		t.Fatalf("ReadFile one giant line: %v", err)
	}
	if size := inlineJSONSize(t, resOne); size > modeltext.MaxInlineBytes {
		t.Fatalf("giant single line exceeded budget: %d", size)
	}
	if resOne["EOF"] != "true" || !strings.Contains(resOne["Content"], "[line truncated]") {
		t.Fatalf("expected clipped single line at EOF=true, got %#v", resOne)
	}

	// Binary & image guards
	binPath := filepath.Join(dir, "sample.bin")
	if err := os.WriteFile(binPath, []byte("header\x00\x01binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(context.Background(), readFileRequest{Path: binPath}); err == nil {
		t.Fatal("expected binary file rejection")
	}
	imgPath := filepath.Join(dir, "pic.png")
	if err := os.WriteFile(imgPath, []byte("\x89PNG\r\n\x1a\n\x00\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(context.Background(), readFileRequest{Path: imgPath}); err == nil || !strings.Contains(err.Error(), "view") {
		t.Fatalf("expected view hint for binary image, got %v", err)
	}
}

func TestEditFileFeaturesAndLocking(t *testing.T) {
	dir := t.TempDir()

	// CRLF preservation + executable mode preservation + LF matching
	crlfPath := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(crlfPath, []byte("#!/bin/sh\r\necho hello  \r\necho bye\r\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := EditFile(context.Background(), editFileRequest{
		Path: crlfPath,
		Old:  "echo hello\necho bye", // LF + omitted trailing spaces
		New:  "echo hi\necho bye",
	})
	if err != nil {
		t.Fatalf("EditFile CRLF+trimmed: %v", err)
	}
	if !strings.Contains(res["Diff"], "-echo hello") || !strings.Contains(res["Diff"], "+echo hi") {
		t.Fatalf("unexpected diff:\n%s", res["Diff"])
	}
	raw, err := os.ReadFile(crlfPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "#!/bin/sh\r\necho hi\r\necho bye\r\n" {
		t.Fatalf("CRLF or edited content mismatch: %q", string(raw))
	}
	if info, err := os.Stat(crlfPath); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("file permissions not preserved: mode=%v err=%v", info.Mode().Perm(), err)
	}

	// Multiple matches error vs ReplaceAll
	multiPath := filepath.Join(dir, "multi.txt")
	if err := os.WriteFile(multiPath, []byte("foo\nbar\nfoo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := EditFile(context.Background(), editFileRequest{Path: multiPath, Old: "foo", New: "baz"}); err == nil || !strings.Contains(err.Error(), "1, 3") {
		t.Fatalf("expected duplicate match line numbers error, got %v", err)
	}
	if _, err := EditFile(context.Background(), editFileRequest{Path: multiPath, Old: "foo", New: "baz", ReplaceAll: true}); err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}
	if got, _ := os.ReadFile(multiPath); string(got) != "baz\nbar\nbaz\n" {
		t.Fatalf("ReplaceAll content = %q", string(got))
	}

	// Miss diagnostic includes closest line hint
	if _, err := EditFile(context.Background(), editFileRequest{Path: multiPath, Old: "bar\nWRONG"}); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("expected closest line hint, got %v", err)
	}

	// Concurrent edits on the same file do not lose writes
	racePath := filepath.Join(dir, "concurrent.txt")
	var initLines []string
	for i := 0; i < 20; i++ {
		initLines = append(initLines, fmt.Sprintf("item-%02d = old", i))
	}
	if err := os.WriteFile(racePath, []byte(strings.Join(initLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, editErr := EditFile(context.Background(), editFileRequest{
				Path: racePath,
				Old:  fmt.Sprintf("item-%02d = old", idx),
				New:  fmt.Sprintf("item-%02d = new", idx),
			})
			if editErr != nil {
				errs <- editErr
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for editErr := range errs {
		t.Fatalf("concurrent EditFile failed: %v", editErr)
	}
	after, _ := os.ReadFile(racePath)
	for i := 0; i < 20; i++ {
		want := fmt.Sprintf("item-%02d = new", i)
		if !strings.Contains(string(after), want) {
			t.Fatalf("lost concurrent edit %q", want)
		}
	}
}

func TestGrepTruncatesToBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "many.txt")
	var sb strings.Builder
	sb.WriteString("unique first line\n")
	for i := 0; i < 500; i++ {
		sb.WriteString("match something\n")
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Grep(context.Background(), grepRequest{Path: path, Regex: "match"})
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if size := inlineJSONSize(t, res); size > modeltext.MaxInlineBytes {
		t.Fatalf("search result serialized to %d bytes, over budget %d", size, modeltext.MaxInlineBytes)
	}
	if res["Truncated"] != "true" || res["Note"] == "" {
		t.Fatalf("expected Truncated=true and Note, got %#v", res)
	}
	if got := strings.Count(res["Matches"], "\n") + 1; got != maxGrepMatches {
		t.Fatalf("match count = %d, want %d", got, maxGrepMatches)
	}

	res2, err := Grep(context.Background(), grepRequest{Path: path, Regex: "unique"})
	if err != nil {
		t.Fatalf("Grep unique: %v", err)
	}
	if _, ok := res2["Truncated"]; ok {
		t.Fatal("small result should not be truncated")
	}
	if !strings.Contains(res2["Matches"], ":1: unique first line") {
		t.Fatalf("Matches = %q, want ':1: unique first line'", res2["Matches"])
	}
}

func TestGrepDirectoryAndGlob(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("main.go", []byte("line 1\nline 2\nline 3 needle\nline 4\nline 5 needle\n"))
	mustWrite("sub/util.go", []byte("helper\n// needle\n"))
	mustWrite("readme.md", []byte("doc needle\n"))
	mustWrite(".git/HEAD", []byte("ref: needle\n"))
	mustWrite("node_modules/pkg/index.js", []byte("needle\n"))
	mustWrite("bin.dat", []byte("needle\x00binary"))

	res, err := Grep(context.Background(), grepRequest{Path: dir, Regex: "needle"})
	if err != nil {
		t.Fatalf("Grep dir: %v", err)
	}
	gotLines := strings.Split(res["Matches"], "\n")
	wantLines := []string{
		filepath.ToSlash(filepath.Join(dir, "main.go")) + ":3: line 3 needle",
		filepath.ToSlash(filepath.Join(dir, "main.go")) + ":5: line 5 needle",
		filepath.ToSlash(filepath.Join(dir, "readme.md")) + ":1: doc needle",
		filepath.ToSlash(filepath.Join(dir, "sub/util.go")) + ":2: // needle",
	}
	if !reflect.DeepEqual(gotLines, wantLines) {
		t.Fatalf("dir grep lines = %v, want %v", gotLines, wantLines)
	}

	resGlob, err := Grep(context.Background(), grepRequest{Path: dir, Regex: "needle", Glob: "*.go"})
	if err != nil {
		t.Fatalf("Grep glob: %v", err)
	}
	gotGlob := strings.Split(resGlob["Matches"], "\n")
	wantGlob := []string{
		filepath.ToSlash(filepath.Join(dir, "main.go")) + ":3: line 3 needle",
		filepath.ToSlash(filepath.Join(dir, "main.go")) + ":5: line 5 needle",
		filepath.ToSlash(filepath.Join(dir, "sub/util.go")) + ":2: // needle",
	}
	if !reflect.DeepEqual(gotGlob, wantGlob) {
		t.Fatalf("glob grep lines = %v, want %v", gotGlob, wantGlob)
	}
}

func TestGrepSingleFileIgnoresGlob(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.go")
	if err := os.WriteFile(path, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, glob := range []string{"*.md", "pkg/*.go"} {
		res, err := Grep(context.Background(), grepRequest{Path: path, Regex: "needle", Glob: glob})
		if err != nil || !strings.Contains(res["Matches"], ":1: needle") {
			t.Fatalf("single file with Glob %q: res=%v err=%v", glob, res, err)
		}
	}
}

func TestGlobBasicAndExclusions(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{
		"a.go",
		"b.md",
		"sub/c.go",
		"sub/deep/d.go",
		"sub/deep/e.ts",
		".git/HEAD",
		".git/objects/x.go",
		"node_modules/pkg/f.go",
	} {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runGlob := func(pattern string) []string {
		t.Helper()
		res, err := Glob(context.Background(), globRequest{Pattern: pattern, Root: dir})
		if err != nil {
			t.Fatalf("Glob(%q): %v", pattern, err)
		}
		if res["Matches"] == "" {
			return nil
		}
		raw := strings.Split(res["Matches"], "\n")
		out := make([]string, len(raw))
		for i, p := range raw {
			rel, _ := filepath.Rel(dir, filepath.FromSlash(p))
			out[i] = filepath.ToSlash(rel)
		}
		return out
	}

	if got := runGlob("*.go"); !reflect.DeepEqual(got, []string{"a.go"}) {
		t.Fatalf("Glob *.go = %v, want [a.go]", got)
	}
	if got := runGlob("**/*.go"); !reflect.DeepEqual(got, []string{"a.go", "sub/c.go", "sub/deep/d.go"}) {
		t.Fatalf("Glob **/*.go = %v, want [a.go sub/c.go sub/deep/d.go]", got)
	}
	if got := runGlob("**/*.{md,ts}"); !reflect.DeepEqual(got, []string{"b.md", "sub/deep/e.ts"}) {
		t.Fatalf("Glob **/*.{md,ts} = %v, want [b.md sub/deep/e.ts]", got)
	}
	if _, err := Glob(context.Background(), globRequest{Pattern: "", Root: dir}); err == nil {
		t.Fatal("expected error for empty Pattern")
	}
	if _, err := Glob(context.Background(), globRequest{Pattern: "[unclosed", Root: dir}); err == nil {
		t.Fatal("expected error for invalid glob pattern")
	}
}

func TestGlobBudgetAndSymlinkSafety(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 350; i++ {
		p := filepath.Join(sub, fmt.Sprintf("f%04d.go", i))
		if err := os.WriteFile(p, []byte("package pkg\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(dir, filepath.Join(sub, "loop.go"))
	_ = os.Symlink(filepath.Join(dir, "missing"), filepath.Join(sub, "dangling.go"))

	res, err := Glob(context.Background(), globRequest{Pattern: "**/*.go", Root: dir})
	if err != nil {
		t.Fatalf("Glob budget test: %v", err)
	}
	if size := inlineJSONSize(t, res); size > modeltext.MaxInlineBytes {
		t.Fatalf("Glob serialized to %d bytes, over budget %d", size, modeltext.MaxInlineBytes)
	}
	if res["Truncated"] != "true" {
		t.Fatalf("expected Truncated=true, got %#v", res)
	}
	if strings.Contains(res["Matches"], "loop.go") || strings.Contains(res["Matches"], "dangling.go") {
		t.Fatalf("symlinks leaked into Glob results:\n%s", res["Matches"])
	}
	if got := strings.Count(res["Matches"], "\n") + 1; got != maxGlobMatches {
		t.Fatalf("Glob match count = %d, want %d", got, maxGlobMatches)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Glob(canceledCtx, globRequest{Pattern: "**/*.go", Root: dir}); err == nil {
		t.Fatal("expected error for canceled context in Glob")
	}
	if _, err := Grep(canceledCtx, grepRequest{Path: dir, Regex: "package"}); err == nil {
		t.Fatal("expected error for canceled context in Grep")
	}
}

func TestGetFileToolsSchemas(t *testing.T) {
	toolsList := GetFileTools()
	wantRequired := map[string][]string{
		"WriteFile": {"Path", "Content"},
		"ReadFile":  {"Path"},
		"EditFile":  {"Path", "Old", "New"},
		"Grep":      {"Path", "Regex"},
		"Glob":      {"Pattern"},
	}
	if len(toolsList) != len(wantRequired) {
		t.Fatalf("len(GetFileTools()) = %d, want %d", len(toolsList), len(wantRequired))
	}
	for _, tl := range toolsList {
		decl := tl.Declaration()
		if decl == nil || decl.InputSchema == nil {
			t.Fatalf("missing declaration/schema for tool %v", tl)
		}
		want, ok := wantRequired[decl.Name]
		if !ok {
			t.Fatalf("unexpected tool %q", decl.Name)
		}
		got := slices.Clone(decl.InputSchema.Required)
		slices.Sort(got)
		exp := slices.Clone(want)
		slices.Sort(exp)
		if !reflect.DeepEqual(got, exp) {
			t.Fatalf("%s required = %v, want %v", decl.Name, got, exp)
		}
		for prop, schema := range decl.InputSchema.Properties {
			if strings.TrimSpace(schema.Description) == "" {
				t.Fatalf("%s.%s has empty description", decl.Name, prop)
			}
		}
		if desc := decl.InputSchema.Properties["Pattern"]; desc != nil && !strings.Contains(desc.Description, "brace alternatives") {
			t.Fatalf("Glob.Pattern description truncated by comma: %q", desc.Description)
		}
	}
}

func TestWriteFileTrailingSlashAndReadWriteGuards(t *testing.T) {
	dir := t.TempDir()
	trailing := filepath.Join(dir, "should_not_exist") + string(filepath.Separator)
	if _, err := WriteFile(context.Background(), writeFileRequest{Path: trailing, Content: "x"}); err == nil {
		t.Fatal("expected error when WriteFile Path ends with separator")
	}
	if _, err := os.Stat(filepath.Join(dir, "should_not_exist")); !os.IsNotExist(err) {
		t.Fatalf("stray directory created on trailing-slash WriteFile error: err=%v", err)
	}
}

func TestReadFileEdgeCases(t *testing.T) {
	dir := t.TempDir()

	// File without trailing newline
	noNL := filepath.Join(dir, "nonl.txt")
	if err := os.WriteFile(noNL, []byte("first\nsecond"), 0o644); err != nil {
		t.Fatal(err)
	}
	resNoNL, err := ReadFile(context.Background(), readFileRequest{Path: noNL})
	if err != nil {
		t.Fatalf("ReadFile noNL: %v", err)
	}
	if resNoNL["TotalLines"] != "2" || resNoNL["Content"] != "1 | first\n2 | second" {
		t.Fatalf("unexpected no-newline result: %#v", resNoNL)
	}

	// Exact maxReadLineBytes (8192) line must NOT be falsely marked clipped
	exactPath := filepath.Join(dir, "exact8k.txt")
	exactLine := strings.Repeat("a", maxReadLineBytes)
	if err := os.WriteFile(exactPath, []byte(exactLine+"\r\nsecond\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resExact, err := ReadFile(context.Background(), readFileRequest{Path: exactPath})
	if err != nil {
		t.Fatalf("ReadFile exact 8k: %v", err)
	}
	if strings.Contains(resExact["Content"], "[line truncated]") || resExact["Note"] != "" {
		t.Fatalf("exact 8192-byte line should not be clipped: %#v", resExact)
	}

	// Over-limit multi-byte UTF-8 line clips cleanly without invalid runes
	utfPath := filepath.Join(dir, "utf8clip.txt")
	if err := os.WriteFile(utfPath, []byte(strings.Repeat("中", maxReadLineBytes)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resUTF, err := ReadFile(context.Background(), readFileRequest{Path: utfPath})
	if err != nil || !strings.Contains(resUTF["Content"], "[line truncated]") || resUTF["Note"] == "" {
		t.Fatalf("expected utf8 clip and Note, got %#v err=%v", resUTF, err)
	}

	// math.MinInt tail StartLine must not overflow/panic
	resMinInt, err := ReadFile(context.Background(), readFileRequest{Path: noNL, StartLine: math.MinInt})
	if err != nil || resMinInt["TotalLines"] != "2" {
		t.Fatalf("math.MinInt tail read failed: res=%#v err=%v", resMinInt, err)
	}

	// Directory pagination + symlink-to-dir suffix
	subDir := filepath.Join(dir, "listed")
	realTarget := filepath.Join(dir, "targetdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(subDir, "a.txt"), []byte("1"), 0o644)
	_ = os.WriteFile(filepath.Join(subDir, "b.txt"), []byte("2"), 0o644)
	_ = os.WriteFile(filepath.Join(subDir, "c.txt"), []byte("3"), 0o644)
	_ = os.Symlink(realTarget, filepath.Join(subDir, "d_link"))

	dirPage, err := ReadFile(context.Background(), readFileRequest{Path: subDir, StartLine: 2, EndLine: 3})
	if err != nil {
		t.Fatalf("ReadFile dir page: %v", err)
	}
	if dirPage["Entries"] != "b.txt\nc.txt" || dirPage["EOF"] != "false" || dirPage["NextLine"] != "4" {
		t.Fatalf("unexpected dir page: %#v", dirPage)
	}
	dirTail, err := ReadFile(context.Background(), readFileRequest{Path: subDir, StartLine: -1})
	if err != nil || dirTail["Entries"] != "d_link/" {
		t.Fatalf("dir tail with symlink-to-dir failed: res=%#v err=%v", dirTail, err)
	}
	dirPast, err := ReadFile(context.Background(), readFileRequest{Path: subDir, StartLine: 10})
	if err != nil || dirPast["Entries"] != "" || dirPast["Note"] == "" {
		t.Fatalf("dir past end failed: res=%#v err=%v", dirPast, err)
	}
}

func TestEditFileDeletionAndSentinelEdges(t *testing.T) {
	dir := t.TempDir()

	// Trimmed-line fallback deleting full line (New == "", Old ends with '\n') must not leave blank line
	p := filepath.Join(dir, "del.txt")
	if err := os.WriteFile(p, []byte("line1\nline2  \nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := EditFile(context.Background(), editFileRequest{
		Path: p,
		Old:  "line2\n",
		New:  "",
	}); err != nil {
		t.Fatalf("EditFile delete line via trimmed fallback: %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != "line1\nline3\n" {
		t.Fatalf("delete via trimmed fallback = %q, want %q", string(got), "line1\nline3\n")
	}

	// Whitespace-only Old must not match trailing '\n' EOF sentinel in trimmed fallback
	if _, err := EditFile(context.Background(), editFileRequest{
		Path: p,
		Old:  "  ",
		New:  "x",
	}); err == nil {
		t.Fatal("expected error instead of matching EOF sentinel after trailing newline")
	}

	// Identical Old and New rejected
	if _, err := EditFile(context.Background(), editFileRequest{
		Path: p,
		Old:  "line1",
		New:  "line1",
	}); err == nil {
		t.Fatal("expected error when Old == New")
	}

	// editMissError prefers longest trimmed line instead of leading '{'
	hintFile := filepath.Join(dir, "hint.go")
	if err := os.WriteFile(hintFile, []byte("func a() {\n\treturn\n}\nfunc target() {\n\tspecificUniqueCallHere()\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := EditFile(context.Background(), editFileRequest{
		Path: hintFile,
		Old:  "{\n\tspecificUniqueCallHere()\n\tWRONG\n}",
		New:  "{}",
	})
	if err == nil || !strings.Contains(err.Error(), "line 5") {
		t.Fatalf("expected hint pointing to line 5, got %v", err)
	}
}

func TestGrepAndGlobBudgetAndLongLines(t *testing.T) {
	dir := t.TempDir()

	// Single-file Grep must handle >1MB lines cleanly and keep matches after them
	hugeLineFile := filepath.Join(dir, "huge.log")
	hugeLine := strings.Repeat("x", (1<<20)+1024)
	if err := os.WriteFile(hugeLineFile, []byte("before_hit\n"+hugeLine+"\nneedle_after_1mb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resHuge, err := Grep(context.Background(), grepRequest{Path: hugeLineFile, Regex: "before_hit|needle_after_1mb"})
	if err != nil {
		t.Fatalf("Grep on >1MB-line file failed: %v", err)
	}
	if !strings.Contains(resHuge["Matches"], ":1: before_hit") || !strings.Contains(resHuge["Matches"], ":3: needle_after_1mb") {
		t.Fatalf("unexpected matches on >1MB-line file: %#v", resHuge)
	}

	// Invalid root-only Glob filter "/" in Grep should error instead of silently disabling filter
	if _, err := Grep(context.Background(), grepRequest{Path: dir, Regex: "x", Glob: "/"}); err == nil {
		t.Fatal("expected error for Glob='/' in directory Grep")
	}

	// Byte-budget truncation (< 200 items exceeding 64KB) for Grep
	byteCapFile := filepath.Join(dir, "longmatches.txt")
	var lb strings.Builder
	longRow := strings.Repeat("<div>&amp;</div>", 120) // ~1.9KB raw, >10KB escaped per line!
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&lb, "hit_%02d_%s\n", i, longRow)
	}
	if err := os.WriteFile(byteCapFile, []byte(lb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	resByteGrep, err := Grep(context.Background(), grepRequest{Path: byteCapFile, Regex: "hit_"})
	if err != nil {
		t.Fatalf("Grep byte-budget: %v", err)
	}
	if resByteGrep["Truncated"] != "true" || inlineJSONSize(t, resByteGrep) > modeltext.MaxInlineBytes {
		t.Fatalf("Grep byte-budget failed: Truncated=%q size=%d", resByteGrep["Truncated"], inlineJSONSize(t, resByteGrep))
	}

	// Byte-budget truncation (< 200 paths exceeding 64KB) for Glob
	deepDir := filepath.Join(dir, "longpaths")
	subSeg := strings.Repeat("segment_abc_", 15) // ~180 bytes
	deepBase := filepath.Join(deepDir, subSeg, subSeg, subSeg)
	if err := os.MkdirAll(deepBase, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 150; i++ {
		if err := os.WriteFile(filepath.Join(deepBase, fmt.Sprintf("f_%03d_%s.go", i, strings.Repeat("p", 80))), []byte("package p"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resByteGlob, err := Glob(context.Background(), globRequest{Pattern: "**/*.go", Root: deepDir})
	if err != nil {
		t.Fatalf("Glob byte-budget: %v", err)
	}
	if resByteGlob["Truncated"] != "true" || inlineJSONSize(t, resByteGlob) > modeltext.MaxInlineBytes {
		t.Fatalf("Glob byte-budget failed: Truncated=%q size=%d", resByteGlob["Truncated"], inlineJSONSize(t, resByteGlob))
	}
}
