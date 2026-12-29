package agent

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

type typedReplyModel struct {
	recoveryModel
	inputs []*message.Msg
}

func (m *typedReplyModel) ChatStream(_ context.Context, messages []*message.Msg, _ ...model.CallOption) (<-chan model.ChatResponse, error) {
	for _, msg := range messages {
		if msg.Role == message.RoleUser {
			m.inputs = append(m.inputs, msg)
		}
	}
	stream := make(chan model.ChatResponse, 2)
	stream <- model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "do"}}}
	stream <- model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true}
	close(stream)
	return stream, nil
}

func TestReplyStreamMessage(t *testing.T) {
	image := message.DataBlock{Type: "data", ID: "image", Detail: "high", Source: message.Base64Source{Type: "base64", Data: "aW1hZ2U=", MediaType: "image/png"}}
	urlImage := message.DataBlock{Type: "data", ID: "linked-image", Source: message.URLSource{Type: "url", URL: "https://example.com/image.png", MediaType: "image/png"}}
	for _, tt := range []struct {
		name   string
		blocks []message.ContentBlock
	}{
		{"attachment_only", []message.ContentBlock{image}},
		{"text_and_image", []message.ContentBlock{message.TextBlock{Type: "text", ID: "caption", Text: "Describe this image."}, urlImage}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var checkpoint []byte
			saver := &recoveryHookSaver{fakeStateSaver: newFakeStateSaver(), hook: func(state *AgentState) error {
				if checkpoint == nil && state.ReplyRecovery != nil && state.ReplyRecovery.Active {
					var err error
					checkpoint, err = json.Marshal(state)
					return err
				}
				return nil
			}}
			provider := &typedReplyModel{}
			a := NewUnifiedAgent("bot", "prompt", provider, WithStateSaver(saver), WithReplyRecovery())
			var inputBlocks []message.ContentBlock
			if tt.name == "attachment_only" {
				source := image.Source.(message.Base64Source)
				source.Type = ""
				inputBlocks = []message.ContentBlock{&message.DataBlock{ID: image.ID, Detail: image.Detail, Source: &source}}
			} else {
				caption := tt.blocks[0].(message.TextBlock)
				source := urlImage.Source.(message.URLSource)
				inputBlocks = []message.ContentBlock{&caption, message.DataBlock{ID: urlImage.ID, Source: &source}}
			}
			input := message.UserMsg("reader", inputBlocks)
			input.Usage = &message.Usage{InputTokens: 3}
			input.Metadata = types.JSONObject{"request": "original"}
			stream, err := a.ReplyStreamMessage(WithThreadInput(ctx, 7), input)
			if err != nil {
				t.Fatal(err)
			}
			replyID := checkTypedReplyStream(t, stream)
			checkTypedReplyInput(t, provider.inputs, input.ID, tt.blocks)
			if block, ok := inputBlocks[0].(*message.DataBlock); ok {
				if _, pointer := block.Source.(*message.Base64Source); !pointer || block.Type != "" {
					t.Fatal("normalizing the image modified the caller's block")
				}
			}
			input.Usage.InputTokens = 99
			input.Metadata["request"] = "updated"
			if provider.inputs[0].Metadata["request"] != "original" {
				t.Fatal("mutating the caller's metadata map changed the owned reply message")
			}
			if provider.inputs[0].Usage.InputTokens != 3 {
				t.Fatal("mutating caller usage changed the owned reply message")
			}
			if _, tagged := input.Metadata[ThreadSeqMetadataKey]; tagged {
				t.Fatal("thread input tag changed the caller's message")
			}

			var saved AgentState
			if err := json.Unmarshal(checkpoint, &saved); err != nil {
				t.Fatal(err)
			}
			if saved.ThreadCursor != 7 || saved.ReplyID != replyID || saved.ReplyRecovery == nil || !saved.ReplyRecovery.Active {
				t.Fatalf("first checkpoint did not contain the active reply and thread cursor: %+v", saved)
			}
			checkTypedReplyInput(t, saved.Context, input.ID, tt.blocks)
			if seq, ok := ThreadSeqOf(saved.Context[0]); !ok || seq != 7 {
				t.Fatalf("restored input lost thread sequence: %d, %t", seq, ok)
			}

			resumedProvider := &typedReplyModel{}
			resumed := NewUnifiedAgent("bot", "prompt", resumedProvider, WithState(&saved), WithStateSaver(newFakeStateSaver()), WithReplyRecovery())
			stream, err = resumed.ResumeReplyStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := checkTypedReplyStream(t, stream); got != replyID {
				t.Fatalf("resumed reply ID = %q, want %q", got, replyID)
			}
			checkTypedReplyInput(t, resumedProvider.inputs, input.ID, tt.blocks)
		})
	}
}

func checkTypedReplyInput(t *testing.T, messages []*message.Msg, id string, blocks []message.ContentBlock) {
	t.Helper()
	if len(messages) != 1 || messages[0].ID != id || messages[0].Role != message.RoleUser || !slices.Equal(messages[0].Content, blocks) {
		t.Fatalf("want a single user input with blocks %v, got %v", blocks, messages)
	}
}

func checkTypedReplyStream(t *testing.T, stream <-chan event.Event) string {
	t.Helper()
	var replyID, text string
	for item := range stream {
		switch e := item.(type) {
		case event.TextBlockDeltaEvent:
			text += e.Delta
		case event.ReplyEndEvent:
			if e.Error != nil {
				t.Fatal(e.Error)
			}
			replyID = e.ReplyID
		}
	}
	if replyID == "" || text != "done" {
		t.Fatalf("stream ended with reply ID %q and text %q", replyID, text)
	}
	return replyID
}

type rewriteTypedReply struct {
	middleware.BaseMiddleware
}

func (*rewriteTypedReply) OnReply(ctx context.Context, input middleware.ReplyInput, next middleware.ReplyHandler) <-chan event.Event {
	input.UserInput = "rewritten"
	return next(ctx, input)
}

func TestReplyStreamMessageRejectsMiddlewareRewrite(t *testing.T) {
	ctx := context.Background()
	provider := &typedReplyModel{}
	saver := newFakeStateSaver()
	a := NewUnifiedAgent("bot", "prompt", provider, WithStateSaver(saver), WithReplyRecovery(), WithMiddlewares(&rewriteTypedReply{}))
	stream, err := a.ReplyStreamMessage(WithThreadInput(ctx, 7), message.UserMsg("reader", "original"))
	if err != nil {
		t.Fatal(err)
	}
	var replyID string
	for item := range stream {
		if e, ok := item.(event.ReplyEndEvent); ok && e.Error != nil && e.Error.Type == types.ErrorInvalidRequest {
			replyID = e.ReplyID
		}
	}
	if replyID == "" || len(provider.inputs) != 0 || len(provider.choices) != 0 {
		t.Fatal("rewritten typed input reached the model or did not emit an error")
	}
	state, err := LoadCheckpoint(ctx, saver, a.state.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state.ReplyID != replyID || state.ThreadCursor != 0 || len(state.Context) != 0 {
		t.Fatalf("rewrite advanced the input or corrupted reply identity: %+v", state)
	}
}

func TestReplyStreamMessageRejectsInvalidInput(t *testing.T) {
	var nilText *message.TextBlock
	var nilData *message.DataBlock
	var nilSource *message.URLSource
	var nilBase64 *message.Base64Source
	for _, input := range []*message.Msg{
		nil,
		message.AssistantMsg("bot", "wrong role"),
		message.UserMsg("reader", []message.ContentBlock{}),
		message.NewMsg("reader", message.RoleUser, []message.ContentBlock{nilText}),
		message.NewMsg("reader", message.RoleUser, []message.ContentBlock{nilData}),
		message.NewMsg("reader", message.RoleUser, []message.ContentBlock{message.ToolCallBlock{}}),
		message.UserMsg("reader", []message.ContentBlock{message.DataBlock{Source: nilSource}}),
		message.UserMsg("reader", []message.ContentBlock{message.DataBlock{Source: nilBase64}}),
	} {
		a := NewUnifiedAgent("bot", "prompt", &typedReplyModel{})
		if stream, err := a.ReplyStreamMessage(context.Background(), input); err == nil || stream != nil {
			t.Errorf("expected an invalid input error for %v", input)
		}
	}
}
