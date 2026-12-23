package agent

import (
	"context"
	"fmt"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/logging"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

const checkpointHistoryFormat = 1

// CheckpointRevision identifies a retained revision. IDs increase in commit
// order within a session and are not reused after pruning or deletion.
type CheckpointRevision struct {
	ID uint64
}

// HistoricalToolStatus describes conversation data, not an execution state.
type HistoricalToolStatus string

const (
	HistoricalToolPending  HistoricalToolStatus = "pending"
	HistoricalToolAnswered HistoricalToolStatus = "answered"
	HistoricalToolClosed   HistoricalToolStatus = "closed"
)

// HistoricalToolCall is a display-only record. It cannot be submitted or
// resumed, and is never added to a model request or the tool scheduler.
type HistoricalToolCall struct {
	ID     string               `json:"id"`
	Name   string               `json:"name"`
	Input  string               `json:"input,omitempty"`
	Result string               `json:"result,omitempty"`
	Status HistoricalToolStatus `json:"status"`
}

// CheckpointForkHistory is the display sidecar on a forked session. No policy,
// recovery state, or runnable tool call is stored here.
type CheckpointForkHistory struct {
	SourceSession string               `json:"source_session"`
	Revision      CheckpointRevision   `json:"revision"`
	Tools         []HistoricalToolCall `json:"tools,omitempty"`
}

// CheckpointTranscriptMessage is a text record from a saved conversation.
type CheckpointTranscriptMessage struct {
	Role message.Role
	Name string
	Text string
}

// CheckpointConversation contains only data supported by a history fork,
// independent from the ordinary, full crash-recovery checkpoint.
type CheckpointConversation struct {
	Format       int
	SourceSchema int
	Messages     []CheckpointTranscriptMessage
	Summary      string
	Tools        []HistoricalToolCall
}

// CheckpointHistorySaver is an opt-in addition to StateSaver. The agent only
// uses it when passed through WithStateSaver. Implementations must give
// detached values to readers and serialize all writes for a session,
// including legacy SaveState and DeleteSession, against the history methods.
type CheckpointHistorySaver interface {
	StateSaver
	// CheckpointGeneration returns a compare-and-write generation, or zero
	// if the session has never been saved or has been deleted.
	CheckpointGeneration(ctx context.Context, sessionID string) (uint64, error)
	// SaveHistoryCheckpoint atomically replaces latest only if expected
	// matches. If revision is non-nil, append it and prune in that same write.
	SaveHistoryCheckpoint(ctx context.Context, sessionID string, expected uint64, latest *AgentState, revision *CheckpointConversation) (uint64, error)
	// ListCheckpointRevisions returns retained revisions oldest first.
	ListCheckpointRevisions(ctx context.Context, sessionID string) ([]CheckpointRevision, error)
	// ReadCheckpointRevision returns detached revision data and a source
	// lifetime token. Pruning this revision does not invalidate that token.
	ReadCheckpointRevision(ctx context.Context, sessionID string, revision CheckpointRevision) (CheckpointConversation, uint64, error)
	// CreateCheckpointFork validates the selected source lifetime and inserts
	// a new destination only if absent, atomically. It never changes source.
	CreateCheckpointFork(ctx context.Context, sourceID string, sourceLifetime uint64, destination *AgentState) error
}

// LoadHistoryForkCheckpoint retrieves a state written by ForkCheckpointRevision
// or a later save on that fork. It accepts only a schema 4 state with a valid
// history-fork marker. The returned history is display data, not authority.
// To start a new reply, pass the state via WithState, a history saver via
// WithStateSaver, and the destination host's current WithPermissionContext.
func LoadHistoryForkCheckpoint(ctx context.Context, saver CheckpointHistorySaver, sessionID string) (*AgentState, error) {
	st, err := loadCheckpointState(ctx, saver, sessionID)
	if err != nil {
		return nil, err
	}
	if st.SchemaVersion != checkpointHistoryStateSchema {
		return nil, fmt.Errorf("%w: checkpoint for %s is not a history fork", ErrCheckpointSchema, sessionID)
	}
	return st, nil
}

// ForkCheckpointRevision saves a fresh idle session from a historical
// conversation. Unlike ForkSession it does not copy any permission context,
// live tool state, or reply recovery. Configure the destination with its
// current host policy before starting a reply. An unfinished historical call
// is display-only Pending, not an invitation to retry it.
func ForkCheckpointRevision(ctx context.Context, saver CheckpointHistorySaver, sourceID string, revision CheckpointRevision, newSessionID string) error {
	if saver == nil || sourceID == "" || newSessionID == "" || sourceID == newSessionID || revision.ID == 0 {
		return fmt.Errorf("agent: invalid history fork source, destination, revision, or saver")
	}
	snapshot, lifetime, err := saver.ReadCheckpointRevision(ctx, sourceID, revision)
	if err != nil {
		return fmt.Errorf("agent: read checkpoint revision: %w", err)
	}
	if snapshot.Format != checkpointHistoryFormat || snapshot.SourceSchema < 0 || snapshot.SourceSchema > checkpointHistoryStateSchema {
		return fmt.Errorf("agent: unsupported historical checkpoint format or state schema")
	}
	dest := &AgentState{
		SessionID: newSessionID,
		Summary:   snapshot.Summary,
		HistoryFork: &CheckpointForkHistory{
			SourceSession: sourceID, Revision: revision,
			Tools: append([]HistoricalToolCall(nil), snapshot.Tools...),
		},
	}
	for _, m := range snapshot.Messages {
		if m.Role != message.RoleAssistant && m.Role != message.RoleUser {
			return fmt.Errorf("agent: invalid historical message role")
		}
		dest.Context = append(dest.Context, message.NewMsg(m.Name, m.Role, []message.ContentBlock{message.TextBlock{Type: "text", Text: m.Text}}))
	}
	for _, call := range dest.HistoryFork.Tools {
		switch call.Status {
		case HistoricalToolPending, HistoricalToolAnswered, HistoricalToolClosed:
		default:
			return fmt.Errorf("agent: invalid historical tool status")
		}
	}
	dest.SchemaVersion = dest.checkpointSchemaVersion()
	if err := saver.CreateCheckpointFork(ctx, sourceID, lifetime, dest); err != nil {
		return fmt.Errorf("agent: save history fork: %w", err)
	}
	return nil
}

func checkpointConversation(state *AgentState) CheckpointConversation {
	out := CheckpointConversation{Format: checkpointHistoryFormat, SourceSchema: state.SchemaVersion, Summary: state.Summary}
	if state.HistoryFork != nil {
		out.Tools = append(out.Tools, state.HistoryFork.Tools...)
	}
	pending := make(map[string][]int)
	for _, msg := range state.Context {
		if msg == nil || (msg.Role != message.RoleUser && msg.Role != message.RoleAssistant) {
			continue
		}
		if text := msg.GetTextContent("\n"); text != nil && *text != "" {
			out.Messages = append(out.Messages, CheckpointTranscriptMessage{Role: msg.Role, Name: msg.Name, Text: *text})
		}
		for _, block := range msg.Content {
			switch b := block.(type) {
			case message.ToolCallBlock:
				if msg.Role != message.RoleAssistant {
					continue
				}
				pending[b.ID] = append(pending[b.ID], len(out.Tools))
				out.Tools = append(out.Tools, HistoricalToolCall{ID: b.ID, Name: b.Name, Input: b.Input, Status: HistoricalToolPending})
			case message.ToolResultBlock:
				if ids := pending[b.ID]; len(ids) > 0 {
					call := &out.Tools[ids[len(ids)-1]]
					call.Result = b.GetOutputText()
					call.Status = HistoricalToolAnswered
					pending[b.ID] = ids[:len(ids)-1]
				}
			}
		}
	}
	return out
}

// closeHistoryTraceLocked closes only display data, before an accepted input
// is appended. A closed trace never becomes an ordinary ToolCallBlock.
func (a *UnifiedAgent) closeHistoryTraceLocked() {
	if a.state.HistoryFork == nil {
		return
	}
	copy := *a.state.HistoryFork
	copy.Tools = append([]HistoricalToolCall(nil), copy.Tools...)
	for i := range copy.Tools {
		if copy.Tools[i].Status == HistoricalToolPending {
			copy.Tools[i].Status = HistoricalToolClosed
		}
	}
	a.state.HistoryFork = &copy
}

// historyReply owns a single reply slot. Candidate and coreStarted are guarded
// by a.mu; expected is guarded by checkpointMu after the reply starts.
type historyReply struct {
	owner             *UnifiedAgent
	saver             CheckpointHistorySaver
	sessionID         string
	generation        uint64
	expected          uint64
	coreStarted       bool
	candidate         event.ReplyEndEvent
	candidateRaw      []byte
	candidateExpected uint64
}

type historyReplyKey struct{}

func checkpointHistoryReply(ctx context.Context) *historyReply {
	h, _ := ctx.Value(historyReplyKey{}).(*historyReply)
	return h
}

func (a *UnifiedAgent) setHistoryCandidate(ctx context.Context, h *historyReply, candidate *event.ReplyEndEvent) {
	if h == nil {
		return
	}
	a.checkpointMu.Lock()
	defer a.checkpointMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	h.candidate, h.candidateRaw = event.ReplyEndEvent{}, nil
	if candidate == nil || candidate.ID == "" || ctx.Err() != nil || a.historyGeneration != h.generation ||
		a.activeReplies != 1 || a.runningCores != 1 || !completedHistoryContext(a.state, candidate.ReplyID) {
		return
	}
	raw, err := a.marshalCheckpointLocked(ctx, a.activeRecovery, true)
	if err != nil {
		logging.Warn("checkpoint history candidate unavailable", "err", err)
		return
	}
	h.candidate, h.candidateRaw, h.candidateExpected = *candidate, raw, h.expected
}

// historyMatchLocked consumes the exact round terminal once; an accepted
// terminal from another round/middleware is not a completed history boundary.
func (a *UnifiedAgent) historyMatchLocked(h *historyReply, end *event.ReplyEndEvent) []byte {
	if h == nil || end == nil || end.ID == "" || end.ID != h.candidate.ID {
		return nil
	}
	candidate, raw := h.candidate, h.candidateRaw
	h.candidate, h.candidateRaw = event.ReplyEndEvent{}, nil
	if a.historyGeneration != h.generation || a.activeReplies != 1 || a.runningCores != 1 ||
		h.expected != h.candidateExpected || end.SessionID != h.sessionID || end.SessionID != candidate.SessionID ||
		end.ReplyID != a.state.ReplyID || end.ReplyID != candidate.ReplyID ||
		end.FinishedReason != types.ReplyCompleted || end.Error != nil {
		return nil
	}
	return raw
}

// Only unanswered calls in this reply disqualify the boundary. Older
// unanswered entries, if any, can only become inert trace data.
func completedHistoryContext(state *AgentState, replyID string) bool {
	var found bool
	pending := make(map[string]int)
	for _, msg := range state.Context {
		if msg == nil {
			continue
		}
		current := msg.Role == message.RoleAssistant && msg.ID == replyID
		found = found || current
		if !found {
			continue
		}
		for _, part := range msg.Content {
			switch block := part.(type) {
			case message.ToolCallBlock:
				if current {
					pending[block.ID]++
				}
			case message.ToolResultBlock:
				if pending[block.ID] > 0 {
					pending[block.ID]--
				}
			}
		}
	}
	for _, count := range pending {
		if count != 0 {
			return false
		}
	}
	return found
}
