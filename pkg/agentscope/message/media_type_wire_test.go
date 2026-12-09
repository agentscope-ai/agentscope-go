package message_test

import (
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// Event round-trip must preserve the raw media type (board #239 item 2): the
// agent emits db.GetMediaType() (raw) and AppendEvent reconstructs Source.MediaType.
func TestToolResultDataDeltaRoundTripRawMediaType(t *testing.T) {
	raw := "Image/PNG; charset=binary"
	m := &message.Msg{ID: "reply", Role: message.RoleAssistant, Content: []message.ContentBlock{
		message.ToolResultBlock{Type: "tool_result", ID: "call", Name: "host"},
	}}
	m.AppendEvent(event.NewToolResultDataDeltaEvent("reply", "call", "block", raw, "AA==", ""))
	var found bool
	for _, b := range m.Content {
		tr, ok := b.(message.ToolResultBlock)
		if !ok {
			continue
		}
		out, _ := tr.Output.([]message.ContentBlock)
		for _, ob := range out {
			if db, ok := ob.(message.DataBlock); ok && db.ID == "block" {
				found = true
				if db.GetMediaType() != raw {
					t.Fatalf("round-trip MediaType = %q, want raw %q", db.GetMediaType(), raw)
				}
			}
		}
	}
	if !found {
		t.Fatal("reconstructed DataBlock not found")
	}
}
