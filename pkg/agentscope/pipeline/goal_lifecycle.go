package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// GoalBudget bounds the tokens a goal loop may consume. AddTokens records
// consumption (the tokens are already spent) and returns an error when the
// budget is spent; Exceeded reports the same condition without recording.
// runtime.BudgetTracker satisfies this interface structurally, so a host can
// bound one pipeline — or several, plus other work — with a shared tracker.
// The interface keeps pipeline independent of runtime (runtime imports the
// agent layer) and lets tests substitute a mock. Implementations must be safe
// for concurrent use when shared.
//
// Bounding is at attempt granularity: an in-flight provider call cannot be
// interrupted mid-call, so a single attempt (execute plus verify) may overshoot
// the limit; the loop stops before starting further work. Usage the
// participants do not report is not counted (UsageComplete records that).
type GoalBudget interface {
	AddTokens(n int) error
	Exceeded() bool
}

// GoalStopReason names why a goal loop concluded, for the completion audit.
type GoalStopReason string

const (
	GoalStopVerdictPass       GoalStopReason = "verdict_pass"
	GoalStopVerdictImpossible GoalStopReason = "verdict_impossible"
	GoalStopIterations        GoalStopReason = "iterations_exhausted"
	GoalStopBudget            GoalStopReason = "token_budget"
	GoalStopPaused            GoalStopReason = "paused"
	GoalStopError             GoalStopReason = "error"
	GoalStopCanceled          GoalStopReason = "canceled"
)

// GoalAudit is the completion record of one loop run: the judgment that ended
// it, the work it took and the tokens accounted. It is a record of the loop's
// own accounting, not a guarantee of correctness: TokensUsed covers only
// usage the participants reported, and UsageComplete=false means it may
// undercount. Iterations counts attempts started, including a final partial
// one. FinalMessage is the last verification message, or the stopping error.
type GoalAudit struct {
	Goal          string         `json:"goal"`
	Status        GoalStatus     `json:"status"`
	StopReason    GoalStopReason `json:"stop_reason"`
	Iterations    int            `json:"iterations"`
	TokensUsed    int            `json:"tokens_used"`
	UsageComplete bool           `json:"usage_complete"`
	FinalMessage  string         `json:"final_message,omitempty"`
}

// GoalCheckpoint is the serializable continuation state of a paused goal
// loop: the goal, the verifier feedback for the next attempt, the completed
// attempts and the accumulated usage. Persist it across turns (JSON) and hand
// it to Resume on the same or a rebuilt pipeline with the same MaxIterations.
// A checkpoint is only produced at a clean attempt boundary, so every attempt
// it carries is verified with a fail verdict. Usage travels with the
// checkpoint even though ExecutionReport.Usage alone does not serialize.
type GoalCheckpoint struct {
	Goal           string           `json:"goal"`
	Feedback       string           `json:"feedback,omitempty"`
	IterationsDone int              `json:"iterations_done"`
	Attempts       []GoalAttempt    `json:"attempts,omitempty"`
	Usage          *model.ChatUsage `json:"usage,omitempty"`
	UsageComplete  bool             `json:"usage_complete"`
	TokensUsed     int              `json:"tokens_used"`
}

// goalAttemptRecord carries an attempt's usage across JSON, which
// ExecutionReport and Verification deliberately omit from their own tags.
type goalAttemptRecord struct {
	Report              string                  `json:"report"`
	ReportUsage         *model.ChatUsage        `json:"report_usage,omitempty"`
	ReportUsageComplete bool                    `json:"report_usage_complete"`
	Verification        *goalVerificationRecord `json:"verification,omitempty"`
}

type goalVerificationRecord struct {
	Result        Verdict          `json:"result"`
	Message       string           `json:"message"`
	Usage         *model.ChatUsage `json:"usage,omitempty"`
	UsageComplete bool             `json:"usage_complete"`
}

type goalCheckpointJSON struct {
	Goal           string              `json:"goal"`
	Feedback       string              `json:"feedback,omitempty"`
	IterationsDone int                 `json:"iterations_done"`
	Attempts       []goalAttemptRecord `json:"attempts,omitempty"`
	Usage          *model.ChatUsage    `json:"usage,omitempty"`
	UsageComplete  bool                `json:"usage_complete"`
	TokensUsed     int                 `json:"tokens_used"`
}

// MarshalJSON serializes the checkpoint including attempt usage. The value
// receiver is deliberate: json.Marshal must invoke it for a non-addressable
// GoalCheckpoint value (a host marshaling the checkpoint it persisted), which
// a pointer receiver would silently skip.
func (cp GoalCheckpoint) MarshalJSON() ([]byte, error) { //nolint:gocritic // hugeParam: value receiver required for json.Marshaler on non-addressable values.
	out := goalCheckpointJSON{
		Goal:           cp.Goal,
		Feedback:       cp.Feedback,
		IterationsDone: cp.IterationsDone,
		Usage:          copyGoalUsage(cp.Usage),
		UsageComplete:  cp.UsageComplete,
		TokensUsed:     cp.TokensUsed,
	}
	for _, attempt := range cp.Attempts {
		record := goalAttemptRecord{
			Report:              attempt.Report.Report,
			ReportUsage:         copyGoalUsage(attempt.Report.Usage),
			ReportUsageComplete: attempt.Report.UsageComplete,
		}
		if v := attempt.Verification; v != nil {
			record.Verification = &goalVerificationRecord{
				Result:        v.Result,
				Message:       v.Message,
				Usage:         copyGoalUsage(v.Usage),
				UsageComplete: v.UsageComplete,
			}
		}
		out.Attempts = append(out.Attempts, record)
	}
	return json.Marshal(out)
}

// UnmarshalJSON restores a checkpoint written by MarshalJSON.
func (cp *GoalCheckpoint) UnmarshalJSON(data []byte) error {
	var raw goalCheckpointJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*cp = GoalCheckpoint{
		Goal:           raw.Goal,
		Feedback:       raw.Feedback,
		IterationsDone: raw.IterationsDone,
		Usage:          copyGoalUsage(raw.Usage),
		UsageComplete:  raw.UsageComplete,
		TokensUsed:     raw.TokensUsed,
	}
	for _, record := range raw.Attempts {
		attempt := GoalAttempt{
			Report: ExecutionReport{
				Report:        record.Report,
				Usage:         copyGoalUsage(record.ReportUsage),
				UsageComplete: record.ReportUsageComplete,
			},
		}
		if v := record.Verification; v != nil {
			attempt.Verification = &Verification{
				Result:        v.Result,
				Message:       v.Message,
				Usage:         copyGoalUsage(v.Usage),
				UsageComplete: v.UsageComplete,
			}
		}
		cp.Attempts = append(cp.Attempts, attempt)
	}
	return nil
}

// Pause requests a cooperative stop of the active run at the next attempt
// boundary: the in-flight attempt (execute and verify) finishes, then Run or
// Resume returns GoalPaused with a GoalCheckpoint. It is safe to call from
// any goroutine, including a participant's own callback. A request made while
// no run is active is discarded at the next start; a request during the final
// attempt may have no effect if the loop settles first.
func (p *GoalPipeline) Pause() {
	p.pauseRequested.Store(true)
}

// Resume continues a paused loop from cp, performing up to
// MaxIterations-cp.IterationsDone further attempts. The goal, feedback,
// attempts and usage carry over; the returned GoalResult covers the whole
// run, checkpointed attempts included. cp must come from a GoalPaused result
// (every attempt verified fail, IterationsDone matching the attempt count,
// iterations remaining); anything else is rejected without starting work.
// The caller owns cp; Resume copies it and never mutates it. A budget shared
// with other work may already be spent, which stops the resume at once. A nil
// checkpoint is rejected.
func (p *GoalPipeline) Resume(ctx context.Context, cp *GoalCheckpoint) (GoalResult, error) {
	out := GoalResult{Status: GoalError, UsageComplete: true}
	if ctx == nil {
		return out, fmt.Errorf("pipeline: nil context")
	}
	if cp == nil {
		return out, fmt.Errorf("pipeline: nil checkpoint")
	}
	st, err := p.stateFromCheckpoint(cp)
	if err != nil {
		return out, err
	}
	if !p.busy.CompareAndSwap(false, true) {
		return out, ErrGoalBusy
	}
	defer p.busy.Store(false)
	p.pauseRequested.Store(false)
	return p.runLoop(ctx, st)
}

// stateFromCheckpoint validates cp and copies it into loop state.
func (p *GoalPipeline) stateFromCheckpoint(cp *GoalCheckpoint) (*goalRunState, error) {
	var st goalRunState
	if strings.TrimSpace(cp.Goal) == "" {
		return nil, fmt.Errorf("pipeline: checkpoint has an empty goal")
	}
	if cp.IterationsDone < 0 || cp.IterationsDone >= p.maxIterations {
		return nil, fmt.Errorf("pipeline: checkpoint has no remaining iterations (%d done, max %d)", cp.IterationsDone, p.maxIterations)
	}
	if cp.TokensUsed < 0 {
		return nil, fmt.Errorf("pipeline: checkpoint has negative token accounting")
	}
	if len(cp.Attempts) != cp.IterationsDone {
		return nil, fmt.Errorf("pipeline: checkpoint attempt count %d does not match iterations done %d", len(cp.Attempts), cp.IterationsDone)
	}
	for i, attempt := range cp.Attempts {
		if strings.TrimSpace(attempt.Report.Report) == "" {
			return nil, fmt.Errorf("pipeline: checkpoint attempt %d has an empty report", i+1)
		}
		v := attempt.Verification
		if v == nil || v.Result != VerdictFail || strings.TrimSpace(v.Message) == "" {
			return nil, fmt.Errorf("pipeline: checkpoint attempt %d is not a completed fail verification; only a clean pause boundary can resume", i+1)
		}
	}
	st = goalRunState{
		goal:          cp.Goal,
		feedback:      cp.Feedback,
		done:          cp.IterationsDone,
		usage:         copyGoalUsage(cp.Usage),
		usageComplete: cp.UsageComplete,
		tokens:        cp.TokensUsed,
	}
	for _, attempt := range cp.Attempts {
		report := attempt.Report
		report.Usage = copyGoalUsage(report.Usage)
		copied := GoalAttempt{Report: report}
		if v := attempt.Verification; v != nil {
			vc := *v
			vc.Usage = copyGoalUsage(v.Usage)
			copied.Verification = &vc
		}
		st.attempts = append(st.attempts, copied)
	}
	if len(st.attempts) > 0 {
		st.lastMessage = st.attempts[len(st.attempts)-1].Verification.Message
	}
	return &st, nil
}

// goalRunState is the loop's continuation state: everything a checkpoint
// carries plus the running token accounting.
type goalRunState struct {
	goal          string
	feedback      string
	done          int
	attempts      []GoalAttempt
	usage         *model.ChatUsage
	usageComplete bool
	tokens        int
	lastMessage   string
}

// runLoop is the shared executor-verifier loop behind Run and Resume. It
// preserves the original Run semantics (feedback chaining, usage accounting,
// partial-progress retention) and adds the pause gate, token bounding and the
// completion audit.
func (p *GoalPipeline) runLoop(ctx context.Context, st *goalRunState) (GoalResult, error) {
	out := GoalResult{Status: GoalError, Attempts: st.attempts, Usage: st.usage, UsageComplete: st.usageComplete}
	finish := func(reason GoalStopReason, finalMessage string) GoalResult {
		out.Audit = GoalAudit{
			Goal:          st.goal,
			Status:        out.Status,
			StopReason:    reason,
			Iterations:    len(out.Attempts),
			TokensUsed:    st.tokens,
			UsageComplete: out.UsageComplete,
			FinalMessage:  finalMessage,
		}
		return out
	}
	fail := func(err error) (GoalResult, error) {
		if ctx.Err() != nil {
			out.Status = GoalCanceled
			return finish(GoalStopCanceled, ctx.Err().Error()), ctx.Err()
		}
		return finish(GoalStopError, err.Error()), err
	}
	// account records one participant's usage against the budget. It returns
	// the budget's rejection, if any: the tokens are already spent, so they
	// stay recorded and the loop stops before further work.
	account := func(u *model.ChatUsage) error {
		if u == nil {
			return nil
		}
		delta := u.EffectiveInputTokens() + u.OutputTokens
		st.tokens += delta
		if p.budget == nil || delta <= 0 {
			return nil
		}
		return p.budget.AddTokens(delta)
	}
	budgetStop := func(budgetErr error) (GoalResult, error) {
		out.Status = GoalBudgetExceeded
		message := "token budget exceeded"
		if budgetErr != nil {
			message = budgetErr.Error()
		}
		return finish(GoalStopBudget, message), nil
	}
	for i := st.done; i < p.maxIterations; i++ {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if p.pauseRequested.Load() {
			out.Status = GoalPaused
			cp := GoalCheckpoint{
				Goal:           st.goal,
				Feedback:       st.feedback,
				IterationsDone: len(out.Attempts),
				Usage:          copyGoalUsage(out.Usage),
				UsageComplete:  out.UsageComplete,
				TokensUsed:     st.tokens,
			}
			// The checkpoint owns its attempts: a host persisting it must
			// not alias the result snapshot the caller may still inspect.
			for _, attempt := range out.Attempts {
				report := attempt.Report
				report.Usage = copyGoalUsage(report.Usage)
				copied := GoalAttempt{Report: report}
				if v := attempt.Verification; v != nil {
					vc := *v
					vc.Usage = copyGoalUsage(v.Usage)
					copied.Verification = &vc
				}
				cp.Attempts = append(cp.Attempts, copied)
			}
			out.Checkpoint = &cp
			return finish(GoalStopPaused, st.lastMessage), nil
		}
		if p.budget != nil && p.budget.Exceeded() {
			return budgetStop(nil)
		}
		report, err := p.executor.Execute(ctx, st.goal, st.feedback)
		report.Usage = copyGoalUsage(report.Usage)
		out.Attempts = append(out.Attempts, GoalAttempt{Report: report})
		addGoalUsage(&out.Usage, report.Usage)
		out.UsageComplete = out.UsageComplete && report.UsageComplete
		budgetErr := account(report.Usage)
		if err != nil {
			return fail(fmt.Errorf("pipeline: execution attempt %d: %w", i+1, err))
		}
		if err = ctx.Err(); err != nil {
			return fail(err)
		}
		if strings.TrimSpace(report.Report) == "" {
			return fail(fmt.Errorf("pipeline: empty execution report"))
		}
		if budgetErr != nil {
			return budgetStop(budgetErr)
		}
		// Give custom verifiers their own copy, not the returned history's usage.
		input := report
		input.Usage = copyGoalUsage(report.Usage)
		v, err := p.verifier.Verify(ctx, st.goal, input)
		v.Usage = copyGoalUsage(v.Usage)
		out.Attempts[len(out.Attempts)-1].Verification = &v
		addGoalUsage(&out.Usage, v.Usage)
		out.UsageComplete = out.UsageComplete && v.UsageComplete
		budgetErr = account(v.Usage)
		if err != nil {
			return fail(fmt.Errorf("pipeline: verification attempt %d: %w", i+1, err))
		}
		if err = ctx.Err(); err != nil {
			return fail(err)
		}
		if strings.TrimSpace(v.Message) == "" {
			return fail(fmt.Errorf("pipeline: empty verification message"))
		}
		st.lastMessage = v.Message
		if budgetErr != nil {
			return budgetStop(budgetErr)
		}
		switch v.Result {
		case VerdictPass:
			out.Status = GoalPassed
			return finish(GoalStopVerdictPass, v.Message), nil
		case VerdictImpossible:
			out.Status = GoalImpossible
			return finish(GoalStopVerdictImpossible, v.Message), nil
		case VerdictFail:
			st.feedback = v.Message
			st.done = i + 1
		default:
			return fail(fmt.Errorf("pipeline: invalid verdict %q", v.Result))
		}
	}
	out.Status = GoalExhausted
	return finish(GoalStopIterations, st.lastMessage), nil
}
