package pipeline

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// Verdict is a verifier's domain judgment, not a guarantee of correctness.
type Verdict string

const (
	VerdictPass       Verdict = "pass"
	VerdictFail       Verdict = "fail"
	VerdictImpossible Verdict = "impossible"
)

// ExecutionReport identifies artifacts and how to check the work.
// Usage covers only known model usage; false completeness is not zero cost.
type ExecutionReport struct {
	Report        string           `json:"report"`
	Usage         *model.ChatUsage `json:"-"`
	UsageComplete bool             `json:"-"`
}

// Verification contains an explicit judgment and supporting findings.
type Verification struct {
	Result        Verdict          `json:"result"`
	Message       string           `json:"message"`
	Usage         *model.ChatUsage `json:"-"`
	UsageComplete bool             `json:"-"`
}

// GoalExecutor performs one work attempt. Output correction must not repeat work.
type GoalExecutor interface {
	Execute(context.Context, string, string) (ExecutionReport, error)
}

// GoalVerifier checks the original goal against the reported artifacts.
type GoalVerifier interface {
	Verify(context.Context, string, ExecutionReport) (Verification, error)
}

// GoalConfig bounds work attempts. MaxIterations must be positive. Budget is
// optional token bounding; nil means unlimited tokens.
type GoalConfig struct {
	MaxIterations int
	Budget        GoalBudget
}

// GoalStatus distinguishes a settled judgment from operational failure.
type GoalStatus string

const (
	GoalPassed     GoalStatus = "passed"
	GoalImpossible GoalStatus = "impossible"
	GoalExhausted  GoalStatus = "exhausted"
	GoalError      GoalStatus = "error"
	GoalCanceled   GoalStatus = "canceled"
	// GoalPaused is a cooperative stop at an attempt boundary (Pause). The
	// result carries a GoalCheckpoint; Resume continues from it, possibly
	// in another process turn.
	GoalPaused GoalStatus = "paused"
	// GoalBudgetExceeded means the token budget stopped the loop. Like
	// exhausted it is a nil-error bounded stop, not an operational failure;
	// the audit records the tokens accounted.
	GoalBudgetExceeded GoalStatus = "budget_exceeded"
)

// GoalAttempt retains partial progress as well as completed verification.
type GoalAttempt struct {
	Report       ExecutionReport
	Verification *Verification
}

// GoalResult is an owned snapshot. A nil error does not imply GoalPassed.
type GoalResult struct {
	Status        GoalStatus
	Attempts      []GoalAttempt
	Usage         *model.ChatUsage
	UsageComplete bool
	// Audit records why the loop concluded. It is always populated,
	// including on error and cancellation paths.
	Audit GoalAudit
	// Checkpoint is non-nil only when Status is GoalPaused: the serializable
	// continuation state Resume accepts.
	Checkpoint *GoalCheckpoint
}

// ErrGoalBusy rejects overlapping runs on the same pipeline or agent adapter.
var ErrGoalBusy = errors.New("pipeline: goal run already active")

// GoalPipeline is an experimental bounded, sequential executor-verifier loop.
// It owns no workers, queue, persistence, or interactive resume protocol.
type GoalPipeline struct {
	executor       GoalExecutor
	verifier       GoalVerifier
	maxIterations  int
	budget         GoalBudget
	busy           atomic.Bool
	pauseRequested atomic.Bool
}

// NewGoalPipeline constructs a loop without changing participant state.
// Participants must not be shared with other active calls.
func NewGoalPipeline(executor GoalExecutor, verifier GoalVerifier, cfg GoalConfig) (*GoalPipeline, error) {
	if nilGoalParticipant(executor) || nilGoalParticipant(verifier) {
		return nil, fmt.Errorf("pipeline: executor and verifier are required")
	}
	if cfg.MaxIterations <= 0 {
		return nil, fmt.Errorf("pipeline: MaxIterations must be positive")
	}
	return &GoalPipeline{executor: executor, verifier: verifier, maxIterations: cfg.MaxIterations, budget: cfg.Budget}, nil
}
func nilGoalParticipant(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Func, reflect.Map, reflect.Slice, reflect.Interface, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

// Run performs up to MaxIterations work attempts. Passed, impossible and
// exhausted, paused and budget_exceeded are nil-error outcomes. Errors retain
// prior and partial progress. Custom participants must honor ctx; calls are
// never automatically replayed. A stale Pause request made while idle is
// discarded at the start of the run.
func (p *GoalPipeline) Run(ctx context.Context, goal string) (GoalResult, error) {
	out := GoalResult{Status: GoalError, UsageComplete: true}
	if ctx == nil {
		return out, fmt.Errorf("pipeline: nil context")
	}
	if strings.TrimSpace(goal) == "" {
		return out, fmt.Errorf("pipeline: empty goal")
	}
	if !p.busy.CompareAndSwap(false, true) {
		return out, ErrGoalBusy
	}
	defer p.busy.Store(false)
	p.pauseRequested.Store(false)
	return p.runLoop(ctx, &goalRunState{goal: goal, usageComplete: true})
}
func copyGoalUsage(u *model.ChatUsage) *model.ChatUsage {
	if u == nil {
		return nil
	}
	cp := *u
	return &cp
}
func addGoalUsage(total **model.ChatUsage, u *model.ChatUsage) {
	if u == nil {
		return
	}
	if *total == nil {
		*total = &model.ChatUsage{}
	}
	if (*total).TotalInputTokens > 0 || u.TotalInputTokens > 0 {
		(*total).TotalInputTokens = (*total).EffectiveInputTokens() + u.EffectiveInputTokens()
	}
	(*total).Time += u.Time
	(*total).InputTokens += u.InputTokens
	(*total).OutputTokens += u.OutputTokens
	(*total).CacheCreationInputTokens += u.CacheCreationInputTokens
	(*total).CacheInputTokens += u.CacheInputTokens
}
