package tool

import (
	"context"
	"errors"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestImageGenToolNilFuncPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for nil generate func")
		}
	}()
	NewImageGenTool(nil)
}

func TestImageGenToolSuccessBlocks(t *testing.T) {
	var gotPrompt string
	var gotCount int
	toolUnderTest := NewImageGenTool(func(_ context.Context, prompt string, count int) ([]ImageResult, error) {
		gotPrompt, gotCount = prompt, count
		return []ImageResult{
			{URL: "https://cdn.example.com/a.png"},
			{Base64Data: "aGVsbG8=", MediaType: "image/jpeg"},
		}, nil
	})
	if toolUnderTest.Name() != "image_gen" || toolUnderTest.IsReadOnly() || !toolUnderTest.IsConcurrencySafe() {
		t.Errorf("tool metadata wrong")
	}
	resp, err := toolUnderTest.Execute(context.Background(), map[string]any{"prompt": "a cat", "count": float64(2)})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("state = %v", resp.State)
	}
	if gotPrompt != "a cat" || gotCount != 2 {
		t.Errorf("generate args = %q, %d", gotPrompt, gotCount)
	}
	if len(resp.Content) != 3 {
		t.Fatalf("expected text + 2 data blocks, got %d", len(resp.Content))
	}
	first, ok := resp.Content[1].(message.DataBlock)
	if !ok {
		t.Fatalf("block 1 type %T", resp.Content[1])
	}
	urlSource, ok := first.Source.(message.URLSource)
	if !ok || urlSource.URL != "https://cdn.example.com/a.png" || urlSource.MediaType != "image/png" {
		t.Errorf("url source = %+v", first.Source)
	}
	second := resp.Content[2].(message.DataBlock)
	b64Source, ok := second.Source.(message.Base64Source)
	if !ok || b64Source.Data != "aGVsbG8=" || b64Source.MediaType != "image/jpeg" {
		t.Errorf("base64 source = %+v", second.Source)
	}
}

func TestImageGenToolCountClamp(t *testing.T) {
	for _, input := range []float64{99, 1e300} {
		var gotCount int
		toolUnderTest := NewImageGenTool(func(_ context.Context, _ string, count int) ([]ImageResult, error) {
			gotCount = count
			return []ImageResult{{URL: "https://example.com/x.png"}}, nil
		})
		if _, err := toolUnderTest.Execute(context.Background(), map[string]any{"prompt": "p", "count": input}); err != nil {
			t.Fatal(err)
		}
		if gotCount != maxImageGenCount {
			t.Errorf("count %g not clamped: %d", input, gotCount)
		}
	}
	var gotCount int
	toolUnderTest := NewImageGenTool(func(_ context.Context, _ string, count int) ([]ImageResult, error) {
		gotCount = count
		return []ImageResult{{URL: "https://example.com/x.png"}}, nil
	})
	if _, err := toolUnderTest.Execute(context.Background(), map[string]any{"prompt": "p"}); err != nil {
		t.Fatal(err)
	}
	if gotCount != defaultImageGenCount {
		t.Errorf("default count = %d", gotCount)
	}
}

func TestImageGenToolValidationAndErrors(t *testing.T) {
	providerErr := errors.New("quota exceeded")
	toolUnderTest := NewImageGenTool(func(context.Context, string, int) ([]ImageResult, error) {
		return nil, providerErr
	})
	resp, _ := toolUnderTest.Execute(context.Background(), map[string]any{"prompt": "  "})
	if resp == nil || resp.State != message.ToolResultError {
		t.Fatalf("expected error state for missing prompt")
	}
	resp, _ = toolUnderTest.Execute(context.Background(), map[string]any{"prompt": "p"})
	if resp.State != message.ToolResultError || !errors.Is(providerErr, providerErr) {
		t.Fatalf("expected provider error state")
	}

	empty := NewImageGenTool(func(context.Context, string, int) ([]ImageResult, error) {
		return nil, nil
	})
	resp, _ = empty.Execute(context.Background(), map[string]any{"prompt": "p"})
	if resp.State != message.ToolResultError {
		t.Fatalf("expected error for empty results")
	}

	invalid := NewImageGenTool(func(context.Context, string, int) ([]ImageResult, error) {
		return []ImageResult{{MediaType: "image/png"}}, nil
	})
	resp, _ = invalid.Execute(context.Background(), map[string]any{"prompt": "p"})
	if resp.State != message.ToolResultError {
		t.Fatalf("expected error for result without url/base64")
	}
}
