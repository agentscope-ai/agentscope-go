package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

type fakeRewinder struct {
	report *RewindReport
	err    error
	gotID  string
}

func (f *fakeRewinder) Rewind(_ context.Context, checkpointID string) (*RewindReport, error) {
	f.gotID = checkpointID
	if f.err != nil {
		return nil, f.err
	}
	return f.report, nil
}

func responseText(t *testing.T, resp *ToolResponse) string {
	t.Helper()
	if len(resp.Content) == 0 {
		t.Fatal("empty response content")
	}
	block, ok := resp.Content[0].(message.TextBlock)
	if !ok {
		t.Fatalf("content[0] = %T, want TextBlock", resp.Content[0])
	}
	return block.Text
}

func TestRewindToolSuccess(t *testing.T) {
	fake := &fakeRewinder{report: &RewindReport{
		CheckpointID:         "cp1",
		RestoredFiles:        []string{"a.txt", "b.txt"},
		ConversationRestored: true,
	}}
	tool := RewindTool(WithRewinder(fake))
	if tool.Name() != "Rewind" {
		t.Fatalf("name = %q", tool.Name())
	}
	resp, err := tool.Execute(context.Background(), map[string]any{"checkpoint_id": "cp1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("state = %v, want success", resp.State)
	}
	if fake.gotID != "cp1" {
		t.Fatalf("rewinder got id %q", fake.gotID)
	}
	var report RewindReport
	if err := json.Unmarshal([]byte(responseText(t, resp)), &report); err != nil {
		t.Fatal(err)
	}
	if report.CheckpointID != "cp1" || !report.ConversationRestored || len(report.RestoredFiles) != 2 {
		t.Fatalf("report = %+v", report)
	}
}

func TestRewindToolMissingID(t *testing.T) {
	tool := RewindTool(WithRewinder(&fakeRewinder{report: &RewindReport{}}))
	resp, err := tool.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("state = %v, want error", resp.State)
	}
}

func TestRewindToolNoRewinder(t *testing.T) {
	tool := RewindTool()
	resp, err := tool.Execute(context.Background(), map[string]any{"checkpoint_id": "cp1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(responseText(t, resp), "no rewinder") {
		t.Fatalf("expected no-rewinder error, got %v %q", resp.State, responseText(t, resp))
	}
}

func TestRewindToolError(t *testing.T) {
	fake := &fakeRewinder{err: errors.New("boom")}
	tool := RewindTool(WithRewinder(fake))
	resp, err := tool.Execute(context.Background(), map[string]any{"checkpoint_id": "cp1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(responseText(t, resp), "boom") {
		t.Fatalf("expected boom error, got %v %q", resp.State, responseText(t, resp))
	}
}
