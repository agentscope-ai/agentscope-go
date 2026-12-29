package team

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

var teamTaskAddSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"title": {
			"type": "string",
			"description": "Short title of the task"
		},
		"detail": {
			"type": "string",
			"description": "Detailed instructions for the task"
		}
	},
	"required": ["title"]
}`)

var teamTaskAssignSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"task_id": {
			"type": "string",
			"description": "ID of the task to assign"
		},
		"member": {
			"type": "string",
			"description": "Name of the member who should own the task"
		}
	},
	"required": ["task_id", "member"]
}`)

var teamTaskCompleteSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"task_id": {
			"type": "string",
			"description": "ID of the assigned task to complete"
		},
		"result": {
			"type": "string",
			"description": "Result summary reported to the leader"
		}
	},
	"required": ["task_id"]
}`)

var teamTaskFailSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"task_id": {
			"type": "string",
			"description": "ID of the assigned task that failed"
		},
		"reason": {
			"type": "string",
			"description": "Why the task could not be completed"
		}
	},
	"required": ["task_id", "reason"]
}`)

var teamTaskListSchema = json.RawMessage(`{
	"type": "object",
	"properties": {},
	"required": []
}`)

var teamPlanSubmitSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"goal": {
			"type": "string",
			"description": "Overall goal of the plan"
		},
		"items": {
			"type": "array",
			"description": "Proposed tasks; they become board tasks only after host approval",
			"items": {
				"type": "object",
				"properties": {
					"title": {"type": "string"},
					"detail": {"type": "string"}
				},
				"required": ["title"]
			}
		}
	},
	"required": ["goal", "items"]
}`)

var teamPlanStatusSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"plan_id": {
			"type": "string",
			"description": "Plan ID to inspect. Omit to list all plans."
		}
	},
	"required": []
}`)

// TeamTaskAddTool returns a tool for the leader to add a shared task.
func TeamTaskAddTool(leaderName string) tool.Tool {
	return &teamTaskAddTool{
		teamToolBase: teamToolBase{
			BaseTool: tool.BaseTool{
				ToolName:        "team_task_add",
				ToolDescription: "Add a task to the shared team board. You must be the team leader.",
				ToolSchema:      teamTaskAddSchema,
			},
			senderName: leaderName,
		},
	}
}

type teamTaskAddTool struct {
	teamToolBase
}

func (t *teamTaskAddTool) Execute(ctx context.Context, args map[string]any) (*tool.ToolResponse, error) {
	team := GetTeam(ctx)
	if team == nil {
		return tool.NewErrorResponse(fmt.Errorf("not in a team")), nil
	}
	title, _ := args["title"].(string)
	detail, _ := args["detail"].(string)
	task, err := team.AddTask(t.senderName, title, detail)
	if err != nil {
		return tool.NewErrorResponse(err), nil
	}
	return tool.NewTextResponse(fmt.Sprintf("Task %s added (status: %s).", task.ID, task.Status)), nil
}

// TeamTaskAssignTool returns a tool for the leader to assign a board task.
func TeamTaskAssignTool(leaderName string) tool.Tool {
	return &teamTaskAssignTool{
		teamToolBase: teamToolBase{
			BaseTool: tool.BaseTool{
				ToolName:        "team_task_assign",
				ToolDescription: "Assign a shared task to a team member. You must be the team leader.",
				ToolSchema:      teamTaskAssignSchema,
			},
			senderName: leaderName,
		},
	}
}

type teamTaskAssignTool struct {
	teamToolBase
}

func (t *teamTaskAssignTool) Execute(ctx context.Context, args map[string]any) (*tool.ToolResponse, error) {
	team := GetTeam(ctx)
	if team == nil {
		return tool.NewErrorResponse(fmt.Errorf("not in a team")), nil
	}
	taskID, _ := args["task_id"].(string)
	member, _ := args["member"].(string)
	task, err := team.AssignTask(t.senderName, taskID, member)
	if err != nil {
		return tool.NewErrorResponse(err), nil
	}
	return tool.NewTextResponse(fmt.Sprintf("Task %s assigned to %q.", task.ID, task.Assignee)), nil
}

// TeamTaskCompleteTool returns a tool for a member to complete an assigned task.
func TeamTaskCompleteTool(memberName string) tool.Tool {
	return &teamTaskCompleteTool{
		teamToolBase: teamToolBase{
			BaseTool: tool.BaseTool{
				ToolName:        "team_task_complete",
				ToolDescription: "Complete a task assigned to you on the shared team board.",
				ToolSchema:      teamTaskCompleteSchema,
			},
			senderName: memberName,
		},
	}
}

type teamTaskCompleteTool struct {
	teamToolBase
}

func (t *teamTaskCompleteTool) Execute(ctx context.Context, args map[string]any) (*tool.ToolResponse, error) {
	team := GetTeam(ctx)
	if team == nil {
		return tool.NewErrorResponse(fmt.Errorf("not in a team")), nil
	}
	taskID, _ := args["task_id"].(string)
	result, _ := args["result"].(string)
	task, err := team.CompleteTask(t.senderName, taskID, result)
	if err != nil {
		return tool.NewErrorResponse(err), nil
	}
	return tool.NewTextResponse(fmt.Sprintf("Task %s completed.", task.ID)), nil
}

// TeamTaskFailTool returns a tool for a member to report a task failure.
func TeamTaskFailTool(memberName string) tool.Tool {
	return &teamTaskFailTool{
		teamToolBase: teamToolBase{
			BaseTool: tool.BaseTool{
				ToolName:        "team_task_fail",
				ToolDescription: "Report that a task assigned to you could not be completed.",
				ToolSchema:      teamTaskFailSchema,
			},
			senderName: memberName,
		},
	}
}

type teamTaskFailTool struct {
	teamToolBase
}

func (t *teamTaskFailTool) Execute(ctx context.Context, args map[string]any) (*tool.ToolResponse, error) {
	team := GetTeam(ctx)
	if team == nil {
		return tool.NewErrorResponse(fmt.Errorf("not in a team")), nil
	}
	taskID, _ := args["task_id"].(string)
	reason, _ := args["reason"].(string)
	task, err := team.FailTask(t.senderName, taskID, reason)
	if err != nil {
		return tool.NewErrorResponse(err), nil
	}
	return tool.NewTextResponse(fmt.Sprintf("Task %s marked failed.", task.ID)), nil
}

// TeamTaskListTool returns a tool listing the shared board.
func TeamTaskListTool(callerName string) tool.Tool {
	return &teamTaskListTool{
		teamToolBase: teamToolBase{
			BaseTool: tool.BaseTool{
				ToolName:        "team_task_list",
				ToolDescription: "List all tasks on the shared team board.",
				ToolSchema:      teamTaskListSchema,
				ReadOnly:        true,
			},
			senderName: callerName,
		},
	}
}

type teamTaskListTool struct {
	teamToolBase
}

func (t *teamTaskListTool) Execute(ctx context.Context, _ map[string]any) (*tool.ToolResponse, error) {
	team := GetTeam(ctx)
	if team == nil {
		return tool.NewErrorResponse(fmt.Errorf("not in a team")), nil
	}
	tasks := team.Board().Tasks()
	if len(tasks) == 0 {
		return tool.NewTextResponse("The task board is empty."), nil
	}
	var lines []string
	for index := range tasks {
		task := &tasks[index]
		line := fmt.Sprintf("[%s] %s (%s)", task.ID, task.Title, task.Status)
		if task.Assignee != "" {
			line += fmt.Sprintf(" assignee=%s", task.Assignee)
		}
		if task.Result != "" {
			line += fmt.Sprintf(" result=%s", task.Result)
		}
		if task.Detail != "" {
			line += fmt.Sprintf(" detail=%s", task.Detail)
		}
		lines = append(lines, line)
	}
	return tool.NewTextResponse(strings.Join(lines, "\n")), nil
}

// TeamPlanSubmitTool returns a tool for the leader to submit a plan for approval.
func TeamPlanSubmitTool(leaderName string) tool.Tool {
	return &teamPlanSubmitTool{
		teamToolBase: teamToolBase{
			BaseTool: tool.BaseTool{
				ToolName:        "team_plan_submit",
				ToolDescription: "Submit a plan for host approval. Its tasks are created only after approval.",
				ToolSchema:      teamPlanSubmitSchema,
			},
			senderName: leaderName,
		},
	}
}

type teamPlanSubmitTool struct {
	teamToolBase
}

func (t *teamPlanSubmitTool) Execute(ctx context.Context, args map[string]any) (*tool.ToolResponse, error) {
	team := GetTeam(ctx)
	if team == nil {
		return tool.NewErrorResponse(fmt.Errorf("not in a team")), nil
	}
	goal, _ := args["goal"].(string)
	rawItems, _ := args["items"].([]any)
	items := make([]PlanItem, 0, len(rawItems))
	for _, raw := range rawItems {
		entry, ok := raw.(map[string]any)
		if !ok {
			return tool.NewErrorResponse(fmt.Errorf("plan items must be objects with a title")), nil
		}
		title, _ := entry["title"].(string)
		detail, _ := entry["detail"].(string)
		items = append(items, PlanItem{Title: title, Detail: detail})
	}
	plan, err := team.SubmitPlan(t.senderName, goal, items)
	if err != nil {
		return tool.NewErrorResponse(err), nil
	}
	return tool.NewTextResponse(fmt.Sprintf("Plan %s submitted (%d items, status: %s). Awaiting approval.", plan.ID, len(plan.Items), plan.Status)), nil
}

// TeamPlanStatusTool returns a tool inspecting one plan or listing all plans.
func TeamPlanStatusTool(callerName string) tool.Tool {
	return &teamPlanStatusTool{
		teamToolBase: teamToolBase{
			BaseTool: tool.BaseTool{
				ToolName:        "team_plan_status",
				ToolDescription: "Show a plan's approval status, or list all plans.",
				ToolSchema:      teamPlanStatusSchema,
				ReadOnly:        true,
			},
			senderName: callerName,
		},
	}
}

type teamPlanStatusTool struct {
	teamToolBase
}

func (t *teamPlanStatusTool) Execute(ctx context.Context, args map[string]any) (*tool.ToolResponse, error) {
	team := GetTeam(ctx)
	if team == nil {
		return tool.NewErrorResponse(fmt.Errorf("not in a team")), nil
	}
	planID, _ := args["plan_id"].(string)
	if planID != "" {
		plan, ok := team.GetPlan(planID)
		if !ok {
			return tool.NewErrorResponse(fmt.Errorf("plan %q not found", planID)), nil
		}
		return tool.NewTextResponse(formatPlan(&plan)), nil
	}
	plans := team.Plans()
	if len(plans) == 0 {
		return tool.NewTextResponse("No plans submitted."), nil
	}
	lines := make([]string, 0, len(plans))
	for index := range plans {
		lines = append(lines, formatPlan(&plans[index]))
	}
	return tool.NewTextResponse(strings.Join(lines, "\n")), nil
}

func formatPlan(plan *Plan) string {
	line := fmt.Sprintf("[%s] %s (%s, %d items)", plan.ID, plan.Goal, plan.Status, len(plan.Items))
	if plan.Feedback != "" {
		line += fmt.Sprintf(" feedback=%s", plan.Feedback)
	}
	if len(plan.TaskIDs) > 0 {
		line += fmt.Sprintf(" tasks=%s", strings.Join(plan.TaskIDs, ","))
	}
	return line
}

// NewLeaderBoardToolkit creates the task-board and plan tools for a leader.
// The original NewLeaderToolkit is unchanged; combine both toolkits as needed.
func NewLeaderBoardToolkit(leaderName string) *tool.Toolkit {
	return tool.NewToolkit(
		TeamTaskAddTool(leaderName),
		TeamTaskAssignTool(leaderName),
		TeamTaskListTool(leaderName),
		TeamPlanSubmitTool(leaderName),
		TeamPlanStatusTool(leaderName),
	)
}

// NewMemberBoardToolkit creates the task-board tools for a worker.
func NewMemberBoardToolkit(memberName string) *tool.Toolkit {
	return tool.NewToolkit(
		TeamTaskCompleteTool(memberName),
		TeamTaskFailTool(memberName),
		TeamTaskListTool(memberName),
	)
}
