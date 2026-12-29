package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

type historyModel struct {
	responses []model.ChatResponse
	input     []*message.Msg
}

func (m *historyModel) Chat(_ context.Context, msgs []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	m.input = msgs
	if len(m.responses) == 0 {
		return nil, errors.New("unexpected model call")
	}
	next := m.responses[0]
	m.responses = m.responses[1:]
	return &next, nil
}

func (*historyModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (*historyModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 1 }

func historyText(value string) model.ChatResponse {
	return model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: value}}, IsLast: true}
}

func newHistoryStore(t *testing.T, limit int) *storage.InMemoryCheckpointHistoryStorage {
	t.Helper()
	s, err := storage.NewInMemoryCheckpointHistoryStorage(limit)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sessionText(state *agent.AgentState) string {
	var lines []string
	for _, m := range state.Context {
		if text := m.GetTextContent(" "); text != nil {
			lines = append(lines, *text)
		}
	}
	return strings.Join(lines, " ")
}

func TestCheckpointHistoryCapturePruneFork(t *testing.T) {
	ctx := context.Background()
	h := newHistoryStore(t, 2)
	policy := permission.NewContext(permission.ModeDefault)
	a := agent.NewUnifiedAgent("bot", "helpful", &historyModel{responses: []model.ChatResponse{historyText("first"), historyText("second"), historyText("third")}},
		agent.WithStateSaver(h), agent.WithState(&agent.AgentState{SessionID: "original"}), agent.WithPermissionContext(policy))
	a.PermissionEngine().AddWorkingDirectory(permission.WorkingDirectory{Path: "/synthetic-grant", Source: "test"})
	for _, turn := range []string{"one", "two", "three"} {
		if _, err := a.Reply(ctx, turn); err != nil {
			t.Fatal(err)
		}
	}
	revs, err := h.ListCheckpointRevisions(ctx, "original")
	if err != nil || len(revs) != 2 || revs[0].ID >= revs[1].ID {
		t.Fatalf("retained revisions = %+v, %v", revs, err)
	}
	if _, _, err := h.ReadCheckpointRevision(ctx, "original", agent.CheckpointRevision{ID: revs[0].ID - 1}); err == nil {
		t.Fatal("pruned revision remains readable")
	}
	if err := agent.ForkCheckpointRevision(ctx, h, "original", revs[0], "fork"); err != nil {
		t.Fatal(err)
	}
	fork, err := agent.LoadHistoryForkCheckpoint(ctx, h, "fork")
	if err != nil || sessionText(fork) != "one first two second" {
		t.Fatalf("fork %v: %v", fork, err)
	}
	if fork.SchemaVersion != 4 || fork.PermissionCtx != nil || fork.ReplyID != "" || fork.ReplyRecovery != nil ||
		fork.ToolCtx != nil || fork.HistoryFork == nil || fork.HistoryFork.Revision != revs[0] {
		t.Fatalf("fork restored authority or lost revision: %+v", fork)
	}
	if agent.StateSchemaVersion != 3 {
		t.Fatalf("public checkpoint schema version = %d, want 3", agent.StateSchemaVersion)
	}
	if _, err := agent.LoadCheckpoint(ctx, h, "fork"); !errors.Is(err, agent.ErrCheckpointSchema) {
		t.Fatalf("ordinary reader accepted fork state: %v", err)
	}
	if _, err := agent.LoadHistoryForkCheckpoint(ctx, h, "original"); !errors.Is(err, agent.ErrCheckpointSchema) {
		t.Fatalf("history fork reader accepted ordinary state: %v", err)
	}
	source, err := agent.LoadCheckpoint(ctx, h, "original")
	if err != nil || source == nil || !strings.HasSuffix(sessionText(source), "three third") || source.PermissionCtx == nil {
		t.Fatalf("source changed: %v, %v", source, err)
	}
	sessions, err := h.ListSessions(ctx)
	if err != nil || len(sessions) != 2 || sessions[0].SessionID != "fork" || sessions[1].SessionID != "original" {
		t.Fatalf("session list polluted: %v, %v", sessions, err)
	}
	if got, err := h.ListCheckpointRevisions(ctx, "fork"); err != nil || len(got) != 0 {
		t.Fatalf("fresh fork unexpectedly inherited revision list: %v, %v", got, err)
	}
	if err := h.DeleteSession(ctx, "original"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.ReadCheckpointRevision(ctx, "original", revs[0]); err == nil {
		t.Fatal("deleted revision remains readable")
	}
}

func TestCheckpointHistoryPendingTraceIsInert(t *testing.T) {
	ctx := context.Background()
	h := newHistoryStore(t, 3)
	data := agent.CheckpointConversation{
		Format: 1, SourceSchema: 1,
		Messages: []agent.CheckpointTranscriptMessage{{Role: message.RoleUser, Name: "user", Text: "earlier conversation"}},
		Tools:    []agent.HistoricalToolCall{{ID: "old", Name: "fake", Input: "fixture", Status: agent.HistoricalToolPending}},
	}
	if _, err := h.SaveHistoryCheckpoint(ctx, "src", 0, &agent.AgentState{SessionID: "src"}, &data); err != nil {
		t.Fatal(err)
	}
	revs, _ := h.ListCheckpointRevisions(ctx, "src")
	if err := agent.ForkCheckpointRevision(ctx, h, "src", revs[0], "dst"); err != nil {
		t.Fatal(err)
	}
	saved, err := agent.LoadHistoryForkCheckpoint(ctx, h, "dst")
	if err != nil || saved.HistoryFork == nil || len(saved.HistoryFork.Tools) != 1 || saved.HistoryFork.Tools[0].Status != agent.HistoricalToolPending {
		t.Fatalf("saved sidecar = %+v, %v", saved, err)
	}
	noSaver := agent.NewUnifiedAgent("bot", "helpful", &historyModel{}, agent.WithState(saved),
		agent.WithPermissionContext(permission.NewContext(permission.ModeDefault)))
	if _, err := noSaver.ReplyStream(ctx, "not opted in"); err == nil {
		t.Fatal("history fork started without a history saver")
	}
	noPolicy := agent.NewUnifiedAgent("bot", "helpful", &historyModel{}, agent.WithState(saved), agent.WithStateSaver(h))
	if _, err := noPolicy.ReplyStream(ctx, "not authorized"); err == nil {
		t.Fatal("history fork started without host policy")
	}
	nilPolicy := agent.NewUnifiedAgent("bot", "helpful", &historyModel{}, agent.WithState(saved), agent.WithStateSaver(h), agent.WithPermissionContext(nil))
	if _, err := nilPolicy.ReplyStream(ctx, "not authorized"); err == nil {
		t.Fatal("history fork accepted a nil host policy")
	}
	m := &historyModel{responses: []model.ChatResponse{historyText("next")}}
	a := agent.NewUnifiedAgent("bot", "helpful", m, agent.WithStateSaver(h), agent.WithState(saved),
		agent.WithReplyRecovery(), agent.WithPermissionContext(permission.NewContext(permission.ModeDefault)))
	if _, err := a.ResumeReplyStream(ctx); err == nil {
		t.Fatal("history fork resumed historical call")
	}
	if _, err := a.ReplyStream(ctx, ""); err == nil || saved.HistoryFork.Tools[0].Status != agent.HistoricalToolPending {
		t.Fatal("invalid input closed pending trace")
	}
	a.PermissionEngine().AddWorkingDirectory(permission.WorkingDirectory{Path: "/synthetic-fresh-grant", Source: "test"})
	if _, err := a.Reply(ctx, "new input"); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(m.input)
	if err != nil || strings.Contains(string(wire), "fixture") || strings.Contains(string(wire), "tool_call") {
		t.Fatalf("history sidecar reached model messages: %s, %v", wire, err)
	}
	current, err := agent.LoadHistoryForkCheckpoint(ctx, h, "dst")
	if err != nil || current.SchemaVersion != 4 || current.HistoryFork.Tools[0].Status != agent.HistoricalToolClosed || current.PermissionCtx != nil || current.ReplyRecovery == nil || current.ReplyRecovery.Active {
		t.Fatalf("accepted input did not close pending trace: %v, %v", current, err)
	}
	childRevs, err := h.ListCheckpointRevisions(ctx, "dst")
	if err != nil || len(childRevs) != 1 {
		t.Fatalf("completed fork revisions = %+v, %v", childRevs, err)
	}
	if err := agent.ForkCheckpointRevision(ctx, h, "dst", childRevs[0], "child"); err != nil {
		t.Fatalf("fork from completed schema 4 history: %v", err)
	}
	child, err := agent.LoadHistoryForkCheckpoint(ctx, h, "child")
	if err != nil || child.PermissionCtx != nil || child.ReplyRecovery != nil {
		t.Fatalf("child history state = %+v, %v", child, err)
	}
	archived, _, err := h.ReadCheckpointRevision(ctx, "src", revs[0])
	if err != nil || archived.Tools[0].Status != agent.HistoricalToolPending {
		t.Fatalf("fork changed source revision: %v, %v", archived, err)
	}
}

func TestCheckpointHistorySkipsPartialAndDisabled(t *testing.T) {
	ctx := context.Background()
	h := newHistoryStore(t, 2)
	for _, response := range []model.ChatResponse{
		{Content: historyText("short").Content, IsLast: true, StopReason: model.StopReasonLength},
		{Content: historyText("partial").Content, IsLast: true, Error: errors.New("fixture stopped")},
	} {
		a := agent.NewUnifiedAgent("bot", "helpful", &historyModel{responses: []model.ChatResponse{response}},
			agent.WithState(&agent.AgentState{SessionID: "partial"}), agent.WithStateSaver(h))
		stream, err := a.ReplyStream(ctx, "hello")
		if err != nil {
			t.Fatal(err)
		}
		for range stream {
		}
	}
	if got, err := h.ListSessions(ctx); err != nil || len(got) != 0 {
		t.Fatalf("incomplete response checkpointed: %v, %v", got, err)
	}
	legacy := storage.NewInMemoryStorage()
	a := agent.NewUnifiedAgent("bot", "helpful", &historyModel{responses: []model.ChatResponse{historyText("complete")}},
		agent.WithState(&agent.AgentState{SessionID: "legacy"}), agent.WithStateSaver(legacy))
	if _, err := a.Reply(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.LoadState(ctx, "legacy"); err == nil {
		t.Fatal("ordinary saver unexpectedly opted in to history")
	}
}

type historyEndFilter struct {
	middleware.BaseMiddleware
	rewrite      bool
	swallowFirst bool
}

func (f historyEndFilter) OnReply(ctx context.Context, input middleware.ReplyInput, next middleware.ReplyHandler) <-chan event.Event {
	out := make(chan event.Event, 8)
	in := next(ctx, input)
	go func() {
		defer close(out)
		swallowed := false
		for v := range in {
			if end, ok := v.(event.ReplyEndEvent); ok {
				if f.swallowFirst && !swallowed {
					swallowed = true
					continue
				}
				if f.rewrite {
					out <- event.NewReplyEndEventWithReason(end.SessionID, end.ReplyID, end.FinishedReason)
					continue
				}
				out <- end
			}
			out <- v
		}
	}()
	return out
}

func TestCheckpointHistoryRequiresExactTerminalOnce(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name                  string
		rewrite, swallowFirst bool
		want                  int
	}{{"duplicate", false, false, 1}, {"rewritten terminal", true, false, 0}, {"swallowed first round", false, true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHistoryStore(t, 3)
			a := agent.NewUnifiedAgent("bot", "helpful", &historyModel{responses: []model.ChatResponse{historyText("initial round"), historyText("later round")}},
				agent.WithState(&agent.AgentState{SessionID: "src"}), agent.WithStateSaver(h), agent.WithMiddlewares(&historyEndFilter{rewrite: tc.rewrite, swallowFirst: tc.swallowFirst}))
			if _, err := a.Reply(ctx, "hello"); err != nil {
				t.Fatal(err)
			}
			revs, _ := h.ListCheckpointRevisions(ctx, "src")
			if len(revs) != tc.want {
				t.Fatalf("revision count = %d, want %d", len(revs), tc.want)
			}
			if tc.swallowFirst {
				snapshot, _, err := h.ReadCheckpointRevision(ctx, "src", revs[0])
				if err != nil || !strings.Contains(snapshot.Messages[len(snapshot.Messages)-1].Text, "later round") {
					t.Fatalf("history captured swallowed round: %+v, %v", snapshot, err)
				}
			}
		})
	}
}

type historyFakeTool struct {
	tool.BaseTool
	executions int
}

func (f *historyFakeTool) Execute(context.Context, map[string]any) (*tool.ToolResponse, error) {
	f.executions++
	return tool.NewTextResponse("fake result"), nil
}

func TestCheckpointHistoryOnlyFreshInvocationUsesCurrentPolicy(t *testing.T) {
	ctx := context.Background()
	h := newHistoryStore(t, 3)
	data := agent.CheckpointConversation{Format: 1, SourceSchema: 1, Tools: []agent.HistoricalToolCall{
		{ID: "archived", Name: "fixture", Status: agent.HistoricalToolPending},
	}}
	if _, err := h.SaveHistoryCheckpoint(ctx, "src", 0, &agent.AgentState{SessionID: "src"}, &data); err != nil {
		t.Fatal(err)
	}
	revs, _ := h.ListCheckpointRevisions(ctx, "src")
	for _, behavior := range []permission.PermissionBehavior{permission.BehaviorDeny, permission.BehaviorAsk} {
		t.Run(string(behavior), func(t *testing.T) {
			dst := string(behavior)
			if err := agent.ForkCheckpointRevision(ctx, h, "src", revs[0], dst); err != nil {
				t.Fatal(err)
			}
			state, err := agent.LoadHistoryForkCheckpoint(ctx, h, dst)
			if err != nil {
				t.Fatal(err)
			}
			fake := &historyFakeTool{BaseTool: tool.BaseTool{
				ToolName: "fixture", ToolDescription: "offline test only",
				ToolSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			}}
			fresh := message.ToolCallBlock{Type: "tool_call", ID: "fresh", Name: "fixture", Input: "{}", State: message.ToolCallPending}
			a := agent.NewUnifiedAgent("bot", "helpful", &historyModel{responses: []model.ChatResponse{
				{Content: []message.ContentBlock{fresh}, IsLast: true}, historyText("finished"),
			}}, agent.WithState(state), agent.WithStateSaver(h), agent.WithToolkit(tool.NewToolkit(fake)),
				agent.WithPermissionContext(permission.NewContext(permission.ModeDefault)))
			a.PermissionEngine().AddRule(permission.Rule{ToolName: "fixture", Behavior: behavior, Source: "test"})
			ch, err := a.ReplyStream(ctx, "explicit fresh input")
			if err != nil {
				t.Fatal(err)
			}
			asked := false
			for v := range ch {
				if e, ok := v.(event.RequireUserConfirmEvent); ok {
					asked = true
					if len(e.ToolCalls) != 1 || e.ToolCalls[0].ID != "fresh" || fake.executions != 0 {
						t.Errorf("unexpected tool confirmation: %+v", e)
					}
					result := event.NewUserConfirmResultEvent(e.ReplyID, []event.ConfirmResult{{ToolCall: fresh, Confirmed: true}})
					a.SubmitUserConfirm(&result)
				}
			}
			if behavior == permission.BehaviorDeny && (asked || fake.executions != 0) {
				t.Fatalf("destination deny not enforced: asked=%v, executions=%d", asked, fake.executions)
			}
			if behavior == permission.BehaviorAsk && (!asked || fake.executions != 1) {
				t.Fatalf("fresh current approval not enforced: asked=%v, executions=%d", asked, fake.executions)
			}
		})
	}
}

// historyPolicyTool decides in its own permission check and records the input of
// every check and every execution.
type historyPolicyTool struct {
	tool.BaseTool
	behavior permission.PermissionBehavior
	checked  []map[string]any
	ran      []map[string]any
}

func (f *historyPolicyTool) CheckPermissions(input map[string]any, _ *permission.Context) permission.Decision {
	f.checked = append(f.checked, input)
	return permission.Decision{Behavior: f.behavior, Message: "destination decision"}
}

func (f *historyPolicyTool) Execute(_ context.Context, input map[string]any) (*tool.ToolResponse, error) {
	f.ran = append(f.ran, input)
	return tool.NewTextResponse("fake result"), nil
}

// historyActingIDs records which call ID each execution belongs to.
type historyActingIDs struct {
	middleware.BaseMiddleware
	ids []string
}

func (m *historyActingIDs) OnActing(ctx context.Context, input *middleware.ActingInput, next middleware.ActingHandler) (*tool.ToolResponse, error) {
	m.ids = append(m.ids, input.ToolCall.ID)
	return next(ctx, input)
}

// A fork keeps an unfinished call for display. When the next reply produces a
// new call with the same tool and the same arguments, the permission check must
// run again and decide it.
func TestCheckpointHistoryIdenticalCallIsCheckedAgain(t *testing.T) {
	const input = `{"account":"a-1","amount":5}`
	want := map[string]any{"account": "a-1", "amount": float64(5)}
	old := agent.HistoricalToolCall{ID: "old", Name: "transfer", Input: input, Status: agent.HistoricalToolPending}
	ctx := context.Background()
	h := newHistoryStore(t, 3)
	data := agent.CheckpointConversation{Format: 1, SourceSchema: 1, Tools: []agent.HistoricalToolCall{old}}
	if _, err := h.SaveHistoryCheckpoint(ctx, "src", 0, &agent.AgentState{SessionID: "src"}, &data); err != nil {
		t.Fatal(err)
	}
	revs, err := h.ListCheckpointRevisions(ctx, "src")
	if err != nil || len(revs) != 1 {
		t.Fatalf("source revisions = %+v, %v", revs, err)
	}

	for _, c := range []struct {
		behavior permission.PermissionBehavior
		ids      []string
		ran      []map[string]any
	}{
		{permission.BehaviorDeny, nil, nil},
		{permission.BehaviorAllow, []string{"new"}, []map[string]any{want}},
	} {
		t.Run(string(c.behavior), func(t *testing.T) {
			dst := "dst-" + string(c.behavior)
			if err := agent.ForkCheckpointRevision(ctx, h, "src", revs[0], dst); err != nil {
				t.Fatal(err)
			}
			state, err := agent.LoadHistoryForkCheckpoint(ctx, h, dst)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(state.HistoryFork.Tools, []agent.HistoricalToolCall{old}) ||
				state.ReplyRecovery != nil || state.PermissionCtx != nil {
				t.Fatalf("fork before input = %+v", state)
			}
			fake := &historyPolicyTool{behavior: c.behavior, BaseTool: tool.BaseTool{
				ToolName: "transfer", ToolDescription: "offline test only",
				ToolSchema: json.RawMessage(`{"type":"object","properties":{"account":{"type":"string"},"amount":{"type":"number"}}}`),
			}}
			acting := &historyActingIDs{BaseMiddleware: middleware.BaseMiddleware{MiddlewareKey: "acting-ids"}}
			fresh := message.ToolCallBlock{Type: "tool_call", ID: "new", Name: "transfer", Input: input, State: message.ToolCallPending}
			a := agent.NewUnifiedAgent("bot", "helpful", &historyModel{responses: []model.ChatResponse{
				{Content: []message.ContentBlock{fresh}, IsLast: true}, historyText("finished"),
			}}, agent.WithState(state), agent.WithStateSaver(h), agent.WithToolkit(tool.NewToolkit(fake)),
				agent.WithMiddlewares(acting), agent.WithPermissionContext(permission.NewContext(permission.ModeDefault)))
			if _, err := a.Reply(ctx, "explicit fresh input"); err != nil {
				t.Fatal(err)
			}

			if len(fake.checked) == 0 {
				t.Error("the permission check did not run")
			}
			for _, got := range fake.checked {
				if !reflect.DeepEqual(got, want) {
					t.Errorf("the permission check got %v, want %v", got, want)
				}
			}
			if !reflect.DeepEqual(acting.ids, c.ids) || !reflect.DeepEqual(fake.ran, c.ran) {
				t.Errorf("executed calls = %v with %v, want %v with %v", acting.ids, fake.ran, c.ids, c.ran)
			}
			saved, err := agent.LoadHistoryForkCheckpoint(ctx, h, dst)
			if err != nil {
				t.Fatal(err)
			}
			closed := old
			closed.Status = agent.HistoricalToolClosed
			if !reflect.DeepEqual(saved.HistoryFork.Tools, []agent.HistoricalToolCall{closed}) {
				t.Errorf("historical calls after the reply = %+v", saved.HistoryFork.Tools)
			}
			source, _, err := h.ReadCheckpointRevision(ctx, "src", revs[0])
			if err != nil || !reflect.DeepEqual(source.Tools, []agent.HistoricalToolCall{old}) {
				t.Errorf("source revision changed: %+v, %v", source.Tools, err)
			}
		})
	}
}

func TestCheckpointHistoryRejectsInvalidFork(t *testing.T) {
	ctx := context.Background()
	h := newHistoryStore(t, 8)
	if err := agent.ForkCheckpointRevision(ctx, nil, "src", agent.CheckpointRevision{ID: 1}, "dst"); err == nil {
		t.Fatal("nil saver accepted")
	}
	for _, c := range []struct {
		id   string
		data agent.CheckpointConversation
	}{
		{"schema", agent.CheckpointConversation{Format: 1, SourceSchema: 5}},
		{"format", agent.CheckpointConversation{Format: 99, SourceSchema: 1}},
		{"role", agent.CheckpointConversation{Format: 1, SourceSchema: 1, Messages: []agent.CheckpointTranscriptMessage{{Role: message.RoleSystem, Text: "not part of history"}}}},
		{"status", agent.CheckpointConversation{Format: 1, SourceSchema: 1, Tools: []agent.HistoricalToolCall{{ID: "old", Name: "fake", Status: "unknown"}}}},
	} {
		t.Run(c.id, func(t *testing.T) {
			if _, err := h.SaveHistoryCheckpoint(ctx, c.id, 0, &agent.AgentState{SessionID: c.id}, &c.data); err != nil {
				t.Fatal(err)
			}
			revs, _ := h.ListCheckpointRevisions(ctx, c.id)
			if err := agent.ForkCheckpointRevision(ctx, h, c.id, revs[0], "dst"); err == nil {
				t.Fatal("invalid historical data produced a destination")
			}
		})
	}
	if _, err := h.LoadState(ctx, "dst"); err == nil {
		t.Fatal("invalid history left destination behind")
	}
}

type historyBlockingModel struct {
	historyModel
	entered chan struct{}
	release chan struct{}
}

func (m *historyBlockingModel) Chat(ctx context.Context, _ []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	select {
	case m.entered <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-m.release:
		resp := historyText("complete")
		return &resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestCheckpointHistoryDoesNotCaptureOverlapOrCancellation(t *testing.T) {
	for _, overlap := range []bool{false, true} {
		name := "canceled"
		if overlap {
			name = "overlap"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			h := newHistoryStore(t, 2)
			model := &historyBlockingModel{entered: make(chan struct{}), release: make(chan struct{})}
			a := agent.NewUnifiedAgent("bot", "helpful", model,
				agent.WithState(&agent.AgentState{SessionID: "src"}), agent.WithStateSaver(h))
			start := func(input string) <-chan event.Event {
				t.Helper()
				ch, err := a.ReplyStream(ctx, input)
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-model.entered:
				case <-ctx.Done():
					t.Fatal("fake model never entered")
				}
				return ch
			}
			first := start("first")
			if overlap {
				second := start("overlapping")
				close(model.release)
				for range second {
				}
			} else {
				cancel()
			}
			for range first {
			}
			if revs, err := h.ListCheckpointRevisions(context.Background(), "src"); err == nil && len(revs) > 0 {
				t.Fatalf("%s reply produced retained history: %+v", name, revs)
			}
		})
	}
}
