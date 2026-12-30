package functions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"HyperBot/service/engine/tools/modeltext"
	"HyperBot/service/fsutil"

	"github.com/pmezard/go-difflib/difflib"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func boundedDiffResult(text string) map[string]string {
	budget := modeltext.MaxInlineBytes - modeltext.OverheadReserve
	if modeltext.Size(text) <= budget {
		return map[string]string{"Diff": text}
	}
	trimmed := modeltext.ShrinkToBudget("", []byte(text), budget)
	if idx := strings.LastIndexByte(trimmed, '\n'); idx > 0 {
		trimmed = trimmed[:idx]
	}
	return map[string]string{
		"Diff":      trimmed,
		"Truncated": "true",
		"Note": fmt.Sprintf(
			"Diff truncated at the %d-byte inline budget (original %d bytes).",
			modeltext.MaxInlineBytes, len(text),
		),
	}
}

type writeFileRequest struct {
	Path    string `json:"Path" jsonschema:"description=Path of the file to write."`
	Content string `json:"Content" jsonschema:"description=Content to write into the file."`
	Append  bool   `json:"Append" jsonschema:"description=Enable append mode. Defaults to false which overwrites the whole file; true appends to the end of the file."`
}

func writeFileInDir(_ context.Context, workDir string, req writeFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	target := resolvePath(workDir, req.Path)
	if !req.Append {
		if _, err := os.Stat(filepath.Dir(target)); err != nil {
			return nil, err
		}
		perm := os.FileMode(0644)
		if info, statErr := os.Stat(target); statErr == nil {
			perm = info.Mode().Perm()
		}
		if err := fsutil.WriteFileAtomic(target, []byte(req.Content), perm); err != nil {
			return nil, err
		}
		return map[string]string{
			"BytesWritten": strconv.Itoa(len(req.Content)),
		}, nil
	}

	fd, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, err
	}
	defer fd.Close()

	length, err := fd.WriteString(req.Content)
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"BytesWritten": strconv.Itoa(length),
	}, nil
}

type editFileRequest struct {
	Path       string `json:"Path" jsonschema:"description=Path of the file to edit."`
	Old        string `json:"Old" jsonschema:"description=The old content to be replaced."`
	New        string `json:"New" jsonschema:"description=The new content to replace it with."`
	ReplaceAll bool   `json:"ReplaceAll" jsonschema:"description=Replace every match in the file. Defaults to false which only allows a unique match (multiple matches return an error); set true to replace all occurrences."`
}

func editFileInDir(_ context.Context, workDir string, req editFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Old == "" {
		return nil, errors.New("`Old` cannot be empty")
	}
	target := resolvePath(workDir, req.Path)
	perm := os.FileMode(0644)
	if info, statErr := os.Stat(target); statErr == nil {
		perm = info.Mode().Perm()
	}
	oldBytes, err := os.ReadFile(target)
	if err != nil {
		return nil, err
	}
	oldContent := string(oldBytes)

	count := strings.Count(oldContent, req.Old)
	if count == 0 {
		return nil, errors.New("`Old` content not found in file")
	}
	if !req.ReplaceAll && count > 1 {
		return nil, errors.New("multiple matches found for `Old`, but `ReplaceAll` is false")
	}

	newContent := strings.ReplaceAll(oldContent, req.Old, req.New)
	err = fsutil.WriteFileAtomic(target, []byte(newContent), perm)
	if err != nil {
		return nil, err
	}

	diff := difflib.UnifiedDiff{
		A:        difflib.SplitLines(oldContent),
		B:        difflib.SplitLines(newContent),
		FromFile: req.Path,
		ToFile:   req.Path,
		Context:  3,
	}
	text, err := difflib.GetUnifiedDiffString(diff)
	if err != nil {
		return nil, err
	}
	return boundedDiffResult(text), nil
}

type deleteFileRequest struct {
	Path string `json:"Path" jsonschema:"description=Path of the file or directory to delete."`
}

func deleteFileInDir(_ context.Context, workDir string, req deleteFileRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	err := os.RemoveAll(resolvePath(workDir, req.Path))
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Deleted": req.Path,
	}, nil
}

type fileStatRequest struct {
	Path string `json:"Path" jsonschema:"description=Path of the file or directory to inspect."`
}

func fileStatInDir(_ context.Context, workDir string, req fileStatRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	info, err := os.Stat(resolvePath(workDir, req.Path))
	if err != nil {
		return nil, err
	}
	return newFileInfo(info).toStatMap(), nil
}

type diffFilesRequest struct {
	PathA string `json:"PathA" jsonschema:"description=Path of the first file to compare."`
	PathB string `json:"PathB" jsonschema:"description=Path of the second file to compare."`
}

func diffFilesInDir(_ context.Context, workDir string, req diffFilesRequest) (map[string]string, error) {
	if req.PathA == "" || req.PathB == "" {
		return nil, errors.New("`PathA` and `PathB` cannot be empty")
	}
	pathA := resolvePath(workDir, req.PathA)
	pathB := resolvePath(workDir, req.PathB)
	if pathA == pathB {
		return map[string]string{
			"Message": "The two paths are the same, no differences.",
		}, nil
	}
	fileA_bytes, err := os.ReadFile(pathA)
	if err != nil {
		return nil, err
	}
	fileB_bytes, err := os.ReadFile(pathB)
	if err != nil {
		return nil, err
	}

	diff := difflib.UnifiedDiff{
		A:        difflib.SplitLines(string(fileA_bytes)),
		B:        difflib.SplitLines(string(fileB_bytes)),
		FromFile: filepath.Base(req.PathA),
		ToFile:   filepath.Base(req.PathB),
		Context:  3,
	}
	text, err := difflib.GetUnifiedDiffString(diff)
	if err != nil {
		return nil, err
	}
	return boundedDiffResult(text), nil
}

const (
	WriteFileToolName  string = "write_file"
	ReadFileToolName   string = "read_file"
	EditFileToolName   string = "edit_file"
	GrepToolName       string = "grep"
	DeleteFileToolName string = "delete_file"
	FileStatToolName   string = "file_stat"
	DiffFilesToolName  string = "diff_files"
)

// GetFileOperationsTools 返回默认工作目录下的文件操作工具列表。
func GetFileOperationsTools() []tool.Tool {
	return GetFileOperationsToolsInDir("")
}

// GetFileOperationsToolsInDir 返回绑定了相对路径工作目录 workDir 的文件操作工具列表。
func GetFileOperationsToolsInDir(workDir string) []tool.Tool {
	writeFileTool := function.NewFunctionTool(
		func(ctx context.Context, req writeFileRequest) (map[string]string, error) {
			return writeFileInDir(ctx, workDir, req)
		},
		function.WithName(WriteFileToolName),
		function.WithDescription("Write content to the specified file. The file is created if it does not exist and overwritten if it does."),
	)
	readFileTool := function.NewFunctionTool(
		func(ctx context.Context, req readFileRequest) (map[string]string, error) {
			return readFileInDir(ctx, workDir, req)
		},
		function.WithName(ReadFileToolName),
		function.WithDescription("Read content from the specified file. Supports two modes: (1) line-range mode (default, or with 1-based StartLine and optional Limit), returning line-numbered Content and NextLine; (2) byte-pagination mode (with Offset/Bytes, e.g. for reading large command output tails), returning raw Content and NextOffset. Both modes enforce the 64KB inline JSON budget."),
	)
	editFileTool := function.NewFunctionTool(
		func(ctx context.Context, req editFileRequest) (map[string]string, error) {
			return editFileInDir(ctx, workDir, req)
		},
		function.WithName(EditFileToolName),
		function.WithDescription("Edit the specified file by replacing old content with new content. By default only a unique match may be replaced (multiple matches return an error); set `ReplaceAll` to true to replace every occurrence."),
	)
	grepTool := function.NewFunctionTool(
		func(ctx context.Context, req grepRequest) (map[string]string, error) {
			return grepInDir(ctx, workDir, req)
		},
		function.WithName(GrepToolName),
		function.WithDescription("Search the specified file with a regular expression and return the line numbers and full matching lines (overly long lines are truncated around the match with '…'). Uses Go RE2 syntax: lookahead, lookbehind and backreference are not supported. `.` does not match newlines by default; use `(?s)` to match across lines. `^` and `$` match the start and end of the whole text by default; use `(?m)` to match line starts and ends. The result is capped at the inline budget: when truncated, `Truncated` is true and `TotalMatches` reports the total count."),
	)
	deleteFileTool := function.NewFunctionTool(
		func(ctx context.Context, req deleteFileRequest) (map[string]string, error) {
			return deleteFileInDir(ctx, workDir, req)
		},
		function.WithName(DeleteFileToolName),
		function.WithDescription("Delete the specified file or directory. Directories are removed recursively, so use this with caution."),
	)
	fileStatTool := function.NewFunctionTool(
		func(ctx context.Context, req fileStatRequest) (map[string]string, error) {
			return fileStatInDir(ctx, workDir, req)
		},
		function.WithName(FileStatToolName),
		function.WithDescription("Get information about the specified file or directory, including name, size, whether it is a directory, permission mode and modification time."),
	)
	diffFilesTool := function.NewFunctionTool(
		func(ctx context.Context, req diffFilesRequest) (map[string]string, error) {
			return diffFilesInDir(ctx, workDir, req)
		},
		function.WithName(DiffFilesToolName),
		function.WithDescription("Compare two files and return the differences in unified diff format."),
	)
	return []tool.Tool{writeFileTool, readFileTool, editFileTool, grepTool, deleteFileTool, fileStatTool, diffFilesTool}
}
