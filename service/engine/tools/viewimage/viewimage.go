package viewimage

import (
	"context"
	"errors"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// ToolName is the model-visible name of the image viewing tool.
const ToolName = "view"

// MarkerPrefix identifies the user message the engine creates to carry image
// content parts after a view tool result. Consumers that treat the last user
// message as a query (for example memory retrieval) should skip it.
const MarkerPrefix = "[view] attached "

const description = `Load local image files so you can see their contents.
Pass all images you need in a single call; they are delivered together in one follow-up user message.
Supported formats: png, jpg, jpeg, webp, non-animated gif.
Use this only for images. For text or code files use the file reading tools instead.`

// Tool is a declaration-only tool. The engine installs a tool execution
// filter that defers every view call, loads the requested images itself, and
// continues the turn with tool results followed by a user message carrying the
// images. Call exists only as a safety net if the filter is ever bypassed.
type Tool struct{}

// New returns the view tool declaration.
func New() Tool { return Tool{} }

// Declaration implements tool.Tool.
func (Tool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        ToolName,
		Description: description,
		InputSchema: &tool.Schema{
			Type: "object",
			Properties: map[string]*tool.Schema{
				"paths": {
					Type:        "array",
					Description: "Local image file paths, absolute or relative to the current working directory.",
					Items:       &tool.Schema{Type: "string"},
				},
				"detail": {
					Type:        "string",
					Description: "Image detail level: low, high, or auto. Defaults to auto.",
					Enum:        []any{"low", "high", "auto"},
					Default:     "auto",
				},
			},
			Required: []string{"paths"},
		},
	}
}

// Call implements tool.CallableTool. Normal runs never reach it because the
// execution filter defers view calls to the engine.
func (Tool) Call(context.Context, []byte) (any, error) {
	return nil, errors.New("view is handled by the engine, not by the tool runtime")
}
