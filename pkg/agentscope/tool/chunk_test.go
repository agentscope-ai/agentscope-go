package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/mcpprogress"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestWrapNonStreamingTool(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}`)
	ft := NewFunctionTool("test_tool", "test", schema, func(ctx context.Context, input map[string]any) (any, error) {
		return input["x"].(string) + " streamed", nil
	})

	st := WrapNonStreamingTool(ft)
	if !IsStreamingTool(st) {
		t.Fatal("WrapNonStreamingTool should return a StreamingTool")
	}

	ch, err := st.ExecuteStream(context.Background(), map[string]any{"x": "hello"})
	if err != nil {
		t.Fatal(err)
	}

	var chunks []ToolChunk
	for chunk := range ch {
		chunks = append(chunks, chunk)
	}

	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	if !chunks[0].IsFinal {
		t.Fatal("expected final chunk")
	}
	if chunks[0].State != message.ToolResultSuccess {
		t.Fatalf("state = %s, want success", chunks[0].State)
	}

	text := ""
	for _, b := range chunks[0].Content {
		if tb, ok := b.(message.TextBlock); ok {
			text = tb.Text
		}
	}
	if text != "hello streamed" {
		t.Fatalf("text = %q, want %q", text, "hello streamed")
	}
}

func TestCollectStreamKeepsOrdinaryMetadataAcrossMCPProgress(t *testing.T) {
	// An unrelated tool may already use the same string key.
	ordinary := map[string]any{"mcp_progress": "audit", "other": 42}
	ch := make(chan ToolChunk, 3)
	ch <- ToolChunk{Metadata: ordinary}
	ch <- ToolChunk{Metadata: map[string]any{mcpprogress.Name: mcpprogress.Update{Progress: 1}}}
	ch <- ToolChunk{IsFinal: true, State: message.ToolResultSuccess}
	close(ch)
	if got := CollectStream(ch).Metadata; !reflect.DeepEqual(got, ordinary) {
		t.Fatalf("collected metadata = %v, want %v", got, ordinary)
	}
	// A decorator can attach additional metadata to an update.
	mixed := map[string]any{mcpprogress.Name: mcpprogress.Update{Progress: 2}, "audit": 42}
	ch = make(chan ToolChunk, 2)
	ch <- ToolChunk{Metadata: mixed}
	ch <- ToolChunk{IsFinal: true, State: message.ToolResultSuccess}
	close(ch)
	if got := CollectStream(ch).Metadata; !reflect.DeepEqual(got, map[string]any{"audit": 42}) || len(mixed) != 2 {
		t.Fatalf("collected metadata = %v, original = %v", got, mixed)
	}
}

func TestCollectStream(t *testing.T) {
	ch := make(chan ToolChunk, 3)
	ch <- ToolChunk{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "part1"}},
	}
	ch <- ToolChunk{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "part2"}},
	}
	ch <- ToolChunk{
		Content:  []message.ContentBlock{message.TextBlock{Type: "text", Text: "part3"}},
		IsFinal:  true,
		State:    message.ToolResultSuccess,
		Metadata: map[string]any{"total": 3},
	}
	close(ch)

	resp := CollectStream(ch)
	if len(resp.Content) != 3 {
		t.Fatalf("expected 3 content blocks, got %d", len(resp.Content))
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("state = %s, want success", resp.State)
	}
	if resp.Metadata["total"] != 3 {
		t.Fatalf("metadata total = %v, want 3", resp.Metadata["total"])
	}
}

func TestIsStreamingTool(t *testing.T) {
	ft := NewFunctionTool("test", "test", nil, func(ctx context.Context, input map[string]any) (any, error) {
		return "ok", nil
	})

	if IsStreamingTool(ft) {
		t.Fatal("FunctionTool should not be a StreamingTool")
	}

	st := WrapNonStreamingTool(ft)
	if !IsStreamingTool(st) {
		t.Fatal("wrapped tool should be a StreamingTool")
	}
}

// TestCollectStream_ErrorStatePreserved locks in upstream fix #2178: once a
// final chunk reports ERROR, a trailing INTERRUPTED or DENIED final chunk must
// not overwrite it.
func TestCollectStream_ErrorStatePreserved(t *testing.T) {
	cases := []struct {
		name string
		late message.ToolResultState
	}{
		{"interrupted-after-error", message.ToolResultInterrupted},
		{"denied-after-error", message.ToolResultDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan ToolChunk, 2)
			ch <- ToolChunk{
				Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "boom"}},
				IsFinal: true,
				State:   message.ToolResultError,
			}
			ch <- ToolChunk{IsFinal: true, State: tc.late}
			close(ch)

			resp := CollectStream(ch)
			if resp.State != message.ToolResultError {
				t.Errorf("state = %q, want %q (ERROR must not be overwritten by %q)",
					resp.State, message.ToolResultError, tc.late)
			}
		})
	}
}

// A later SUCCESS final chunk still wins over an earlier ERROR only if the
// stream genuinely recovered; INTERRUPTED/DENIED are the guarded states.
func TestCollectStream_LateStateStillApplies(t *testing.T) {
	ch := make(chan ToolChunk, 2)
	ch <- ToolChunk{IsFinal: true, State: message.ToolResultInterrupted}
	ch <- ToolChunk{IsFinal: true, State: message.ToolResultSuccess}
	close(ch)
	resp := CollectStream(ch)
	if resp.State != message.ToolResultSuccess {
		t.Errorf("state = %q, want success", resp.State)
	}
}

func TestCollectStreamDataBlocks(t *testing.T) {
	for _, pointerSource := range []bool{false, true} {
		t.Run(map[bool]string{false: "value", true: "pointer"}[pointerSource], func(t *testing.T) {
			data := func(id, name, mediaType, encoded string) message.DataBlock {
				source := message.Base64Source{Type: "base64", MediaType: mediaType, Data: encoded}
				var src any = source
				if pointerSource {
					src = &source
				}
				return message.DataBlock{Type: "data", ID: id, Name: name, Source: src}
			}
			first := data("shared", "audio", "audio/wav", "YQ==")
			second := data("shared", "renamed", "", "YmM=")
			url := message.DataBlock{Type: "data", ID: "shared", Source: message.URLSource{Type: "url", URL: "https://example.com/audio"}}
			other := data("other", "", "image/png", "eA==")
			anonymous := data("", "", "audio/wav", "eg==")
			chunks := []ToolChunk{
				{Content: []message.ContentBlock{first, message.TextBlock{Type: "text", ID: "shared", Text: "hello"}, other, url, anonymous}},
				{Content: []message.ContentBlock{second, message.TextBlock{Type: "text", ID: "shared", Text: " world"}, url, anonymous}},
				{Content: []message.ContentBlock{data("shared", "", "audio/pcm", "ZA==")}, IsFinal: true, State: message.ToolResultSuccess, Metadata: map[string]any{"done": true}},
			}
			before, err := json.Marshal(chunks)
			if err != nil {
				t.Fatal(err)
			}
			ch := make(chan ToolChunk, len(chunks))
			for _, chunk := range chunks {
				ch <- chunk
			}
			close(ch)
			got := CollectStream(ch)
			want := []message.ContentBlock{
				data("shared", "renamed", "audio/pcm", "YWJjZA=="),
				message.TextBlock{Type: "text", ID: "shared", Text: "hello world"},
				other, url, anonymous, url, anonymous,
			}
			if !reflect.DeepEqual(got.Content, want) {
				t.Fatalf("content = %#v, want %#v", got.Content, want)
			}
			if got.State != message.ToolResultSuccess || got.Metadata["done"] != true {
				t.Fatalf("terminal result = %#v", got)
			}
			after, err := json.Marshal(chunks)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("input chunks were mutated")
			}
		})
	}
}

func TestCollectStreamDataPlaceholderPayloads(t *testing.T) {
	ch := make(chan ToolChunk, 2)
	for _, payload := range []string{"not-base64", "!"} {
		ch <- ToolChunk{Content: []message.ContentBlock{message.DataBlock{
			Type: "data", ID: "audio",
			Source: message.Base64Source{Type: "base64", MediaType: "audio/wav", Data: payload},
		}}}
	}
	close(ch)
	got := CollectStream(ch)
	if len(got.Content) != 1 {
		t.Fatalf("got %d blocks, want 1", len(got.Content))
	}
	if payload := got.Content[0].(message.DataBlock).Source.(message.Base64Source).Data; payload != "not-base64!" {
		t.Fatalf("payload = %q", payload)
	}
}

func TestCollectStreamPointerFragments(t *testing.T) {
	first := &message.TextBlock{ID: "x", Text: "a"}
	source := &message.Base64Source{MediaType: "image/png", Data: "YQ=="}
	image := &message.DataBlock{ID: "x", Source: source}
	originalText, originalImage, originalSource := *first, *image, *source
	next := message.TextBlock{Type: "text", ID: "x", Text: "b"}
	data := message.DataBlock{Type: "data", ID: "x", Source: message.Base64Source{Type: "base64", MediaType: "image/png", Data: "YmM="}}

	for _, tc := range []struct {
		name          string
		first, second []message.ContentBlock
		text, encoded string
	}{
		{"pointer first", []message.ContentBlock{first, image}, []message.ContentBlock{next, data}, "ab", "YWJj"},
		{"pointer last", []message.ContentBlock{next, data}, []message.ContentBlock{first, image}, "ba", "YmNh"},
		{"both pointers", []message.ContentBlock{first, image}, []message.ContentBlock{first, image}, "aa", "YWE="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan ToolChunk, 2)
			ch <- ToolChunk{Content: tc.first}
			ch <- ToolChunk{Content: tc.second, IsFinal: true}
			close(ch)
			got := CollectStream(ch)
			want := []message.ContentBlock{
				message.TextBlock{Type: "text", ID: "x", Text: tc.text},
				message.DataBlock{Type: "data", ID: "x", Source: message.Base64Source{Type: "base64", MediaType: "image/png", Data: tc.encoded}},
			}
			if !reflect.DeepEqual(got.Content, want) {
				t.Fatalf("content = %#v, want %#v", got.Content, want)
			}
			result := message.ToolResultBlock{Output: got.Content}
			if text := result.GetOutputText(); text != tc.text {
				t.Errorf("output text = %q, want %q", text, tc.text)
			}
			if *first != originalText || *image != originalImage || *source != originalSource {
				t.Error("input blocks changed")
			}
		})
	}
}

func TestCollectStreamKeepsUnmergedPointers(t *testing.T) {
	text := &message.TextBlock{Text: "anonymous"}
	url := &message.DataBlock{ID: "x", Source: &message.URLSource{URL: "https://example.com/image"}}
	image := &message.DataBlock{ID: "x", Source: &message.Base64Source{Data: "YQ=="}}
	var missing *message.TextBlock
	var absent *message.DataBlock
	blocks := []message.ContentBlock{
		text, text, missing, absent, url, image, url,
		&message.DataBlock{ID: "x", Source: (*message.Base64Source)(nil)},
	}
	ch := make(chan ToolChunk, 1)
	ch <- ToolChunk{Content: blocks, IsFinal: true}
	close(ch)
	got := CollectStream(ch)
	if len(got.Content) != len(blocks) {
		t.Fatalf("got %d blocks, want %d", len(got.Content), len(blocks))
	}
	for i, b := range blocks {
		if got.Content[i] != b {
			t.Errorf("block %d was replaced", i)
		}
	}
}
