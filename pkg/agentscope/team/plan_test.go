package team

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestPlan_ApprovalGateMaterializesTasks(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	plan, err := tm.SubmitPlan("leader", "ship feature", []PlanItem{
		{Title: "design", Detail: "draft API"},
		{Title: "implement"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Status != PlanPendingApproval {
		t.Fatalf("want pending approval, got %s", plan.Status)
	}
	if tasks := tm.Board().Tasks(); len(tasks) != 0 {
		t.Fatalf("gate violated: %d tasks exist before approval", len(tasks))
	}

	approved, err := tm.ApprovePlan(plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if approved.Status != PlanApproved || len(approved.TaskIDs) != 2 {
		t.Fatalf("unexpected approved plan: %+v", approved)
	}
	tasks := tm.Board().Tasks()
	if len(tasks) != 2 {
		t.Fatalf("want 2 materialized tasks, got %d", len(tasks))
	}
	for _, task := range tasks {
		if task.Status != TaskPending {
			t.Fatalf("materialized task should be pending: %+v", task)
		}
	}
}

func TestPlan_SubmitValidation(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	if _, err := tm.SubmitPlan("worker1", "goal", []PlanItem{{Title: "x"}}); err == nil {
		t.Fatal("non-leader should not submit plans")
	}
	if _, err := tm.SubmitPlan("leader", "goal", nil); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("empty items: want ErrInvalidTask, got %v", err)
	}
	if _, err := tm.SubmitPlan("leader", "goal", []PlanItem{{Title: " "}}); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("empty title: want ErrInvalidTask, got %v", err)
	}
}

func TestPlan_StateMachine(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	plan, err := tm.SubmitPlan("leader", "goal", []PlanItem{{Title: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.RejectPlan(plan.ID, "out of scope"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.ApprovePlan(plan.ID); !errors.Is(err, ErrInvalidPlanState) {
		t.Fatalf("approve after reject: want ErrInvalidPlanState, got %v", err)
	}
	if _, err := tm.RejectPlan(plan.ID, "again"); !errors.Is(err, ErrInvalidPlanState) {
		t.Fatalf("double reject: want ErrInvalidPlanState, got %v", err)
	}
	if tasks := tm.Board().Tasks(); len(tasks) != 0 {
		t.Fatal("rejected plan must not materialize tasks")
	}

	second, err := tm.SubmitPlan("leader", "goal2", []PlanItem{{Title: "y"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.ApprovePlan(second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.ApprovePlan(second.ID); !errors.Is(err, ErrInvalidPlanState) {
		t.Fatalf("double approve: want ErrInvalidPlanState, got %v", err)
	}
	if _, err := tm.ApprovePlan("plan-999"); !errors.Is(err, ErrPlanNotFound) {
		t.Fatalf("unknown plan: want ErrPlanNotFound, got %v", err)
	}
}

func TestPlan_ConcurrentApproveExactlyOne(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	plan, err := tm.SubmitPlan("leader", "goal", []PlanItem{{Title: "a"}, {Title: "b"}})
	if err != nil {
		t.Fatal(err)
	}

	const approvers = 12
	var wg sync.WaitGroup
	results := make(chan error, approvers)
	for index := 0; index < approvers; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := tm.ApprovePlan(plan.ID)
			results <- err
		}()
	}
	wg.Wait()
	close(results)

	winners := 0
	for err := range results {
		if err == nil {
			winners++
			continue
		}
		if !errors.Is(err, ErrInvalidPlanState) {
			t.Fatalf("unexpected loser error: %v", err)
		}
	}
	if winners != 1 {
		t.Fatalf("want exactly one approval, got %d", winners)
	}
	if tasks := tm.Board().Tasks(); len(tasks) != 2 {
		t.Fatalf("items materialized twice? got %d tasks", len(tasks))
	}
}

func TestPlan_ApproveDisbandRace(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for round := 0; round < 20; round++ {
			tm := NewTeam("alpha", "desc", "leader")
			plan, err := tm.SubmitPlan("leader", "goal", []PlanItem{{Title: "a"}, {Title: "b"}})
			if err != nil {
				t.Errorf("submit: %v", err)
				return
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = tm.ApprovePlan(plan.ID)
			}()
			go func() {
				defer wg.Done()
				tm.Disband()
			}()
			wg.Wait()
			if tasks := tm.Board().Tasks(); len(tasks) != 0 {
				t.Errorf("post-Disband recreated board has %d zombie tasks", len(tasks))
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("ApprovePlan vs Disband deadlocked")
	}
}

func TestPlan_DisbandClearsPlans(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	plan, err := tm.SubmitPlan("leader", "goal", []PlanItem{{Title: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	tm.Disband()
	if _, ok := tm.GetPlan(plan.ID); ok {
		t.Fatal("plans should be cleared on Disband")
	}
	if _, err := tm.ApprovePlan(plan.ID); !errors.Is(err, ErrPlanNotFound) {
		t.Fatalf("want ErrPlanNotFound after Disband, got %v", err)
	}
}

func TestPlan_GettersReturnCopies(t *testing.T) {
	tm := NewTeam("alpha", "desc", "leader")
	plan, err := tm.SubmitPlan("leader", "goal", []PlanItem{{Title: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	plan.Items[0].Title = "mutated"
	plan.Status = PlanApproved
	got, ok := tm.GetPlan(plan.ID)
	if !ok || got.Items[0].Title != "x" || got.Status != PlanPendingApproval {
		t.Fatalf("plan mutated through returned copy: %+v", got)
	}
	plans := tm.Plans()
	if len(plans) != 1 {
		t.Fatalf("want 1 plan, got %d", len(plans))
	}
	plans[0].Goal = "mutated"
	again, _ := tm.GetPlan(plan.ID)
	if again.Goal != "goal" {
		t.Fatal("plan mutated through Plans slice")
	}
}
