package tool

import (
	"context"
	"errors"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestVideoGenToolNilFuncPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for nil generate func")
		}
	}()
	NewVideoGenTool(nil)
}

func TestVideoGenToolSuccess(t *testing.T) {
	var gotPrompt string
	toolUnderTest := NewVideoGenTool(func(_ context.Context, prompt string) (*VideoResult, error) {
		gotPrompt = prompt
		return &VideoResult{URL: "https://cdn.example.com/v.mp4"}, nil
	})
	if toolUnderTest.Name() != "video_gen" || !toolUnderTest.IsConcurrencySafe() {
		t.Errorf("tool metadata wrong")
	}
	resp, err := toolUnderTest.Execute(context.Background(), map[string]any{"prompt": "sunset"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if resp.State != message.ToolResultSuccess || gotPrompt != "sunset" {
		t.Fatalf("state = %v prompt = %q", resp.State, gotPrompt)
	}
	if len(resp.Content) != 2 {
		t.Fatalf("expected text + data block, got %d", len(resp.Content))
	}
	block, ok := resp.Content[1].(message.DataBlock)
	if !ok {
		t.Fatalf("block type %T", resp.Content[1])
	}
	source, ok := block.Source.(message.URLSource)
	if !ok || source.URL != "https://cdn.example.com/v.mp4" || source.MediaType != "video/mp4" {
		t.Errorf("source = %+v", block.Source)
	}
}

func TestVideoGenToolValidationAndErrors(t *testing.T) {
	providerErr := errors.New("provider down")
	toolUnderTest := NewVideoGenTool(func(context.Context, string) (*VideoResult, error) {
		return nil, providerErr
	})
	resp, _ := toolUnderTest.Execute(context.Background(), map[string]any{"prompt": " "})
	if resp.State != message.ToolResultError {
		t.Fatal("expected error for missing prompt")
	}
	resp, _ = toolUnderTest.Execute(context.Background(), map[string]any{"prompt": "p"})
	if resp.State != message.ToolResultError {
		t.Fatal("expected provider error state")
	}

	empty := NewVideoGenTool(func(context.Context, string) (*VideoResult, error) {
		return &VideoResult{}, nil
	})
	resp, _ = empty.Execute(context.Background(), map[string]any{"prompt": "p"})
	if resp.State != message.ToolResultError {
		t.Fatal("expected error for missing video URL")
	}
}
