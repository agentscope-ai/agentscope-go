package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

type countingBudget struct {
	limit int
	used  atomic.Int64
}

func (b *countingBudget) AddTokens(n int) error {
	total := b.used.Add(int64(n))
	if int(total) > b.limit {
		return errors.New("token budget spent")
	}
	return nil
}

func (b *countingBudget) Exceeded() bool { return int(b.used.Load()) >= b.limit }

func usage(in, out int) *model.ChatUsage { return &model.ChatUsage{InputTokens: in, OutputTokens: out} }

func TestGoalPauseResume(t *testing.T) {
	var p *GoalPipeline
	var execCalls int
	executor := goalExecutorFunc(func(_ context.Context, goal, feedback string) (ExecutionReport, error) {
		execCalls++
		if execCalls == 2 && feedback != "fix the cap" {
			t.Fatalf("resume feedback = %q, want %q", feedback, "fix the cap")
		}
		return ExecutionReport{Report: "attempt", Usage: usage(10, 5), UsageComplete: true}, nil
	})
	var verifyCalls int
	verifier := goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
		verifyCalls++
		if verifyCalls == 1 {
			p.Pause()
			return Verification{Result: VerdictFail, Message: "fix the cap", Usage: usage(4, 2), UsageComplete: true}, nil
		}
		return Verification{Result: VerdictPass, Message: "looks good", UsageComplete: true}, nil
	})
	var err error
	p, err = NewGoalPipeline(executor, verifier, GoalConfig{MaxIterations: 5})
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Run(context.Background(), "cap pagination")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != GoalPaused || res.Checkpoint == nil {
		t.Fatalf("status=%s checkpoint=%v, want paused with checkpoint", res.Status, res.Checkpoint)
	}
	if res.Checkpoint.IterationsDone != 1 || res.Checkpoint.Feedback != "fix the cap" || len(res.Checkpoint.Attempts) != 1 {
		t.Fatalf("checkpoint = %+v", res.Checkpoint)
	}
	if res.Audit.StopReason != GoalStopPaused {
		t.Fatalf("audit stop reason = %q", res.Audit.StopReason)
	}
	resumed, err := p.Resume(context.Background(), res.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != GoalPassed || len(resumed.Attempts) != 2 {
		t.Fatalf("resumed status=%s attempts=%d, want passed with 2", resumed.Status, len(resumed.Attempts))
	}
	if resumed.Audit.StopReason != GoalStopVerdictPass || resumed.Audit.Iterations != 2 {
		t.Fatalf("resumed audit = %+v", resumed.Audit)
	}
	if resumed.Audit.TokensUsed != 21+15 {
		t.Fatalf("resumed tokens = %d, want 36 (21 checkpointed + 15 second execute)", resumed.Audit.TokensUsed)
	}
}

func TestGoalCheckpointJSONRoundTrip(t *testing.T) {
	cp := GoalCheckpoint{
		Goal: "g", Feedback: "fb", IterationsDone: 1, UsageComplete: true, TokensUsed: 21,
		Usage: usage(14, 7),
		Attempts: []GoalAttempt{{
			Report:       ExecutionReport{Report: "r", Usage: usage(10, 5), UsageComplete: true},
			Verification: &Verification{Result: VerdictFail, Message: "fb", Usage: usage(4, 2), UsageComplete: true},
		}},
	}
	data, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	var back GoalCheckpoint
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Goal != "g" || back.IterationsDone != 1 || back.TokensUsed != 21 || len(back.Attempts) != 1 {
		t.Fatalf("round trip lost fields: %+v", back)
	}
	if back.Attempts[0].Report.Usage == nil || back.Attempts[0].Report.Usage.InputTokens != 10 {
		t.Fatal("report usage lost in round trip")
	}
	if back.Attempts[0].Verification == nil || back.Attempts[0].Verification.Usage.OutputTokens != 2 {
		t.Fatal("verification usage lost in round trip")
	}
	if back.Usage == nil || back.Usage.InputTokens != 14 {
		t.Fatal("total usage lost in round trip")
	}
}

func TestGoalResumeValidation(t *testing.T) {
	good := GoalCheckpoint{
		Goal: "g", IterationsDone: 1,
		Attempts: []GoalAttempt{{
			Report:       ExecutionReport{Report: "r"},
			Verification: &Verification{Result: VerdictFail, Message: "fb"},
		}},
	}
	cases := map[string]func(*GoalCheckpoint){
		"empty goal":      func(c *GoalCheckpoint) { c.Goal = " " },
		"no iterations":   func(c *GoalCheckpoint) { c.IterationsDone = 3 },
		"negative done":   func(c *GoalCheckpoint) { c.IterationsDone = -1 },
		"count mismatch":  func(c *GoalCheckpoint) { c.IterationsDone = 2 },
		"negative tokens": func(c *GoalCheckpoint) { c.TokensUsed = -1 },
		"empty report":    func(c *GoalCheckpoint) { c.Attempts[0].Report.Report = " " },
		"unverified":      func(c *GoalCheckpoint) { c.Attempts[0].Verification = nil },
		"pass verdict":    func(c *GoalCheckpoint) { c.Attempts[0].Verification.Result = VerdictPass },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var calls int
			executor := goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
				calls++
				return ExecutionReport{Report: "r"}, nil
			})
			verifier := goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
				return Verification{Result: VerdictPass, Message: "ok"}, nil
			})
			p, _ := NewGoalPipeline(executor, verifier, GoalConfig{MaxIterations: 3})
			cp := good
			cp.Attempts = append([]GoalAttempt(nil), good.Attempts...)
			v := *good.Attempts[0].Verification
			cp.Attempts[0].Verification = &v
			mutate(&cp)
			if _, err := p.Resume(context.Background(), &cp); err == nil {
				t.Fatal("expected validation error")
			}
			if calls != 0 {
				t.Fatalf("invalid checkpoint started work: %d calls", calls)
			}
		})
	}
}

func TestGoalResumeNilCheckpoint(t *testing.T) {
	p, _ := NewGoalPipeline(
		goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
			return ExecutionReport{Report: "r"}, nil
		}),
		goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
			return Verification{Result: VerdictPass, Message: "ok"}, nil
		}), GoalConfig{MaxIterations: 3})
	if _, err := p.Resume(context.Background(), nil); err == nil {
		t.Fatal("nil checkpoint accepted")
	}
}

func TestGoalAuditTerminalPaths(t *testing.T) {
	t.Run("pass", func(t *testing.T) {
		p, _ := NewGoalPipeline(
			goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
				return ExecutionReport{Report: "r", Usage: usage(3, 2), UsageComplete: true}, nil
			}),
			goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
				return Verification{Result: VerdictPass, Message: "ok"}, nil
			}), GoalConfig{MaxIterations: 3})
		res, _ := p.Run(context.Background(), "g")
		if res.Audit.StopReason != GoalStopVerdictPass || res.Audit.Status != GoalPassed || res.Audit.Iterations != 1 || res.Audit.TokensUsed != 5 || res.Audit.FinalMessage != "ok" {
			t.Fatalf("audit = %+v", res.Audit)
		}
	})
	t.Run("impossible", func(t *testing.T) {
		p, _ := NewGoalPipeline(
			goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
				return ExecutionReport{Report: "r"}, nil
			}),
			goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
				return Verification{Result: VerdictImpossible, Message: "cannot"}, nil
			}), GoalConfig{MaxIterations: 3})
		res, _ := p.Run(context.Background(), "g")
		if res.Audit.StopReason != GoalStopVerdictImpossible || res.Status != GoalImpossible {
			t.Fatalf("audit = %+v", res.Audit)
		}
	})
	t.Run("exhausted", func(t *testing.T) {
		p, _ := NewGoalPipeline(
			goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
				return ExecutionReport{Report: "r"}, nil
			}),
			goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
				return Verification{Result: VerdictFail, Message: "nope"}, nil
			}), GoalConfig{MaxIterations: 2})
		res, _ := p.Run(context.Background(), "g")
		if res.Audit.StopReason != GoalStopIterations || res.Status != GoalExhausted || res.Audit.Iterations != 2 || res.Audit.FinalMessage != "nope" {
			t.Fatalf("audit = %+v", res.Audit)
		}
	})
	t.Run("error", func(t *testing.T) {
		p, _ := NewGoalPipeline(
			goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
				return ExecutionReport{}, errors.New("boom")
			}),
			goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
				return Verification{Result: VerdictPass, Message: "ok"}, nil
			}), GoalConfig{MaxIterations: 3})
		res, err := p.Run(context.Background(), "g")
		if err == nil || res.Audit.StopReason != GoalStopError || res.Status != GoalError {
			t.Fatalf("audit = %+v err = %v", res.Audit, err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p, _ := NewGoalPipeline(
			goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
				cancel()
				return ExecutionReport{Report: "r"}, nil
			}),
			goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
				return Verification{Result: VerdictPass, Message: "ok"}, nil
			}), GoalConfig{MaxIterations: 3})
		res, err := p.Run(ctx, "g")
		if err == nil || res.Audit.StopReason != GoalStopCanceled || res.Status != GoalCanceled {
			t.Fatalf("audit = %+v err = %v", res.Audit, err)
		}
	})
}

func TestGoalPauseWhileIdleDiscarded(t *testing.T) {
	p, _ := NewGoalPipeline(
		goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
			return ExecutionReport{Report: "r"}, nil
		}),
		goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
			return Verification{Result: VerdictPass, Message: "ok"}, nil
		}), GoalConfig{MaxIterations: 3})
	p.Pause()
	res, err := p.Run(context.Background(), "g")
	if err != nil || res.Status != GoalPassed {
		t.Fatalf("stale pause affected run: status=%s err=%v", res.Status, err)
	}
}

func TestGoalPauseDuringFinalAttemptSettles(t *testing.T) {
	var p *GoalPipeline
	p, _ = NewGoalPipeline(
		goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
			return ExecutionReport{Report: "r"}, nil
		}),
		goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
			p.Pause()
			return Verification{Result: VerdictFail, Message: "nope"}, nil
		}), GoalConfig{MaxIterations: 1})
	res, err := p.Run(context.Background(), "g")
	if err != nil || res.Status != GoalExhausted || res.Checkpoint != nil {
		t.Fatalf("final-attempt pause: status=%s checkpoint=%v err=%v", res.Status, res.Checkpoint, err)
	}
}

func TestGoalBudgetStopsLoop(t *testing.T) {
	budget := &countingBudget{limit: 20}
	var verifyCalls int
	p, _ := NewGoalPipeline(
		goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
			return ExecutionReport{Report: "r", Usage: usage(10, 5), UsageComplete: true}, nil
		}),
		goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
			verifyCalls++
			return Verification{Result: VerdictFail, Message: "nope", Usage: usage(4, 2), UsageComplete: true}, nil
		}), GoalConfig{MaxIterations: 5, Budget: budget})
	res, err := p.Run(context.Background(), "g")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != GoalBudgetExceeded || res.Audit.StopReason != GoalStopBudget {
		t.Fatalf("status=%s audit=%+v, want budget stop", res.Status, res.Audit)
	}
	if verifyCalls != 1 {
		t.Fatalf("verify calls = %d, want 1 (budget stops before second attempt)", verifyCalls)
	}
	if res.Audit.TokensUsed != 21 {
		t.Fatalf("tokens = %d, want 21", res.Audit.TokensUsed)
	}
}

func TestGoalCheckpointOwnership(t *testing.T) {
	var p *GoalPipeline
	p, _ = NewGoalPipeline(
		goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
			return ExecutionReport{Report: "original", Usage: usage(1, 1), UsageComplete: true}, nil
		}),
		goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
			p.Pause()
			return Verification{Result: VerdictFail, Message: "fb"}, nil
		}), GoalConfig{MaxIterations: 3})
	res, _ := p.Run(context.Background(), "g")
	res.Attempts[0].Report.Report = "mutated"
	*res.Attempts[0].Report.Usage = model.ChatUsage{InputTokens: 999}
	if res.Checkpoint.Attempts[0].Report.Report != "original" {
		t.Fatal("checkpoint aliases result attempts")
	}
	if res.Checkpoint.Attempts[0].Report.Usage.InputTokens != 1 {
		t.Fatal("checkpoint aliases result usage")
	}
}

func TestGoalRunBusy(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	p, _ := NewGoalPipeline(
		goalExecutorFunc(func(context.Context, string, string) (ExecutionReport, error) {
			close(started)
			<-release
			return ExecutionReport{Report: "r"}, nil
		}),
		goalVerifierFunc(func(context.Context, string, ExecutionReport) (Verification, error) {
			return Verification{Result: VerdictPass, Message: "ok"}, nil
		}), GoalConfig{MaxIterations: 3})
	done := make(chan struct{})
	go func() {
		p.Run(context.Background(), "g")
		close(done)
	}()
	<-started
	if _, err := p.Run(context.Background(), "g"); !errors.Is(err, ErrGoalBusy) {
		t.Fatalf("overlapping run = %v, want ErrGoalBusy", err)
	}
	if _, err := p.Resume(context.Background(), &GoalCheckpoint{Goal: "g"}); !errors.Is(err, ErrGoalBusy) {
		t.Fatalf("overlapping resume = %v, want ErrGoalBusy", err)
	}
	close(release)
	<-done
}
