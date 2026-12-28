package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// VideoResult is one generated video, referenced by URL. MediaType defaults
// to "video/mp4" when empty.
type VideoResult struct {
	URL       string `json:"url"`
	MediaType string `json:"media_type,omitempty"`
}

// VideoGenerateFunc runs a video generation request. The host provides the
// implementation (for example by adapting a videogen.Model); it must be safe
// for concurrent use.
type VideoGenerateFunc func(ctx context.Context, prompt string) (*VideoResult, error)

var videoGenSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"prompt": {
			"type": "string",
			"description": "Text description of the video to generate"
		}
	},
	"required": ["prompt"]
}`)

type videoGenTool struct {
	BaseTool
	generate VideoGenerateFunc
}

// NewVideoGenTool creates the video_gen tool: the model generates a video
// through a host-injected VideoGenerateFunc. Panics on a nil func, mirroring
// NewWebSearchTool. Concurrency-safe on the tool side; the VideoGenerateFunc
// must be too.
func NewVideoGenTool(generate VideoGenerateFunc) Tool {
	if generate == nil {
		panic("tool: NewVideoGenTool requires a non-nil generate func")
	}
	return &videoGenTool{
		BaseTool: BaseTool{
			ToolName:        "video_gen",
			ToolDescription: "Generate a video from a text prompt. Returns a video content block with a URL. Generation may take several minutes.",
			ToolSchema:      videoGenSchema,
			ReadOnly:        false,
			ConcurrencySafe: true,
		},
		generate: generate,
	}
}

func (t *videoGenTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return NewErrorResponse(fmt.Errorf("prompt is required")), nil
	}
	result, err := t.generate(ctx, prompt)
	if err != nil {
		return NewErrorResponse(fmt.Errorf("video_gen: %w", err)), nil
	}
	if result == nil || result.URL == "" {
		return NewErrorResponse(fmt.Errorf("video_gen: provider returned no video URL")), nil
	}
	mediaType := result.MediaType
	if mediaType == "" {
		mediaType = "video/mp4"
	}
	return &ToolResponse{
		Content: []message.ContentBlock{
			message.TextBlock{Type: "text", Text: "Generated 1 video."},
			message.DataBlock{
				Type:   "data",
				Source: message.URLSource{Type: "url", URL: result.URL, MediaType: mediaType},
			},
		},
		State: message.ToolResultSuccess,
	}, nil
}
