package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// ImageResult is one generated image. Exactly one of URL or Base64Data should
// be set; MediaType defaults to "image/png" when empty.
type ImageResult struct {
	URL        string `json:"url,omitempty"`
	Base64Data string `json:"base64_data,omitempty"`
	MediaType  string `json:"media_type,omitempty"`
}

// ImageGenerateFunc runs an image generation request. The host provides the
// implementation (for example by adapting an imagegen.Model); it must be safe
// for concurrent use.
type ImageGenerateFunc func(ctx context.Context, prompt string, count int) ([]ImageResult, error)

var imageGenSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"prompt": {
			"type": "string",
			"description": "Text description of the image to generate"
		},
		"count": {
			"type": "integer",
			"description": "Number of images (default 1, max 4)"
		}
	},
	"required": ["prompt"]
}`)

const (
	defaultImageGenCount = 1
	maxImageGenCount     = 4
)

type imageGenTool struct {
	BaseTool
	generate ImageGenerateFunc
}

// NewImageGenTool creates the image_gen tool: the model generates images
// through a host-injected ImageGenerateFunc, keeping provider credentials
// outside the tool. Panics on a nil func, mirroring NewWebSearchTool.
// Concurrency-safe on the tool side; the ImageGenerateFunc must be too.
func NewImageGenTool(generate ImageGenerateFunc) Tool {
	if generate == nil {
		panic("tool: NewImageGenTool requires a non-nil generate func")
	}
	return &imageGenTool{
		BaseTool: BaseTool{
			ToolName:        "image_gen",
			ToolDescription: "Generate images from a text prompt. Returns image content blocks (URL or base64).",
			ToolSchema:      imageGenSchema,
			ReadOnly:        false,
			ConcurrencySafe: true,
		},
		generate: generate,
	}
}

func (t *imageGenTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return NewErrorResponse(fmt.Errorf("prompt is required")), nil
	}
	count := defaultImageGenCount
	if v, ok := args["count"].(float64); ok && v > 0 {
		if v > maxImageGenCount {
			v = maxImageGenCount
		}
		if n := int64(v); n > maxImageGenCount {
			count = maxImageGenCount
		} else {
			count = int(n)
		}
	}
	results, err := t.generate(ctx, prompt, count)
	if err != nil {
		return NewErrorResponse(fmt.Errorf("image_gen: %w", err)), nil
	}
	if len(results) == 0 {
		return NewErrorResponse(fmt.Errorf("image_gen: provider returned no images")), nil
	}

	blocks := make([]message.ContentBlock, 0, len(results)+1)
	blocks = append(blocks, message.TextBlock{Type: "text", Text: fmt.Sprintf("Generated %d image(s).", len(results))})
	for _, result := range results {
		mediaType := result.MediaType
		if mediaType == "" {
			mediaType = "image/png"
		}
		switch {
		case result.URL != "":
			blocks = append(blocks, message.DataBlock{
				Type:   "data",
				Source: message.URLSource{Type: "url", URL: result.URL, MediaType: mediaType},
			})
		case result.Base64Data != "":
			blocks = append(blocks, message.DataBlock{
				Type:   "data",
				Source: message.Base64Source{Type: "base64", Data: result.Base64Data, MediaType: mediaType},
			})
		default:
			return NewErrorResponse(fmt.Errorf("image_gen: result has neither url nor base64_data")), nil
		}
	}
	return &ToolResponse{Content: blocks, State: message.ToolResultSuccess}, nil
}
