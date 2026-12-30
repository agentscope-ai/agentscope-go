package team

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// PlanStatus is the approval state of a submitted plan.
type PlanStatus string

const (
	// PlanPendingApproval marks a plan waiting for a host decision.
	PlanPendingApproval PlanStatus = "pending_approval"
	// PlanApproved marks a plan whose items were materialized as board tasks.
	PlanApproved PlanStatus = "approved"
	// PlanRejected marks a plan declined by the host.
	PlanRejected PlanStatus = "rejected"
)

// Sentinel errors returned by plan operations.
var (
	// ErrPlanNotFound signals an unknown plan ID (plans are cleared on Disband).
	ErrPlanNotFound = errors.New("team: plan not found")
	// ErrInvalidPlanState signals an approval or rejection the plan's state does
	// not allow (only pending plans can be decided).
	ErrInvalidPlanState = errors.New("team: invalid plan state")
)

// PlanItem is one proposed task in a plan.
type PlanItem struct {
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

// Plan is a leader's proposed set of tasks gated behind host approval. Its
// items become board tasks only when the plan is approved. Values returned by
// the team are deep copies.
type Plan struct {
	ID       string     `json:"id"`
	Goal     string     `json:"goal"`
	Items    []PlanItem `json:"items"`
	Status   PlanStatus `json:"status"`
	Feedback string     `json:"feedback,omitempty"`
	TaskIDs  []string   `json:"task_ids,omitempty"`
}

func clonePlan(plan *Plan) Plan {
	out := *plan
	out.Items = append([]PlanItem(nil), plan.Items...)
	out.TaskIDs = append([]string(nil), plan.TaskIDs...)
	return out
}

// SubmitPlan proposes a plan for approval. Only the leader may submit; items
// must be non-empty with non-empty titles. The plan's tasks do not exist on the
// board until ApprovePlan succeeds.
func (t *Team) SubmitPlan(caller, goal string, items []PlanItem) (Plan, error) {
	if caller != t.LeaderName {
		return Plan{}, fmt.Errorf("team: only the leader can submit plans")
	}
	if len(items) == 0 {
		return Plan{}, fmt.Errorf("%w: plan items are required", ErrInvalidTask)
	}
	for _, item := range items {
		if strings.TrimSpace(item.Title) == "" {
			return Plan{}, fmt.Errorf("%w: plan item title is required", ErrInvalidTask)
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.plans == nil {
		t.plans = make(map[string]*Plan)
	}
	t.planSeq++
	plan := &Plan{
		ID:     "plan-" + strconv.Itoa(t.planSeq),
		Goal:   goal,
		Items:  append([]PlanItem(nil), items...),
		Status: PlanPendingApproval,
	}
	t.plans[plan.ID] = plan
	return clonePlan(plan), nil
}

// ApprovePlan approves a pending plan and materializes its items as pending
// board tasks. It is a host decision, not a member action. Exactly one
// concurrent approval succeeds; the rest get ErrInvalidPlanState.
//
// The board is captured before the state flip, so a concurrent Disband either
// clears the plan first (ErrPlanNotFound) or closes the captured board:
// materialization then stops with ErrBoardClosed and any tasks already added
// stay on the closed board. An approved-but-unmaterialized plan is terminal;
// recovery is submitting a new plan.
func (t *Team) ApprovePlan(planID string) (Plan, error) {
	t.mu.Lock()
	plan, ok := t.plans[planID]
	if !ok {
		t.mu.Unlock()
		return Plan{}, fmt.Errorf("%w: %q", ErrPlanNotFound, planID)
	}
	if plan.Status != PlanPendingApproval {
		t.mu.Unlock()
		return Plan{}, fmt.Errorf("%w: plan %q is %s", ErrInvalidPlanState, planID, plan.Status)
	}
	board := t.boardLocked()
	plan.Status = PlanApproved
	t.mu.Unlock()

	var taskIDs []string
	var addErr error
	for _, item := range plan.Items {
		task, err := board.Add(item.Title, item.Detail)
		if err != nil {
			addErr = err
			break
		}
		taskIDs = append(taskIDs, task.ID)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if current, ok := t.plans[planID]; ok {
		current.TaskIDs = taskIDs
		return clonePlan(current), addErr
	}
	return Plan{ID: planID, Status: PlanApproved, TaskIDs: taskIDs}, errors.Join(addErr, fmt.Errorf("%w: %q", ErrPlanNotFound, planID))
}

// RejectPlan declines a pending plan with feedback. Only pending plans can be
// rejected.
func (t *Team) RejectPlan(planID, feedback string) (Plan, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	plan, ok := t.plans[planID]
	if !ok {
		return Plan{}, fmt.Errorf("%w: %q", ErrPlanNotFound, planID)
	}
	if plan.Status != PlanPendingApproval {
		return Plan{}, fmt.Errorf("%w: plan %q is %s", ErrInvalidPlanState, planID, plan.Status)
	}
	plan.Status = PlanRejected
	plan.Feedback = feedback
	return clonePlan(plan), nil
}

// GetPlan returns a copy of one plan, if present.
func (t *Team) GetPlan(planID string) (Plan, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	plan, ok := t.plans[planID]
	if !ok {
		return Plan{}, false
	}
	return clonePlan(plan), true
}

// Plans returns copies of all plans ordered by ID.
func (t *Team) Plans() []Plan {
	t.mu.RLock()
	defer t.mu.RUnlock()
	plans := make([]Plan, 0, len(t.plans))
	for seq := 1; seq <= t.planSeq; seq++ {
		if plan, ok := t.plans["plan-"+strconv.Itoa(seq)]; ok {
			plans = append(plans, clonePlan(plan))
		}
	}
	return plans
}
