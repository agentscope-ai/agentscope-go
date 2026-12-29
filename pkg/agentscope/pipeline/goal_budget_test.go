package pipeline_test

import (
	"context"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/pipeline"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/runtime"
)

// The runtime budget primitive must satisfy the pipeline's structural budget
// interface without pipeline importing runtime.
var _ pipeline.GoalBudget = (*runtime.BudgetTracker)(nil)

type execFunc func(context.Context, string, string) (pipeline.ExecutionReport, error)

func (f execFunc) Execute(ctx context.Context, goal, feedback string) (pipeline.ExecutionReport, error) {
	return f(ctx, goal, feedback)
}

type verifyFunc func(context.Context, string, pipeline.ExecutionReport) (pipeline.Verification, error)

func (f verifyFunc) Verify(ctx context.Context, goal string, report pipeline.ExecutionReport) (pipeline.Verification, error) {
	return f(ctx, goal, report)
}

func reportUsage(in, out int) *model.ChatUsage {
	return &model.ChatUsage{InputTokens: in, OutputTokens: out}
}

func TestGoalBudgetWithRuntimeTracker(t *testing.T) {
	tracker := runtime.NewBudgetTracker(runtime.Budget{MaxTokens: 30})
	verifyCalls := 0
	p, err := pipeline.NewGoalPipeline(
		execFunc(func(context.Context, string, string) (pipeline.ExecutionReport, error) {
			return pipeline.ExecutionReport{Report: "r", Usage: reportUsage(10, 5), UsageComplete: true}, nil
		}),
		verifyFunc(func(context.Context, string, pipeline.ExecutionReport) (pipeline.Verification, error) {
			verifyCalls++
			return pipeline.Verification{Result: pipeline.VerdictFail, Message: "nope", Usage: reportUsage(4, 2), UsageComplete: true}, nil
		}),
		pipeline.GoalConfig{MaxIterations: 5, Budget: tracker},
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Run(context.Background(), "g")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != pipeline.GoalBudgetExceeded {
		t.Fatalf("status = %s, want budget_exceeded", res.Status)
	}
	if verifyCalls != 1 {
		t.Fatalf("verify calls = %d, want 1", verifyCalls)
	}
	if res.Audit.TokensUsed != 36 || tracker.TokensUsed() != 36 {
		t.Fatalf("tokens: audit=%d tracker=%d, want 36", res.Audit.TokensUsed, tracker.TokensUsed())
	}
}

func TestGoalBudgetSharedTracker(t *testing.T) {
	tracker := runtime.NewBudgetTracker(runtime.Budget{MaxTokens: 25})
	passPipeline, _ := pipeline.NewGoalPipeline(
		execFunc(func(context.Context, string, string) (pipeline.ExecutionReport, error) {
			return pipeline.ExecutionReport{Report: "r", Usage: reportUsage(10, 5), UsageComplete: true}, nil
		}),
		verifyFunc(func(context.Context, string, pipeline.ExecutionReport) (pipeline.Verification, error) {
			return pipeline.Verification{Result: pipeline.VerdictPass, Message: "ok", Usage: reportUsage(4, 2), UsageComplete: true}, nil
		}),
		pipeline.GoalConfig{MaxIterations: 3, Budget: tracker},
	)
	if res, _ := passPipeline.Run(context.Background(), "g"); res.Status != pipeline.GoalPassed {
		t.Fatalf("first pipeline status = %s, want passed", res.Status)
	}
	verifyCalls := 0
	second, _ := pipeline.NewGoalPipeline(
		execFunc(func(context.Context, string, string) (pipeline.ExecutionReport, error) {
			return pipeline.ExecutionReport{Report: "r", Usage: reportUsage(10, 5), UsageComplete: true}, nil
		}),
		verifyFunc(func(context.Context, string, pipeline.ExecutionReport) (pipeline.Verification, error) {
			verifyCalls++
			return pipeline.Verification{Result: pipeline.VerdictPass, Message: "ok"}, nil
		}),
		pipeline.GoalConfig{MaxIterations: 3, Budget: tracker},
	)
	res, err := second.Run(context.Background(), "g")
	if err != nil || res.Status != pipeline.GoalBudgetExceeded {
		t.Fatalf("second pipeline status=%s err=%v, want budget_exceeded", res.Status, err)
	}
	if verifyCalls != 0 {
		t.Fatalf("shared-budget second pipeline verified %d times, want 0", verifyCalls)
	}
}

func TestGoalBudgetResumeStopsWhenSpent(t *testing.T) {
	tracker := runtime.NewBudgetTracker(runtime.Budget{MaxTokens: 100})
	var p *pipeline.GoalPipeline
	execCalls := 0
	p, _ = pipeline.NewGoalPipeline(
		execFunc(func(context.Context, string, string) (pipeline.ExecutionReport, error) {
			execCalls++
			return pipeline.ExecutionReport{Report: "r", Usage: reportUsage(10, 5), UsageComplete: true}, nil
		}),
		verifyFunc(func(context.Context, string, pipeline.ExecutionReport) (pipeline.Verification, error) {
			p.Pause()
			return pipeline.Verification{Result: pipeline.VerdictFail, Message: "fb", Usage: reportUsage(4, 2), UsageComplete: true}, nil
		}),
		pipeline.GoalConfig{MaxIterations: 5, Budget: tracker},
	)
	res, _ := p.Run(context.Background(), "g")
	if res.Status != pipeline.GoalPaused || res.Checkpoint == nil {
		t.Fatalf("status = %s, want paused", res.Status)
	}
	// Other work spends the shared budget before the resume. AddTokens
	// records the tokens even when it reports the budget exceeded.
	_ = tracker.AddTokens(100)
	callsBefore := execCalls
	resumed, err := p.Resume(context.Background(), res.Checkpoint)
	if err != nil || resumed.Status != pipeline.GoalBudgetExceeded {
		t.Fatalf("resume status=%s err=%v, want budget_exceeded", resumed.Status, err)
	}
	if execCalls != callsBefore {
		t.Fatal("resume started work despite a spent budget")
	}
}

func TestGoalBudgetMidAttemptOvershoot(t *testing.T) {
	tracker := runtime.NewBudgetTracker(runtime.Budget{MaxTokens: 12})
	verifyCalls := 0
	p, _ := pipeline.NewGoalPipeline(
		execFunc(func(context.Context, string, string) (pipeline.ExecutionReport, error) {
			return pipeline.ExecutionReport{Report: "r", Usage: reportUsage(10, 5), UsageComplete: true}, nil
		}),
		verifyFunc(func(context.Context, string, pipeline.ExecutionReport) (pipeline.Verification, error) {
			verifyCalls++
			return pipeline.Verification{Result: pipeline.VerdictPass, Message: "ok"}, nil
		}),
		pipeline.GoalConfig{MaxIterations: 3, Budget: tracker},
	)
	res, err := p.Run(context.Background(), "g")
	if err != nil || res.Status != pipeline.GoalBudgetExceeded {
		t.Fatalf("status=%s err=%v, want budget_exceeded", res.Status, err)
	}
	if verifyCalls != 0 {
		t.Fatalf("verify ran %d times after execute overshot, want 0", verifyCalls)
	}
	if len(res.Attempts) != 1 || res.Attempts[0].Verification != nil {
		t.Fatalf("partial attempt not retained: %+v", res.Attempts)
	}
}
