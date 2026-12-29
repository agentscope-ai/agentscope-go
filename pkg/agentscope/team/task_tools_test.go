package team

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func boardToolContext(tm *Team) context.Context {
	return WithTeam(context.Background(), tm)
}

func TestTeamTaskAddTool(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	ctx := boardToolContext(tm)
	tool := TeamTaskAddTool("leader")

	resp, err := tool.Execute(ctx, map[string]any{"title": "shared task", "detail": "details"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("want success, got %v: %s", resp.State, getResponseText(resp))
	}
	if tasks := tm.Board().Tasks(); len(tasks) != 1 || tasks[0].Title != "shared task" {
		t.Fatalf("task not added: %+v", tasks)
	}

	resp, _ = tool.Execute(ctx, map[string]any{})
	if resp.State != message.ToolResultError {
		t.Fatal("missing title should error")
	}
	resp, _ = tool.Execute(context.Background(), map[string]any{"title": "x"})
	if resp.State != message.ToolResultError {
		t.Fatal("no team in context should error")
	}
	resp, _ = TeamTaskAddTool("worker1").Execute(ctx, map[string]any{"title": "x"})
	if resp.State != message.ToolResultError {
		t.Fatal("non-leader should not add tasks")
	}
}

func TestTeamTaskAssignTool(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	task, err := tm.AddTask("leader", "task", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := boardToolContext(tm)

	resp, err := TeamTaskAssignTool("leader").Execute(ctx, map[string]any{"task_id": task.ID, "member": "worker1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("assign failed: %s", getResponseText(resp))
	}
	resp, _ = TeamTaskAssignTool("leader").Execute(ctx, map[string]any{"task_id": task.ID, "member": "ghost"})
	if resp.State != message.ToolResultError {
		t.Fatal("unknown member should error")
	}
	resp, _ = TeamTaskAssignTool("worker1").Execute(ctx, map[string]any{"task_id": task.ID, "member": "worker1"})
	if resp.State != message.ToolResultError {
		t.Fatal("non-leader should not assign")
	}
}

func TestTeamTaskCompleteAndFailTools(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("worker1", "w"); err != nil {
		t.Fatal(err)
	}
	first, err := tm.AddTask("leader", "complete me", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := tm.AddTask("leader", "fail me", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", first.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", second.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	ctx := boardToolContext(tm)

	resp, err := TeamTaskCompleteTool("worker1").Execute(ctx, map[string]any{"task_id": first.ID, "result": "done"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("complete failed: %s", getResponseText(resp))
	}
	resp, _ = TeamTaskCompleteTool("worker1").Execute(ctx, map[string]any{"task_id": second.ID})
	if resp.State != message.ToolResultSuccess {
		t.Fatal("second completion should succeed")
	}
	resp, _ = TeamTaskCompleteTool("worker1").Execute(ctx, map[string]any{"task_id": first.ID})
	if resp.State != message.ToolResultError {
		t.Fatal("double completion should error")
	}

	third, err := tm.AddTask("leader", "fail me", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", third.ID, "worker1"); err != nil {
		t.Fatal(err)
	}
	resp, _ = TeamTaskFailTool("worker1").Execute(ctx, map[string]any{"task_id": third.ID, "reason": "blocked"})
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("fail failed: %s", getResponseText(resp))
	}
	failed, _ := tm.Board().Get(third.ID)
	if failed.Status != TaskFailed || failed.Result != "blocked" {
		t.Fatalf("unexpected failed task: %+v", failed)
	}
	resp, _ = TeamTaskFailTool("ghost").Execute(ctx, map[string]any{"task_id": third.ID, "reason": "x"})
	if resp.State != message.ToolResultError {
		t.Fatal("non-member should not report failure")
	}
}

func TestTeamTaskListTool(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	ctx := boardToolContext(tm)
	tool := TeamTaskListTool("leader")

	resp, err := tool.Execute(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(getResponseText(resp), "empty") {
		t.Fatalf("empty board text: %s", getResponseText(resp))
	}
	if _, err := tm.AddTask("leader", "listed task", ""); err != nil {
		t.Fatal(err)
	}
	resp, _ = tool.Execute(ctx, nil)
	if !strings.Contains(getResponseText(resp), "listed task") {
		t.Fatalf("task not listed: %s", getResponseText(resp))
	}
}

func TestTeamTaskListToolShowsDetail(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.AddMember("amy", "w"); err != nil {
		t.Fatal(err)
	}
	detailed, err := tm.AddTask("leader", "Fix login", "Only touch auth.go; keep the API")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.AssignTask("leader", detailed.ID, "amy"); err != nil {
		t.Fatal(err)
	}
	plain, err := tm.AddTask("leader", "Bump deps", "")
	if err != nil {
		t.Fatal(err)
	}

	resp, err := TeamTaskListTool("amy").Execute(boardToolContext(tm), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("list failed: %s", getResponseText(resp))
	}
	text := getResponseText(resp)
	wantLines := []string{
		fmt.Sprintf("[%s] Fix login (assigned) assignee=amy detail=Only touch auth.go; keep the API", detailed.ID),
		fmt.Sprintf("[%s] Bump deps (pending)", plain.ID),
	}
	lines := strings.Split(text, "\n")
	if len(lines) != len(wantLines) {
		t.Fatalf("want one line per task, got:\n%s", text)
	}
	for _, want := range wantLines {
		found := false
		for _, line := range lines {
			if line == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing line %q in output:\n%s", want, text)
		}
	}
}

func TestTeamPlanTools(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	ctx := boardToolContext(tm)

	resp, err := TeamPlanSubmitTool("leader").Execute(ctx, map[string]any{
		"goal": "ship",
		"items": []any{
			map[string]any{"title": "design", "detail": "api"},
			map[string]any{"title": "build"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("submit failed: %s", getResponseText(resp))
	}
	plans := tm.Plans()
	if len(plans) != 1 || len(plans[0].Items) != 2 {
		t.Fatalf("unexpected plans: %+v", plans)
	}
	if tasks := tm.Board().Tasks(); len(tasks) != 0 {
		t.Fatal("plan tasks must wait for approval")
	}

	resp, _ = TeamPlanSubmitTool("leader").Execute(ctx, map[string]any{"goal": "bad", "items": []any{"not-an-object"}})
	if resp.State != message.ToolResultError {
		t.Fatal("malformed items should error")
	}
	resp, _ = TeamPlanSubmitTool("worker1").Execute(ctx, map[string]any{"goal": "x", "items": []any{map[string]any{"title": "y"}}})
	if resp.State != message.ToolResultError {
		t.Fatal("non-leader should not submit plans")
	}

	statusTool := TeamPlanStatusTool("leader")
	resp, _ = statusTool.Execute(ctx, map[string]any{"plan_id": plans[0].ID})
	if resp.State != message.ToolResultSuccess || !strings.Contains(getResponseText(resp), string(PlanPendingApproval)) {
		t.Fatalf("status text: %s", getResponseText(resp))
	}
	resp, _ = statusTool.Execute(ctx, map[string]any{"plan_id": "plan-999"})
	if resp.State != message.ToolResultError {
		t.Fatal("unknown plan should error")
	}
	resp, _ = statusTool.Execute(ctx, nil)
	if resp.State != message.ToolResultSuccess || !strings.Contains(getResponseText(resp), plans[0].ID) {
		t.Fatalf("list text: %s", getResponseText(resp))
	}

	if _, err := tm.ApprovePlan(plans[0].ID); err != nil {
		t.Fatal(err)
	}
	resp, _ = statusTool.Execute(ctx, map[string]any{"plan_id": plans[0].ID})
	text := getResponseText(resp)
	if !strings.Contains(text, string(PlanApproved)) || !strings.Contains(text, "tasks=") {
		t.Fatalf("approved status text: %s", text)
	}
}

func TestBoardToolkits(t *testing.T) {
	leader := NewLeaderBoardToolkit("leader")
	if schemas := leader.GetToolSchemas(); len(schemas) != 5 {
		t.Fatalf("leader board toolkit should have 5 tools, got %d", len(schemas))
	}
	member := NewMemberBoardToolkit("worker1")
	if schemas := member.GetToolSchemas(); len(schemas) != 3 {
		t.Fatalf("member board toolkit should have 3 tools, got %d", len(schemas))
	}
	if schemas := NewLeaderToolkit("leader").GetToolSchemas(); len(schemas) != 4 {
		t.Fatalf("original leader toolkit changed: %d tools", len(schemas))
	}
	if schemas := NewMemberToolkit("worker1").GetToolSchemas(); len(schemas) != 1 {
		t.Fatalf("original member toolkit changed: %d tools", len(schemas))
	}
}
