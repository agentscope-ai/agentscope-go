// Package workflow runs dynamic, embedded-JavaScript workflows that orchestrate
// agent fan-out. Scripts execute in-process on goja (a pure-Go ECMAScript
// engine, no CGO and no external runtime binary), and may call registered
// agents through host functions. Runs are durable: side-effecting steps are
// memoized in a Store so a run can resume after a process restart without
// re-invoking agents for already-completed steps.
//
// This is a bounded first version. The resume model is deterministic replay:
// the script re-runs from the top and each side-effecting host call (fanout,
// ask) is numbered in call order. A checkpoint stores the step number, the
// function, its arguments and its result; on resume a checkpoint matching the
// current call is replayed without re-invoking agents, while a step without a
// checkpoint (never reached, or failed before) runs again. Agent-level errors
// are returned to the script as error values (ask's error field, a fanout
// entry's error) and checkpointed like successes. On resume the last saved
// checkpoint is re-invoked when it carries such an error, so a transient agent
// failure (for example a 503) can recover; re-invoking a fanout step calls all
// of its agents again. Earlier checkpoints, including error values the script
// handled and moved past, replay unchanged. Host-level failures and run
// cancellation are never checkpointed, so those steps run again on resume. A
// checkpoint whose function or arguments differ from the current call fails
// the run, so scripts must issue these calls deterministically;
// non-deterministic control flow around them is not supported yet. Budget
// counters are per-execution and are not replayed.
//
// Host functions available to scripts:
//
//	fanout(task, names) -> [{name, output, error, durationMs}, ...]
//	ask(name, task)     -> {output, error}
//	budget()            -> {enabled, turnsUsed, tokensUsed, activeAgents, exceeded}
//	log(message)        -> undefined
//
// fanout returns one entry per requested name, ordered by the names argument
// (not completion order); name is the registered name, not the agent's ID.
// With a budget, MaxConcurrency makes excess agents wait for a free slot;
// turn, token and duration limits still fail calls once exceeded.
//
// The script's completion value is exported as the run result (JSON).
package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/dop251/goja"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/runtime"
)

// Engine executes workflow scripts against a registry of named agents and a
// durable Store. It is safe for concurrent use; each Run/Resume builds its own
// isolated goja runtime.
type Engine struct {
	mu        sync.RWMutex
	agents    map[string]agent.Agent
	store     Store
	budget    runtime.Budget
	hasBudget bool
	logger    func(string)
}

// Option configures an Engine.
type Option func(*Engine)

// WithBudget bridges a runtime.Budget into the workflow: each agent invocation
// consumes a turn and tokens, MaxConcurrency bounds how many agents run at
// once (excess agents wait for a free slot), and fanout refuses to launch once
// the turn/token/duration budget is exceeded.
func WithBudget(budget runtime.Budget) Option {
	return func(e *Engine) {
		e.budget = budget
		e.hasBudget = true
	}
}

// WithLogger sets a sink for the script's log() host function. Nil disables it.
func WithLogger(fn func(string)) Option {
	return func(e *Engine) { e.logger = fn }
}

// NewEngine creates an Engine backed by store. A nil store disables durability
// and Run/Resume return an error.
func NewEngine(store Store, opts ...Option) *Engine {
	e := &Engine{agents: make(map[string]agent.Agent), store: store}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Register binds a name to an agent for use by fanout/ask. Registering the same
// name again replaces the previous agent. *agent.UnifiedAgent does not
// implement agent.Agent directly; wrap it with NewUnifiedAgentAdapter.
func (e *Engine) Register(name string, a agent.Agent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.agents[name] = a
}

func (e *Engine) resolve(names []string) ([]agent.Agent, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]agent.Agent, 0, len(names))
	for _, name := range names {
		a, ok := e.agents[name]
		if !ok {
			return nil, fmt.Errorf("workflow: agent %q is not registered", name)
		}
		out = append(out, a)
	}
	return out, nil
}

// Run starts a new workflow run for script, persists it, and executes it to
// completion (or failure). The returned Run carries the result or error.
func (e *Engine) Run(ctx context.Context, script string) (*Run, error) {
	if e.store == nil {
		return nil, fmt.Errorf("workflow: nil store")
	}
	now := time.Now()
	run := &Run{
		ID:        agentscope.GenerateID(),
		Script:    script,
		Status:    RunRunning,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := e.store.Save(ctx, run); err != nil {
		return nil, err
	}
	return e.execute(ctx, run, nil)
}

// Resume reloads a persisted run and continues it. A completed run is returned
// as-is; an interrupted or failed run replays its checkpointed steps and then
// executes any remaining steps. If the last saved checkpoint carries an agent
// error, that step is re-invoked instead of replayed so a transient failure can
// recover. This is how a workflow survives a restart.
func (e *Engine) Resume(ctx context.Context, id string) (*Run, error) {
	if e.store == nil {
		return nil, fmt.Errorf("workflow: nil store")
	}
	run, err := e.store.Load(ctx, id)
	if err != nil {
		return nil, err
	}
	if run.Status == RunCompleted {
		return run, nil
	}
	return e.execute(ctx, run, run.Steps)
}

func (e *Engine) execute(ctx context.Context, run *Run, cached []StepCheckpoint) (*Run, error) {
	if err := ctx.Err(); err != nil {
		return e.finish(ctx, run, nil, err)
	}
	checkpoints := make(map[int]StepCheckpoint, len(cached))
	lastStep := -1
	for _, cp := range cached {
		if cp.Step < 0 || (cp.Func != "ask" && cp.Func != "fanout") || len(cp.Result) == 0 {
			return nil, fmt.Errorf("workflow: invalid checkpoint for step %d (func %q, %d result bytes)",
				cp.Step, cp.Func, len(cp.Result))
		}
		if _, dup := checkpoints[cp.Step]; dup {
			return nil, fmt.Errorf("workflow: duplicate checkpoint for step %d", cp.Step)
		}
		checkpoints[cp.Step] = cp
		if cp.Step > lastStep {
			lastStep = cp.Step
		}
	}
	ex := &execution{engine: e, run: run, checkpoints: checkpoints, ctx: ctx, vm: goja.New(), retryStep: -1}
	// A transient agent error frozen as the last saved step would make every
	// resume replay the same failure. Re-invoke that one step so the agent gets
	// another chance; earlier checkpoints (including handled errors) replay.
	if lastStep >= 0 && checkpointHasError(checkpoints[lastStep]) {
		ex.retryStep = lastStep
	}
	if e.hasBudget {
		ex.tracker = runtime.NewBudgetTracker(e.budget)
		if e.budget.MaxConcurrency > 0 {
			ex.sem = make(chan struct{}, e.budget.MaxConcurrency)
		}
	}
	ex.install()

	// goja runtimes are single-threaded; only Interrupt may be called from
	// another goroutine, which is how context cancellation halts the script.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			ex.vm.Interrupt(ctx.Err())
		case <-done:
		}
	}()
	value, err := ex.vm.RunString(run.Script)
	close(done)

	if err != nil {
		return e.finish(ctx, run, nil, mapJSError(ctx, err))
	}
	result, err := exportResult(value)
	if err != nil {
		return e.finish(ctx, run, nil, err)
	}
	return e.finish(ctx, run, result, nil)
}

// finish records the terminal state and persists it. The final save detaches
// from ctx cancellation so an interrupted run still records its progress.
func (e *Engine) finish(ctx context.Context, run *Run, result json.RawMessage, runErr error) (*Run, error) {
	run.UpdatedAt = time.Now()
	if runErr != nil {
		run.Status = RunFailed
		run.Error = runErr.Error()
	} else {
		run.Status = RunCompleted
		run.Result = result
		run.Error = ""
	}
	if err := e.store.Save(context.WithoutCancel(ctx), run); err != nil {
		return run, err
	}
	return run, runErr
}

func mapJSError(ctx context.Context, err error) error {
	var interrupted *goja.InterruptedError
	if errors.As(err, &interrupted) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if unwrapped := interrupted.Unwrap(); unwrapped != nil {
			return unwrapped
		}
		return fmt.Errorf("workflow: interrupted: %s", interrupted.Error())
	}
	var exception *goja.Exception
	if errors.As(err, &exception) {
		return fmt.Errorf("workflow: %s", exception.Error())
	}
	return err
}

func exportResult(value goja.Value) (json.RawMessage, error) {
	if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return json.RawMessage("null"), nil
	}
	data, err := json.Marshal(value.Export())
	if err != nil {
		return nil, fmt.Errorf("workflow: marshal result: %w", err)
	}
	return data, nil
}

// execution holds the per-run state shared by the host functions. It is only
// touched from the goja goroutine (except vm.Interrupt).
type execution struct {
	engine      *Engine
	run         *Run
	checkpoints map[int]StepCheckpoint
	ctx         context.Context
	vm          *goja.Runtime
	tracker     *runtime.BudgetTracker
	sem         chan struct{}
	cursor      int
	// retryStep is the index of the last saved checkpoint when it carries an
	// agent error; that step is re-invoked on resume instead of replayed. -1
	// means no step is retried.
	retryStep int
}

func (ex *execution) install() {
	_ = ex.vm.Set("fanout", ex.jsFanout)
	_ = ex.vm.Set("ask", ex.jsAsk)
	_ = ex.vm.Set("budget", ex.jsBudget)
	_ = ex.vm.Set("log", ex.jsLog)
}

// step memoizes a side-effecting call by step number (call index). On resume,
// a checkpoint for the same step, function and arguments is replayed without
// running work; a step without a checkpoint runs now. The exception is the
// last saved checkpoint when it carries an agent error (retryStep): it is
// re-invoked so a transient failure can recover. Agent errors are checkpointed
// as error values; host-level failures and cancellation are never checkpointed,
// so those steps run again on the next resume. Checkpoints that have not been
// replayed are kept untouched in run.Steps.
func (ex *execution) step(fn string, args any, work func() (any, error)) (goja.Value, error) {
	idx := ex.cursor
	ex.cursor++
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("workflow: encode args for step %d: %w", idx, err)
	}
	if cp, ok := ex.checkpoints[idx]; ok {
		if cp.Func != fn || !bytes.Equal(cp.Args, argsJSON) {
			return nil, fmt.Errorf("workflow: non-deterministic script: step %d checkpointed %s(%s) but now calls %s(%s)",
				idx, cp.Func, cp.Args, fn, argsJSON)
		}
		if idx != ex.retryStep {
			var replay any
			if err := json.Unmarshal(cp.Result, &replay); err != nil {
				return nil, fmt.Errorf("workflow: decode cached step %d: %w", idx, err)
			}
			return ex.vm.ToValue(replay), nil
		}
		// Last saved checkpoint with an agent error: fall through to re-invoke
		// the step instead of replaying the frozen error.
	}
	result, err := work()
	if err != nil {
		return nil, err
	}
	if ctxErr := ex.ctx.Err(); ctxErr != nil {
		// Canceled while work was in flight: do not record a completed step.
		return nil, ctxErr
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("workflow: encode step %d: %w", idx, err)
	}
	ex.checkpoints[idx] = StepCheckpoint{Step: idx, Func: fn, Args: argsJSON, Result: data}
	ex.run.Steps = sortedCheckpoints(ex.checkpoints)
	ex.run.UpdatedAt = time.Now()
	if err := ex.engine.store.Save(context.WithoutCancel(ex.ctx), ex.run); err != nil {
		return nil, err
	}
	return ex.vm.ToValue(result), nil
}

// errorField is the error value carried by an ask result or a fanout entry.
type errorField struct {
	Error *string `json:"error"`
}

// checkpointHasError reports whether a checkpoint's result carries an agent
// error value: ask's top-level error field, or any fanout entry's error. A
// result that cannot be decoded is treated as error-free so the normal replay
// path surfaces the decode failure.
func checkpointHasError(cp StepCheckpoint) bool {
	switch cp.Func {
	case "ask":
		var entry errorField
		if err := json.Unmarshal(cp.Result, &entry); err != nil {
			return false
		}
		return entry.Error != nil
	case "fanout":
		var entries []errorField
		if err := json.Unmarshal(cp.Result, &entries); err != nil {
			return false
		}
		for _, e := range entries {
			if e.Error != nil {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// sortedCheckpoints renders the checkpoint map as a step-ordered slice.
func sortedCheckpoints(m map[int]StepCheckpoint) []StepCheckpoint {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := make([]StepCheckpoint, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}

// abortOrPanic surfaces a host-call failure to the script. Run cancellation
// halts the VM with an interrupt (uncatchable by JS try/catch) instead of a
// catchable exception, so a script cannot swallow the cancellation.
func (ex *execution) abortOrPanic(err error) goja.Value {
	if ctxErr := ex.ctx.Err(); ctxErr != nil {
		ex.vm.Interrupt(ctxErr)
		return goja.Undefined()
	}
	panic(ex.vm.NewGoError(err))
}

func (ex *execution) jsFanout(call goja.FunctionCall) goja.Value {
	task := call.Argument(0).String()
	names, err := toStringSlice(call.Argument(1))
	if err != nil {
		panic(ex.vm.NewGoError(err))
	}
	value, err := ex.step("fanout", []any{task, names}, func() (any, error) { return ex.doFanout(task, names) })
	if err != nil {
		return ex.abortOrPanic(err)
	}
	return value
}

// doFanout runs one goroutine per requested name and writes each result to its
// own slot, so entries keep the requested order and registered names regardless
// of completion order. wg.Wait establishes happens-before for the reads.
func (ex *execution) doFanout(task string, names []string) (any, error) {
	agents, err := ex.engine.resolve(names)
	if err != nil {
		return nil, err
	}
	if ex.tracker != nil && ex.tracker.Exceeded() {
		return nil, agenterrors.ErrBudgetExceeded
	}
	out := make([]map[string]any, len(agents))
	var wg sync.WaitGroup
	for i, a := range agents {
		wg.Add(1)
		go func(i int, a agent.Agent) {
			defer wg.Done()
			if ex.tracker != nil {
				a = &budgetAgent{Agent: a, tracker: ex.tracker, sem: ex.sem}
			}
			start := time.Now()
			msg, err := a.Reply(ex.ctx, task)
			out[i] = fanOutEntry(names[i], msg, err, time.Since(start))
		}(i, a)
	}
	wg.Wait()
	if ctxErr := ex.ctx.Err(); ctxErr != nil {
		// Cancellation is not a fanout result: propagate it so the step is
		// retried on resume instead of replaying canceled entries.
		return nil, ctxErr
	}
	return out, nil
}

func fanOutEntry(name string, msg *message.Msg, err error, d time.Duration) map[string]any {
	entry := map[string]any{
		"name":       name,
		"durationMs": d.Milliseconds(),
		"output":     "",
		"error":      nil,
	}
	if err != nil {
		entry["error"] = err.Error()
	}
	if msg != nil {
		if text := msg.GetTextContent("\n"); text != nil {
			entry["output"] = *text
		}
	}
	return entry
}

func (ex *execution) jsAsk(call goja.FunctionCall) goja.Value {
	name := call.Argument(0).String()
	task := call.Argument(1).String()
	value, err := ex.step("ask", []string{name, task}, func() (any, error) { return ex.doAsk(name, task) })
	if err != nil {
		return ex.abortOrPanic(err)
	}
	return value
}

func (ex *execution) doAsk(name, task string) (any, error) {
	agents, err := ex.engine.resolve([]string{name})
	if err != nil {
		return nil, err
	}
	a := agents[0]
	if ex.tracker != nil {
		if ex.tracker.Exceeded() {
			return nil, agenterrors.ErrBudgetExceeded
		}
		a = &budgetAgent{Agent: a, tracker: ex.tracker, sem: ex.sem}
	}
	out, err := a.Reply(ex.ctx, task)
	if err != nil && errors.Is(err, agenterrors.ErrBudgetExceeded) {
		return nil, err
	}
	if ctxErr := ex.ctx.Err(); ctxErr != nil {
		// Run cancellation is not an agent result: propagate it so the step
		// is retried on resume instead of replaying the cancellation.
		return nil, ctxErr
	}
	entry := map[string]any{"output": "", "error": nil}
	if err != nil {
		entry["error"] = err.Error()
	}
	if out != nil {
		if text := out.GetTextContent("\n"); text != nil {
			entry["output"] = *text
		}
	}
	return entry, nil
}

func (ex *execution) jsBudget(_ goja.FunctionCall) goja.Value {
	if ex.tracker == nil {
		return ex.vm.ToValue(map[string]any{"enabled": false})
	}
	return ex.vm.ToValue(map[string]any{
		"enabled":      true,
		"turnsUsed":    ex.tracker.TurnsUsed(),
		"tokensUsed":   ex.tracker.TokensUsed(),
		"activeAgents": ex.tracker.ActiveAgents(),
		"exceeded":     ex.tracker.Exceeded(),
	})
}

func (ex *execution) jsLog(call goja.FunctionCall) goja.Value {
	if ex.engine.logger != nil {
		ex.engine.logger(call.Argument(0).String())
	}
	return goja.Undefined()
}

func toStringSlice(value goja.Value) ([]string, error) {
	if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return nil, fmt.Errorf("workflow: expected an array of agent names")
	}
	exported := value.Export()
	arr, ok := exported.([]interface{})
	if !ok {
		return nil, fmt.Errorf("workflow: expected an array of agent names, got %T", exported)
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		name, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("workflow: agent names must be strings")
		}
		out = append(out, name)
	}
	return out, nil
}

// budgetAgent bridges a runtime.BudgetTracker into an agent invocation. When
// sem is non-nil it gates concurrency: excess invocations wait for a slot (or
// ctx cancellation) instead of failing with ErrBudgetExceeded.
type budgetAgent struct {
	agent.Agent
	tracker *runtime.BudgetTracker
	sem     chan struct{}
}

func (b *budgetAgent) Reply(ctx context.Context, args ...any) (*message.Msg, error) {
	if b.sem != nil {
		select {
		case b.sem <- struct{}{}:
			defer func() { <-b.sem }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if b.tracker.Exceeded() {
		return nil, agenterrors.ErrBudgetExceeded
	}
	if err := b.tracker.AddTurn(); err != nil {
		return nil, err
	}
	if err := b.tracker.AcquireAgent(); err != nil {
		return nil, err
	}
	defer b.tracker.ReleaseAgent()
	out, err := b.Agent.Reply(ctx, args...)
	if out != nil && out.Usage != nil {
		_ = b.tracker.AddTokens(out.Usage.InputTokens + out.Usage.OutputTokens)
	}
	return out, err
}
