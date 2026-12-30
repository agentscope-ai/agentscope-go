// Package arena runs several model candidates on the same task, compares their
// solutions with an injectable judge, and selects a winner. It is a bounded
// first version of multi-model competition: candidates run concurrently
// in-process, and the winner can be handed to an optional merge hook.
//
// Design decisions:
//   - Candidates are UnifiedAgents built per candidate model. UnifiedAgent.Reply
//     takes a concrete string (it does not implement the variadic agent.Agent
//     interface), so the arena runs them directly with the same concurrent
//     fan-out shape as runtime.FanOut rather than through that helper.
//   - Judging is injectable (Judge / JudgeFunc). With no judge configured the
//     arena falls back to selecting the first successful candidate in declared
//     order; real scoring or model-based judging is supplied by the caller.
//   - Worktree isolation and winner merge are deferred to a separate worktree
//     service. The arena depends only on the WorktreeMerger interface and does
//     not allocate or merge worktrees itself; with no merger configured the
//     winner is returned without merging.
//   - Candidates may carry agent options (Candidate.Options), applied after
//     the arena-derived toolkit and react config, so callers can attach a
//     permission context or sandbox policy to a candidate's tools. Without
//     options a candidate runs with no permission engine or sandbox policy.
package arena

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// Candidate is one model competing on the task.
type Candidate struct {
	Name         string
	Model        model.ChatModel
	SystemPrompt string
	Tools        []tool.Tool
	MaxIters     int
	// Options carries additional agent options (for example
	// agent.WithPermissionContext or agent.WithSandboxPolicy) applied to the
	// candidate's UnifiedAgent after the arena-derived toolkit and react
	// config, so callers can override those defaults.
	Options []agent.AgentOption
}

// Solution is a candidate's outcome on the task.
type Solution struct {
	Candidate string
	Output    string
	Err       error
	Duration  time.Duration
	TokensIn  int
	TokensOut int
}

// Verdict is the judge's comparison of the solutions.
type Verdict struct {
	Winner string
	Scores map[string]float64
	Reason string
}

// Judge compares solutions and selects a winner.
type Judge interface {
	Judge(ctx context.Context, task string, solutions []Solution) (Verdict, error)
}

// JudgeFunc adapts a function to Judge.
type JudgeFunc func(ctx context.Context, task string, solutions []Solution) (Verdict, error)

// Judge calls f.
func (f JudgeFunc) Judge(ctx context.Context, task string, solutions []Solution) (Verdict, error) {
	return f(ctx, task, solutions)
}

// WorktreeMerger merges the winning solution into the main line. It is the seam
// a worktree service implements; the arena does not allocate worktrees itself.
type WorktreeMerger interface {
	MergeWinner(ctx context.Context, task string, winner Solution) error
}

// Result is the outcome of an arena run.
type Result struct {
	Winner    string
	Solutions []Solution
	Verdict   Verdict
	Merged    bool
}

// Arena configures and runs competitions.
type Arena struct {
	judge   Judge
	merger  WorktreeMerger
	timeout time.Duration
}

// Option configures an Arena.
type Option func(*Arena)

// WithJudge sets the judge used to compare solutions. Nil selects the default
// first-success judge.
func WithJudge(judge Judge) Option {
	return func(a *Arena) { a.judge = judge }
}

// WithWorktreeMerger sets an optional hook invoked with the winning solution.
// Nil leaves the winner unmerged (worktree merging is deferred).
func WithWorktreeMerger(merger WorktreeMerger) Option {
	return func(a *Arena) { a.merger = merger }
}

// WithTimeout bounds the whole competition (candidate runs plus judging).
func WithTimeout(d time.Duration) Option {
	return func(a *Arena) { a.timeout = d }
}

// New creates an Arena.
func New(opts ...Option) *Arena {
	a := &Arena{}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// Run competes the candidates on task, judges the solutions, and returns the
// winner. Solutions are returned in candidate order regardless of completion
// order. A candidate failure is recorded in its Solution, not fatal to the run.
func (a *Arena) Run(ctx context.Context, task string, candidates []Candidate) (*Result, error) {
	if len(candidates) == 0 {
		return nil, fmt.Errorf("arena: no candidates")
	}
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if c.Name == "" {
			return nil, fmt.Errorf("arena: candidate name is required")
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("arena: duplicate candidate name %q", c.Name)
		}
		seen[c.Name] = true
		if c.Model == nil {
			return nil, fmt.Errorf("arena: candidate %q has no model", c.Name)
		}
	}

	if a.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.timeout)
		defer cancel()
	}

	solutions := a.compete(ctx, task, candidates)

	judge := a.judge
	if judge == nil {
		judge = firstSuccessJudge{}
	}
	verdict, err := judge.Judge(ctx, task, solutions)
	if err != nil {
		return nil, fmt.Errorf("arena: judge: %w", err)
	}
	winner, ok := findSolution(solutions, verdict.Winner)
	if !ok {
		return nil, fmt.Errorf("arena: judge selected unknown winner %q", verdict.Winner)
	}

	result := &Result{Winner: verdict.Winner, Solutions: solutions, Verdict: verdict}
	if a.merger != nil {
		if err := a.merger.MergeWinner(ctx, task, winner); err != nil {
			return result, fmt.Errorf("arena: merge winner: %w", err)
		}
		result.Merged = true
	}
	return result, nil
}

// compete runs all candidates concurrently, writing each result to its own
// index so no lock is needed; wg.Wait establishes happens-before for the reads.
func (a *Arena) compete(ctx context.Context, task string, candidates []Candidate) []Solution {
	solutions := make([]Solution, len(candidates))
	var wg sync.WaitGroup
	for i := range candidates {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			solutions[index] = runCandidate(ctx, task, &candidates[index])
		}(i)
	}
	wg.Wait()
	return solutions
}

func runCandidate(ctx context.Context, task string, c *Candidate) Solution {
	start := time.Now()
	prompt := c.SystemPrompt
	if prompt == "" {
		prompt = fmt.Sprintf("You are %s, competing to solve a task. Return your final answer as plain text. Be concise.", c.Name)
	}
	var opts []agent.AgentOption
	if len(c.Tools) > 0 {
		opts = append(opts, agent.WithToolkit(tool.NewToolkit(c.Tools...)))
	}
	if c.MaxIters > 0 {
		opts = append(opts, agent.WithReactConfig(agent.ReactConfig{MaxIters: c.MaxIters}))
	}
	opts = append(opts, c.Options...)
	ag := agent.NewUnifiedAgent(c.Name, prompt, c.Model, opts...)

	msg, err := ag.Reply(ctx, task)
	sol := Solution{Candidate: c.Name, Duration: time.Since(start), Err: err}
	if msg != nil {
		if text := msg.GetTextContent("\n"); text != nil {
			sol.Output = *text
		}
		if msg.Usage != nil {
			sol.TokensIn = msg.Usage.InputTokens
			sol.TokensOut = msg.Usage.OutputTokens
		}
	}
	return sol
}

func findSolution(solutions []Solution, name string) (Solution, bool) {
	for _, s := range solutions {
		if s.Candidate == name {
			return s, true
		}
	}
	return Solution{}, false
}

// firstSuccessJudge is the default judge: it selects the first candidate that
// produced a solution without error, in declared order.
type firstSuccessJudge struct{}

func (firstSuccessJudge) Judge(_ context.Context, _ string, solutions []Solution) (Verdict, error) {
	for _, s := range solutions {
		if s.Err == nil {
			return Verdict{Winner: s.Candidate, Reason: "first successful solution (default judge)"}, nil
		}
	}
	return Verdict{}, fmt.Errorf("arena: no successful solution to select")
}
