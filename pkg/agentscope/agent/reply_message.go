package agent

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// ReplyStreamMessage starts a fresh streaming reply with one native user
// message containing text, data, or both. It follows ReplyStream's streaming,
// permission, and recovery semantics. WithThreadInput tags the stored message
// and advances the thread cursor before model inference.
//
// OnReply receives the concatenated text in UserInput. It can reject the
// reply, but rewriting UserInput ends the typed reply with an error. The
// message and its blocks are copied. Nested metadata values remain read-only.
func (a *UnifiedAgent) ReplyStreamMessage(ctx context.Context, input *message.Msg) (<-chan event.Event, error) {
	if input == nil || input.Role != message.RoleUser || len(input.Content) == 0 {
		return nil, fmt.Errorf("agent %s: expected a nonempty user message", a.name)
	}
	msg := copyReplyMessage(input)
	msg.Content = slices.Clone(input.Content)
	for i, block := range msg.Content {
		content, err := copyReplyBlock(block)
		if err != nil {
			return nil, fmt.Errorf("agent %s: user message block %d: %w", a.name, i, err)
		}
		msg.Content[i] = content
	}
	return a.replyStream(ctx, replyMessageText(msg), msg, false, true)
}

func copyReplyMessage(input *message.Msg) *message.Msg {
	msg := *input
	msg.Metadata = maps.Clone(input.Metadata)
	if input.Usage != nil {
		usage := *input.Usage
		msg.Usage = &usage
	}
	return &msg
}

func replyMessageText(msg *message.Msg) string {
	if text := msg.GetTextContent("\n"); text != nil {
		return *text
	}
	return ""
}

func copyReplyBlock(block message.ContentBlock) (message.ContentBlock, error) {
	switch b := block.(type) {
	case message.TextBlock:
		b.Type = string(message.ContentBlockText)
		return b, nil
	case *message.TextBlock:
		if b != nil {
			return copyReplyBlock(*b)
		}
	case message.DataBlock:
		return copyReplyDataBlock(b)
	case *message.DataBlock:
		if b != nil {
			return copyReplyDataBlock(*b)
		}
	}
	return nil, fmt.Errorf("expected a text or data block, got %T", block)
}

func copyReplyDataBlock(block message.DataBlock) (message.ContentBlock, error) {
	block.Type = string(message.ContentBlockData)
	switch source := block.Source.(type) {
	case message.Base64Source:
		source.Type = "base64"
		block.Source = source
		return block, nil
	case message.URLSource:
		source.Type = "url"
		block.Source = source
		return block, nil
	case *message.Base64Source:
		if source != nil {
			block.Source = *source
			return copyReplyDataBlock(block)
		}
	case *message.URLSource:
		if source != nil {
			block.Source = *source
			return copyReplyDataBlock(block)
		}
	}
	return nil, fmt.Errorf("expected a base64 or URL source, got %T", block.Source)
}
