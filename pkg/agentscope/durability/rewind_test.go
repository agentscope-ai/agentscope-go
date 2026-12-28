package durability_test

import (
	"context"
	"errors"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/durability"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/workspace"
)

func setup(t *testing.T) (*workspace.LocalWorkspace, *storage.InMemoryStorage, *workspace.FileHistory) {
	t.Helper()
	w, err := workspace.NewLocalWorkspace(workspace.LocalConfig{BasePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	saver := storage.NewInMemoryStorage()
	history := workspace.NewFileHistory(w)
	return w, saver, history
}

func saveCheckpoint(t *testing.T, saver agent.StateSaver, sessionID string) {
	t.Helper()
	state := &agent.AgentState{
		SessionID: sessionID,
		Context: []*message.Msg{
			message.UserMsg("user", "hello"),
			message.AssistantMsg("bot", "hi there"),
		},
		Summary: "greeting",
	}
	if err := saver.SaveState(t.Context(), sessionID, state); err != nil {
		t.Fatal(err)
	}
}

func TestRewindRestoresConversationAndFiles(t *testing.T) {
	w, saver, history := setup(t)
	ctx := context.Background()
	saveCheckpoint(t, saver, "sess1")
	if err := w.WriteFile(ctx, "code.txt", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	c, err := durability.NewRewindCoordinator(saver, history)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Capture(ctx, "cp1", "sess1", []string{"code.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "code.txt", []byte("v2")); err != nil {
		t.Fatal(err)
	}

	state, changed, err := c.RewindState(ctx, "cp1")
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || state.SessionID != "sess1" || len(state.Context) != 2 {
		t.Fatalf("restored state = %+v", state)
	}
	if len(changed) != 1 || changed[0] != "code.txt" {
		t.Fatalf("changed = %v", changed)
	}
	got, _ := w.ReadFile(ctx, "code.txt")
	if string(got) != "v1" {
		t.Fatalf("file = %q, want v1", got)
	}

	// The tool layer drives the same coordinator.
	if err := w.WriteFile(ctx, "code.txt", []byte("v3")); err != nil {
		t.Fatal(err)
	}
	rtool := tool.RewindTool(tool.WithRewinder(c))
	resp, err := rtool.Execute(ctx, map[string]any{"checkpoint_id": "cp1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("tool state = %v", resp.State)
	}
	got, _ = w.ReadFile(ctx, "code.txt")
	if string(got) != "v1" {
		t.Fatalf("after tool rewind file = %q, want v1", got)
	}
}

func TestRewindBindExistingLabel(t *testing.T) {
	w, saver, history := setup(t)
	ctx := context.Background()
	saveCheckpoint(t, saver, "sess1")
	if err := w.WriteFile(ctx, "f.txt", []byte("base")); err != nil {
		t.Fatal(err)
	}
	if err := history.Capture(ctx, "label1", []string{"f.txt"}); err != nil {
		t.Fatal(err)
	}
	c, err := durability.NewRewindCoordinator(saver, history)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Bind("cpX", "sess1", "label1"); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "f.txt", []byte("changed")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.RewindState(ctx, "cpX"); err != nil {
		t.Fatal(err)
	}
	got, _ := w.ReadFile(ctx, "f.txt")
	if string(got) != "base" {
		t.Fatalf("file = %q, want base", got)
	}
	// Binding to a missing label fails.
	if err := c.Bind("cpY", "sess1", "missing"); !errors.Is(err, workspace.ErrSnapshotNotFound) {
		t.Fatalf("bind missing label err = %v", err)
	}
}

func TestRewindErrors(t *testing.T) {
	w, saver, history := setup(t)
	ctx := context.Background()
	if _, err := durability.NewRewindCoordinator(nil, history); err == nil {
		t.Fatal("nil saver should fail")
	}
	if _, err := durability.NewRewindCoordinator(saver, nil); err == nil {
		t.Fatal("nil history should fail")
	}
	c, err := durability.NewRewindCoordinator(saver, history)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Capture(ctx, "", "sess", []string{"f"}); err == nil {
		t.Fatal("empty checkpoint id should fail")
	}
	if _, _, err := c.RewindState(ctx, "unknown"); err == nil {
		t.Fatal("unknown checkpoint should fail")
	}
	// Binding to a session with no checkpoint fails on rewind.
	if err := w.WriteFile(ctx, "f.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := c.Capture(ctx, "cpNoState", "missing-session", []string{"f.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.RewindState(ctx, "cpNoState"); err == nil {
		t.Fatal("missing conversation checkpoint should fail")
	}
}

func TestRewindBindingEviction(t *testing.T) {
	w, saver, history := setup(t)
	ctx := context.Background()
	saveCheckpoint(t, saver, "sess1")
	if err := w.WriteFile(ctx, "f.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	c, err := durability.NewRewindCoordinator(saver, history, durability.WithMaxBindings(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Capture(ctx, "cp1", "sess1", []string{"f.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Capture(ctx, "cp2", "sess1", []string{"f.txt"}); err != nil {
		t.Fatal(err)
	}
	if c.Len() != 1 {
		t.Fatalf("Len = %d, want 1", c.Len())
	}
	if _, _, err := c.RewindState(ctx, "cp1"); err == nil {
		t.Fatal("evicted binding cp1 should fail")
	}
	if _, _, err := c.RewindState(ctx, "cp2"); err != nil {
		t.Fatalf("cp2 should remain: %v", err)
	}
	c.Drop("cp2")
	if c.Len() != 0 {
		t.Fatal("Drop did not remove binding")
	}
}
