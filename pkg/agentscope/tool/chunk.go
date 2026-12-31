package tool

import (
	"context"
	"encoding/base64"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/mcpprogress"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// ToolChunk represents a piece of streaming output from a tool execution.
type ToolChunk struct {
	// Content contains the content blocks for this chunk.
	Content []message.ContentBlock

	// Metadata holds per-chunk metadata (e.g. progress info).
	Metadata map[string]any

	// IsFinal marks this as the last chunk in the stream.
	IsFinal bool

	// State indicates the tool result state (set on the final chunk).
	State message.ToolResultState
}

// StreamingTool is an optional interface that tools can implement to support
// streaming responses. Tools that implement this interface can yield partial
// results as they become available.
type StreamingTool interface {
	Tool

	// ExecuteStream starts a streaming execution and returns a channel of
	// ToolChunks. The channel is closed when the execution completes.
	// The final chunk should have IsFinal=true and State set.
	ExecuteStream(ctx context.Context, input map[string]any) (<-chan ToolChunk, error)
}

// WrapNonStreamingTool adapts a non-streaming Tool into a StreamingTool by
// calling Execute once and returning the result as a single final chunk.
func WrapNonStreamingTool(t Tool) StreamingTool {
	return &nonStreamingAdapter{Tool: t}
}

type nonStreamingAdapter struct {
	Tool
}

func (a *nonStreamingAdapter) ExecuteStream(ctx context.Context, input map[string]any) (<-chan ToolChunk, error) {
	ch := make(chan ToolChunk, 1)
	go func() {
		defer close(ch)
		resp, err := a.Tool.Execute(ctx, input)
		if err != nil {
			ch <- ToolChunk{
				Content: []message.ContentBlock{message.TextBlock{
					Type: "text",
					Text: err.Error(),
				}},
				IsFinal: true,
				State:   message.ToolResultError,
			}
			return
		}
		ch <- ToolChunk{
			Content:  resp.Content,
			Metadata: resp.Metadata,
			IsFinal:  true,
			State:    resp.State,
		}
	}()
	return ch, nil
}

// IsStreamingTool reports whether a Tool also implements StreamingTool.
func IsStreamingTool(t Tool) bool {
	_, ok := t.(StreamingTool)
	return ok
}

// CollectStream reads all chunks from a streaming tool execution and assembles
// them into a single ToolResponse. Text deltas and base64 DataBlock fragments
// are merged by nonempty ID within their block type, retaining first-seen order.
// Both pointer and value blocks participate. Merged blocks are values.
// URL sources and blocks without IDs remain separate.
func CollectStream(ch <-chan ToolChunk) *ToolResponse {
	var allContent []message.ContentBlock
	// Track TextBlock positions by ID so we can merge subsequent deltas.
	textBlockIndex := make(map[string]int) // ID -> index in allContent
	dataBlockIndex := make(map[string]int)
	var lastMeta map[string]any
	var lastState message.ToolResultState

	for chunk := range ch {
		for _, block := range chunk.Content {
			value := chunkBlockValue(block)
			tb, isText := value.(message.TextBlock)
			if isText && tb.ID != "" {
				if idx, exists := textBlockIndex[tb.ID]; exists {
					// Merge: append text to existing block with same ID
					existing := chunkBlockValue(allContent[idx]).(message.TextBlock)
					existing.Text += tb.Text
					allContent[idx] = existing
					continue
				}
				// First time seeing this ID; record its position
				textBlockIndex[tb.ID] = len(allContent)
			}

			if db, ok := value.(message.DataBlock); ok && db.ID != "" {
				if src, ok := chunkBase64Source(db.Source); ok {
					if idx, exists := dataBlockIndex[db.ID]; exists {
						existing := chunkBlockValue(allContent[idx]).(message.DataBlock)
						previous, _ := chunkBase64Source(existing.Source)
						left, leftErr := base64.StdEncoding.DecodeString(previous.Data)
						right, rightErr := base64.StdEncoding.DecodeString(src.Data)
						if leftErr == nil && rightErr == nil {
							previous.Data = base64.StdEncoding.EncodeToString(append(left, right...))
						} else {
							// Match upstream compatibility for placeholder payloads.
							previous.Data += src.Data
						}
						if src.MediaType != "" {
							previous.MediaType = src.MediaType
						}
						if db.Name != "" {
							existing.Name = db.Name
						}
						if _, pointer := existing.Source.(*message.Base64Source); pointer {
							existing.Source = &previous
						} else {
							existing.Source = previous
						}
						allContent[idx] = existing
						continue
					}
					dataBlockIndex[db.ID] = len(allContent)
				}
			}
			allContent = append(allContent, block)
		}
		if meta, _, _ := mcpprogress.Split(chunk.Metadata); meta != nil {
			lastMeta = meta
		}
		if chunk.IsFinal {
			// Preserve an ERROR state: a trailing INTERRUPTED/DENIED final
			// chunk must not overwrite it (upstream fix #2178).
			if lastState == message.ToolResultError &&
				(chunk.State == message.ToolResultInterrupted || chunk.State == message.ToolResultDenied) {
				continue
			}
			lastState = chunk.State
		}
	}

	if lastState == "" {
		lastState = message.ToolResultSuccess
	}

	return &ToolResponse{
		Content:  allContent,
		State:    lastState,
		Metadata: lastMeta,
	}
}

// Use value copies for merging so text and media readers can consume the
// result. CollectStream keeps the original block until another fragment joins it.
func chunkBlockValue(block message.ContentBlock) message.ContentBlock {
	switch b := block.(type) {
	case *message.TextBlock:
		if b != nil {
			out := *b
			out.Type = string(message.ContentBlockText)
			return out
		}
	case *message.DataBlock:
		if b != nil {
			out := *b
			out.Type = string(message.ContentBlockData)
			if src, ok := chunkBase64Source(out.Source); ok {
				src.Type = "base64"
				out.Source = src
			}
			return out
		}
	}
	return block
}

// Return a value copy so merging never changes a source owned by an input chunk.
func chunkBase64Source(source any) (message.Base64Source, bool) {
	switch src := source.(type) {
	case message.Base64Source:
		return src, true
	case *message.Base64Source:
		if src != nil {
			return *src, true
		}
	}
	return message.Base64Source{}, false
}
