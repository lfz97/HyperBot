package functionTools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func findNamedTool(t *testing.T, tools []tool.Tool, name string) tool.CallableTool {
	t.Helper()
	for _, tl := range tools {
		if d := tl.Declaration(); d != nil && d.Name == name {
			ct, ok := tl.(tool.CallableTool)
			if !ok {
				t.Fatalf("%s is %T, want CallableTool", name, tl)
			}
			return ct
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func callToolJSON(t *testing.T, tl tool.CallableTool, payload any) map[string]string {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	raw, err := tl.Call(context.Background(), b)
	if err != nil {
		t.Fatalf("%s failed: %v", tl.Declaration().Name, err)
	}
	res, ok := raw.(map[string]string)
	if !ok {
		t.Fatalf("%s returned %T, want map[string]string", tl.Declaration().Name, raw)
	}
	return res
}

func TestWorkDirIsolationForFileAndFilesystemTools(t *testing.T) {
	ws := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "abs.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fileTools := GetFileOperationsToolsInDir(ws)
	fsTools := GetFileSystemToolsInDir(ws)

	writeTl := findNamedTool(t, fileTools, writeFileToolName)
	readTl := findNamedTool(t, fileTools, readFileToolName)
	editTl := findNamedTool(t, fileTools, editFileToolName)
	grepTl := findNamedTool(t, fileTools, grepToolName)
	statTl := findNamedTool(t, fileTools, fileStatToolName)
	diffTl := findNamedTool(t, fileTools, diffFilesToolName)
	delTl := findNamedTool(t, fileTools, deleteFileToolName)

	mkdirTl := findNamedTool(t, fsTools, makeDirToolName)
	listTl := findNamedTool(t, fsTools, listDirToolName)
	copyTl := findNamedTool(t, fsTools, copyPathToolName)
	moveTl := findNamedTool(t, fsTools, movePathToolName)
	globTl := findNamedTool(t, fsTools, globToolName)

	// 相对路径均落在 ws 下，而非进程 CWD
	callToolJSON(t, mkdirTl, map[string]any{"Path": "sub", "Parents": true})
	callToolJSON(t, writeTl, map[string]any{"Path": "sub/a.txt", "Content": "hello alpha\n"})
	if _, err := os.Stat(filepath.Join(ws, "sub", "a.txt")); err != nil {
		t.Fatalf("relative write did not land in workDir: %v", err)
	}

	readRes := callToolJSON(t, readTl, map[string]any{"Path": "sub/a.txt"})
	if readRes["ReadPath"] != "sub/a.txt" || !strings.Contains(readRes["Content"], "hello alpha") {
		t.Fatalf("unexpected read result: %+v", readRes)
	}

	callToolJSON(t, editTl, map[string]any{"Path": "sub/a.txt", "Old": "alpha", "New": "beta"})
	grepRes := callToolJSON(t, grepTl, map[string]any{"Path": "sub/a.txt", "Regex": "beta"})
	if !strings.Contains(grepRes["0"], "hello beta") {
		t.Fatalf("unexpected grep result: %+v", grepRes)
	}

	statRes := callToolJSON(t, statTl, map[string]any{"Path": "sub/a.txt"})
	if statRes["Name"] != "a.txt" {
		t.Fatalf("unexpected stat result: %+v", statRes)
	}

	callToolJSON(t, copyTl, map[string]any{"Src": "sub/a.txt", "Dst": "sub/b.txt"})
	diffRes := callToolJSON(t, diffTl, map[string]any{"PathA": "sub/a.txt", "PathB": "sub/b.txt"})
	if diffRes["Diff"] != "" {
		t.Fatalf("expected empty diff after copy, got %q", diffRes["Diff"])
	}

	callToolJSON(t, moveTl, map[string]any{"OldPath": "sub/b.txt", "NewPath": "sub/c.txt"})
	listRes := callToolJSON(t, listTl, map[string]any{"Path": ""})
	if !strings.Contains(listRes["Files"], `"Name":"sub"`) {
		t.Fatalf("default list_dir did not target workDir: %+v", listRes)
	}

	globRes := callToolJSON(t, globTl, map[string]any{"Regex": `\.txt$`, "Depth": -1})
	if !strings.Contains(globRes["Matches"], "c.txt") {
		t.Fatalf("default glob did not walk workDir: %+v", globRes)
	}

	// 绝对路径仍可直接访问 workDir 之外的文件
	absRead := callToolJSON(t, readTl, map[string]any{"Path": outsideFile})
	if !strings.Contains(absRead["Content"], "outside") {
		t.Fatalf("absolute path read failed: %+v", absRead)
	}

	callToolJSON(t, delTl, map[string]any{"Path": "sub/c.txt"})
	if _, err := os.Stat(filepath.Join(ws, "sub", "c.txt")); !os.IsNotExist(err) {
		t.Fatalf("relative delete failed, stat err = %v", err)
	}
}

func TestWorkDirIsolationForViewImage(t *testing.T) {
	ws := t.TempDir()
	imgPath := filepath.Join(ws, "rel.png")
	if err := os.WriteFile(imgPath, makePNG(t, 16, 16, false), 0o644); err != nil {
		t.Fatal(err)
	}
	viewTl := findNamedTool(t, GetViewImageToolsInDir(ws), ViewImageToolName)
	res := callToolJSON(t, viewTl, map[string]any{"Path": "rel.png"})
	t.Cleanup(func() {
		if tmp := res[viewImageFileKey]; tmp != "" {
			_ = os.Remove(tmp)
		}
	})
	if res[viewImagePathKey] != "rel.png" || res[viewImageFormatKey] != "png" {
		t.Fatalf("view_image relative path in workDir returned %+v", res)
	}
}
