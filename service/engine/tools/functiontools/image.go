package functionTools

import (
	"context"
	"errors"
	"github.com/h2non/filetype"
	"os"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	ViewImageToolName string = "view"
)

func ViewImage(ctx context.Context, req struct {
	Path string `json:"path" jsonschema:"description=Path of the image file to view."`
}) (map[string]string, error) {

	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	buf, err := os.ReadFile(req.Path)
	if err != nil {
		return nil, errors.New("Read image file failed : " + err.Error())
	}
	if filetype.IsImage(buf) {
		kind, _ := filetype.Match(buf)

		if kind == filetype.Unknown {
			return nil, errors.New("Unknown file MIME type")
		}
		return map[string]string{
			"path": req.Path,
			"type": kind.MIME.Value,
		}, nil
	} else {
		return nil, errors.New("This file is not an image.")
	}
}

// 获取文件系统相关工具集合
func GetImageTools() []tool.Tool {
	Viewtool := function.NewFunctionTool(
		ViewImage,
		function.WithName(ViewImageToolName),
		function.WithDescription("View the image file"),
	)

	return []tool.Tool{Viewtool}
}
