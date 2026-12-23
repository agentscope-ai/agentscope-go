package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
)

// historyCheckpointFixture exposes a benign typed load and records checkpoint
// writes needed for an explicitly enabled history reply.
type historyCheckpointFixture struct {
	CheckpointHistorySaver
	saver *fakeStateSaver
}

func (f *historyCheckpointFixture) LoadState(ctx context.Context, id string) (*AgentState, error) {
	return f.saver.LoadState(ctx, id)
}

func (f *historyCheckpointFixture) CheckpointGeneration(context.Context, string) (uint64, error) {
	return 0, nil
}

func (f *historyCheckpointFixture) SaveHistoryCheckpoint(ctx context.Context, id string, _ uint64, state *AgentState, _ *CheckpointConversation) (uint64, error) {
	return 1, f.saver.SaveState(ctx, id, state)
}

func TestCheckpointHistoryProjectionUsesInertRecords(t *testing.T) {
	s := &AgentState{
		SchemaVersion: 1, SessionID: "src", ReplyID: "old-reply",
		PermissionCtx: permission.NewContext(permission.ModeDefault), ReplyRecovery: &ReplyRecoveryState{Active: true},
		Context: []*message.Msg{
			message.NewMsg("system", message.RoleSystem, "not historical policy"),
			message.AssistantMsg("bot", []message.ContentBlock{
				message.TextBlock{Type: "text", Text: "keep the conversation"},
				message.ToolCallBlock{Type: "tool_call", ID: "one", Name: "fixture", State: message.ToolCallAllowed},
				message.ToolCallBlock{Type: "tool_call", ID: "two", Name: "fixture", State: message.ToolCallAsking},
				message.ToolCallBlock{Type: "tool_call", ID: "three", Name: "fixture", State: message.ToolCallSubmitted},
				message.ToolCallBlock{Type: "tool_call", ID: "four", Name: "fixture", State: message.ToolCallFinished},
				message.ToolResultBlock{Type: "tool_result", ID: "four", Output: "answered"},
			}),
		},
	}
	snapshot := checkpointConversation(s)
	if len(snapshot.Messages) != 1 || snapshot.Messages[0].Text != "keep the conversation" ||
		len(snapshot.Tools) != 4 || snapshot.Tools[3].Status != HistoricalToolAnswered {
		t.Fatalf("projection = %+v", snapshot)
	}
	for i := range 3 {
		if snapshot.Tools[i].Status != HistoricalToolPending {
			t.Fatalf("historical tool %d has status %q", i, snapshot.Tools[i].Status)
		}
	}
	ctx := context.Background()
	f := &historyCheckpointFixture{saver: newFakeStateSaver()}
	f.saver.states["dst"] = &AgentState{
		SessionID:     "dst",
		HistoryFork:   &CheckpointForkHistory{SourceSession: "src", Revision: CheckpointRevision{ID: 1}, Tools: snapshot.Tools},
		SchemaVersion: checkpointHistoryStateSchema,
	}
	state, err := LoadHistoryForkCheckpoint(ctx, f, "dst")
	if err != nil {
		t.Fatal(err)
	}
	a := NewUnifiedAgent("bot", "helpful", &mockChatModel{}, WithState(state), WithStateSaver(f),
		WithPermissionContext(permission.NewContext(permission.ModeDefault)))
	if _, err := a.Reply(ctx, "new turn"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if snapshot.Tools[i].Status != HistoricalToolPending || a.state.HistoryFork.Tools[i].Status != HistoricalToolClosed {
			t.Fatalf("trace close mutated saved source or missed record %d", i)
		}
	}
}

func TestCheckpointHistoryRoundOwnsSnapshot(t *testing.T) {
	a := NewUnifiedAgent("bot", "helpful", &mockChatModel{}, WithState(&AgentState{SessionID: "src", ReplyID: "reply"}))
	a.activeReplies, a.runningCores, a.historyGeneration = 1, 1, 10
	m := message.AssistantMsg("bot", "at terminal")
	m.ID = "reply"
	a.state.Context = []*message.Msg{m}
	h := &historyReply{owner: a, sessionID: "src", generation: 10, expected: 3}
	end := event.NewReplyEndEvent("src", "reply")
	a.setHistoryCandidate(context.Background(), h, &end)
	// A later state change cannot rewrite the snapshot bound to this terminal.
	a.state.Context[0] = message.AssistantMsg("bot", "after terminal")
	var saved AgentState
	if raw := a.historyMatchLocked(h, &end); raw == nil || json.Unmarshal(raw, &saved) != nil {
		t.Fatal("failed to consume original terminal")
	}
	if text := saved.Context[0].GetTextContent(""); text == nil || *text != "at terminal" {
		t.Fatalf("terminal snapshot changed: %+v", saved.Context)
	}
	if a.historyMatchLocked(h, &end) != nil {
		t.Fatal("same terminal was consumed twice")
	}
}

func TestCheckpointHistoryNeedsSchemaFour(t *testing.T) {
	for _, tt := range []struct {
		state AgentState
		want  int
	}{
		{AgentState{}, 1},
		{AgentState{ReplyRecovery: &ReplyRecoveryState{}}, 2},
		{AgentState{ThreadCursor: 1}, 3},
		{AgentState{HistoryFork: &CheckpointForkHistory{}}, 4},
		{AgentState{HistoryFork: &CheckpointForkHistory{}, ThreadCursor: 1, ReplyRecovery: &ReplyRecoveryState{}}, 4},
	} {
		if got := tt.state.checkpointSchemaVersion(); got != tt.want {
			t.Fatalf("schema for %+v = %d, want %d", tt.state, got, tt.want)
		}
	}
}

func TestCheckpointHistoryRejectsMalformedSchemaPair(t *testing.T) {
	ctx := context.Background()
	marker := &CheckpointForkHistory{SourceSession: "src", Revision: CheckpointRevision{ID: 1}}
	for _, tc := range []struct {
		name    string
		version int
		marker  *CheckpointForkHistory
	}{
		{"missing", checkpointHistoryStateSchema, nil},
		{"legacy with marker", 3, marker},
		{"incomplete marker", checkpointHistoryStateSchema, &CheckpointForkHistory{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &AgentState{SessionID: "fork", SchemaVersion: tc.version, HistoryFork: tc.marker}
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var decoded AgentState
			if err := json.Unmarshal(raw, &decoded); !errors.Is(err, ErrCheckpointSchema) {
				t.Fatalf("JSON decode accepted malformed schema: %v", err)
			}
			backend := newFakeStateSaver()
			backend.states[s.SessionID] = s
			if _, err := LoadCheckpoint(ctx, backend, s.SessionID); !errors.Is(err, ErrCheckpointSchema) {
				t.Fatalf("typed saver read accepted malformed schema: %v", err)
			}
			history := &historyCheckpointFixture{saver: backend}
			if _, err := LoadHistoryForkCheckpoint(ctx, history, s.SessionID); !errors.Is(err, ErrCheckpointSchema) {
				t.Fatalf("opt-in typed read accepted malformed schema: %v", err)
			}
			a := NewUnifiedAgent("bot", "helpful", &mockChatModel{}, WithState(s), WithStateSaver(backend), WithReplyRecovery())
			if err := a.SaveCheckpoint(ctx); !errors.Is(err, ErrCheckpointSchema) {
				t.Fatalf("checkpoint write normalized malformed schema: %v", err)
			}
			if _, err := a.ResumeReplyStream(ctx); !errors.Is(err, ErrCheckpointSchema) {
				t.Fatalf("recovery accepted malformed schema: %v", err)
			}
		})
	}
	var decoded AgentState
	if err := json.Unmarshal([]byte(`{"schema_version":4,"checkpoint_history_fork":null}`), &decoded); !errors.Is(err, ErrCheckpointSchema) {
		t.Fatalf("explicit NULL marker accepted: %v", err)
	}
}

func TestCheckpointHistoryCorruptConstructorDoesNotMergeGrants(t *testing.T) {
	const historicalDir = "/synthetic-archived-grant"
	old := permission.NewContext(permission.ModeDefault)
	old.WorkingDirectories[historicalDir] = permission.WorkingDirectory{Path: historicalDir, Source: "fixture"}
	for _, marker := range []*CheckpointForkHistory{nil, {SourceSession: "src", Revision: CheckpointRevision{ID: 1}}} {
		st := &AgentState{SessionID: "fork", SchemaVersion: checkpointHistoryStateSchema, HistoryFork: marker, PermissionCtx: old}
		a := NewUnifiedAgent("bot", "helpful", &mockChatModel{}, WithState(st), WithPermissionContext(permission.NewContext(permission.ModeDefault)))
		if _, ok := a.PermissionEngine().SnapshotContext().WorkingDirectories[historicalDir]; ok {
			t.Fatal("old grant entered current policy at construction")
		}
	}
}
