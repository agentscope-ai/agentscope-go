package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
)

// defaultHookTimeout is the per-command timeout when HookConfig.Timeout is unset
// (config documents a 30s default).
const defaultHookTimeout = 30 * time.Second

// defaultHookFailureThreshold is the consecutive-failure count that opens a
// command's circuit breaker when HookConfig.FailureThreshold is unset.
const defaultHookFailureThreshold = 3

// defaultHookCooldown is how long an open circuit skips its command before a
// half-open retry, when HookConfig.Cooldown is unset.
const defaultHookCooldown = 30 * time.Second

// maxAsyncHookRuns bounds in-flight fire-and-forget runs per command. Beyond
// the cap new async runs are dropped (fail-open) so a slow command cannot pile
// up unbounded processes under a hot event.
const maxAsyncHookRuns = 8

// maxHookOutputBytes bounds the output captured from a hook command for error
// reporting, so a runaway command cannot balloon memory before its timeout fires.
const maxHookOutputBytes = 8 << 10

// CommandHook is a SessionHook that runs external shell commands configured in
// settings (config.HookConfig) when its subscribed event fires. It is the
// external-executor slice of RFC #315 A3: config already loads
// Hooks map[string][]HookConfig, and this runs them.
//
// Trust model: the commands come from user/project settings
// (.agentscope/settings.json) and run with the host process's privileges, like
// git hooks. Only load settings from trusted sources.
//
// Each command receives a JSON object on stdin:
//
//	{"event": "<event_name>", "payload": <payload>}
//
// stdin is the complete, authoritative transport. The event name is also
// exposed through AGENTSCOPE_HOOK_EVENT, and the JSON envelope through
// AGENTSCOPE_HOOK_PAYLOAD for shell interpolation (e.g.
// `echo "$AGENTSCOPE_HOOK_EVENT"`). Environment entries have a platform size
// limit (128 KiB per entry on Linux, 32767 on Windows), so when the envelope
// exceeds maxHookEnvEntryBytes the payload variable holds a short marker
// pointing at stdin instead of the JSON — a large payload must never prevent
// the command from starting ("argument list too long").
//
// Each command runs under a per-command timeout (default 30s). A non-zero exit status
// returns an error, which stops the SessionHookManager.Fire chain — so a
// pre_turn command can block the turn, and a pre_tool_use command can block a
// tool call executed through a SessionEngine (which fires the tool events
// around its loop's ToolExecutor). Commands for one event run in configuration
// order.
//
// Failure circuit breaker: after FailureThreshold consecutive infrastructure
// failures (default 3) a command's circuit opens and the command is skipped
// fail-open for Cooldown seconds (default 30): On returns nil for it and the
// chain continues. An infrastructure failure is a run that says nothing about
// the event: the command timed out, could not start, or died from a signal.
// A non-zero exit is a DECISION, not a failure — for a blocking pre_turn /
// pre_tool_use hook it is a denial — so it keeps surfacing and never opens the
// circuit: a denying guard keeps blocking no matter how often it denies (a
// missing command also keeps blocking, since the shell reports it as a
// non-zero exit). Any run that completes, success or decision, resets the
// consecutive-failure count. After the cooldown one half-open trial run is
// allowed; a completed trial closes the circuit, another infrastructure
// failure re-opens it for a fresh cooldown. A negative FailureThreshold
// disables the breaker. State transitions follow completion order under
// concurrency.
//
// The breaker still fails open on infrastructure failures, including for
// blocking events: a guard command that keeps timing out is skipped during
// the cooldown. A guard that must run on every call needs a generous timeout
// and/or a negative failure_threshold.
//
// Async commands (HookConfig.Async) run fire-and-forget: On launches them and
// returns without waiting, so their failures never surface to Fire and an
// async pre_turn/pre_tool_use command cannot block. Async infrastructure
// failures still feed the circuit breaker; async runs are bounded by the same
// per-command timeout and are capped at maxAsyncHookRuns in flight per command
// (excess runs are dropped fail-open).
// An async command does not order itself against later commands in the chain.
//
// The SessionHook.On interface carries no context, so a running command is not
// canceled by the caller; it is bounded only by its own timeout. A host wires
// settings to the executor with RegisterCommandHooks, or opts into
// auto-registration through SessionEngineConfig.Hooks.
//
// On Unix a timeout kills the hook's whole process group (the shell and any
// children it spawned); on Windows only the direct process is killed, so
// spawned children may survive. WaitDelay bounds the wait for I/O pipes after
// cancellation so a timed-out hook cannot hang the caller.
type CommandHook struct {
	event    SessionHookEvent
	commands []*commandSpec
	// now is a test seam for the circuit-breaker clock; NewCommandHook sets
	// it to time.Now.
	now func() time.Time
}

type commandSpec struct {
	command          string
	timeout          time.Duration
	async            bool
	failureThreshold int // <= 0 disables the breaker
	cooldown         time.Duration

	// mu guards the mutable circuit-breaker and async bookkeeping below.
	mu            sync.Mutex
	failures      int
	openedAt      time.Time
	probing       bool
	asyncInFlight int
}

// NewCommandHook builds a hook for one event from config commands. It errors on
// an empty command, and on HookBudgetWarning: nothing fires that event
// automatically yet, so a command hook registered for it would never run.
// A Timeout <= 0 uses the 30s default, a FailureThreshold of 0 uses the default
// of 3 consecutive infrastructure failures (negative disables the breaker),
// and a Cooldown <= 0 uses the 30s default.
func NewCommandHook(event SessionHookEvent, cmds []config.HookConfig) (*CommandHook, error) {
	if event == HookBudgetWarning {
		return nil, fmt.Errorf("runtime: %s has no automatic firing point yet; a command hook for it would never run", event)
	}
	h := &CommandHook{event: event, now: time.Now}
	for _, c := range cmds {
		if strings.TrimSpace(c.Command) == "" {
			return nil, fmt.Errorf("runtime: %s hook has an empty command", event)
		}
		timeout := time.Duration(c.Timeout) * time.Second
		if timeout <= 0 {
			timeout = defaultHookTimeout
		}
		threshold := c.FailureThreshold
		if threshold == 0 {
			threshold = defaultHookFailureThreshold
		}
		if threshold < 0 {
			threshold = 0
		}
		cooldown := time.Duration(c.Cooldown) * time.Second
		if cooldown <= 0 {
			cooldown = defaultHookCooldown
		}
		h.commands = append(h.commands, &commandSpec{
			command:          c.Command,
			timeout:          timeout,
			async:            c.Async,
			failureThreshold: threshold,
			cooldown:         cooldown,
		})
	}
	return h, nil
}

// Events implements SessionHook.
func (h *CommandHook) Events() []SessionHookEvent { return []SessionHookEvent{h.event} }

// On implements SessionHook: it runs each configured command with the event
// payload on stdin, stopping at the first failure. Commands whose circuit is
// open are skipped fail-open; async commands are launched without waiting.
func (h *CommandHook) On(event SessionHookEvent, payload any) error {
	body, err := json.Marshal(map[string]any{"event": event.String(), "payload": payload})
	if err != nil {
		return fmt.Errorf("runtime: %s hook payload: %w", event, err)
	}
	for _, spec := range h.commands {
		run, probe := spec.start(h.now())
		if !run {
			continue
		}
		if spec.async {
			go func() {
				outcome, _ := runHookCommand(event, spec, body)
				spec.done(outcome, probe, h.now())
			}()
			continue
		}
		outcome, runErr := runHookCommand(event, spec, body)
		spec.done(outcome, probe, h.now())
		if runErr != nil {
			return runErr
		}
	}
	return nil
}

// start admits a run unless the circuit is open (fail-open skip) or the async
// cap is reached. It reports whether the admitted run is the half-open probe.
func (spec *commandSpec) start(now time.Time) (run bool, probe bool) {
	spec.mu.Lock()
	defer spec.mu.Unlock()
	if spec.failureThreshold > 0 && spec.failures >= spec.failureThreshold {
		if now.Sub(spec.openedAt) < spec.cooldown || spec.probing {
			return false, false
		}
		probe = true
	}
	if spec.async {
		if spec.asyncInFlight >= maxAsyncHookRuns {
			return false, false
		}
		spec.asyncInFlight++
	}
	if probe {
		spec.probing = true
	}
	return true, probe
}

// done records a run's outcome. A completed run — success or decision — closes
// the circuit: the command demonstrably still runs. Only infrastructure
// failures count toward (re-)opening it at the consecutive-failure threshold.
func (spec *commandSpec) done(outcome hookRunOutcome, probe bool, now time.Time) {
	spec.mu.Lock()
	defer spec.mu.Unlock()
	if spec.async {
		spec.asyncInFlight--
	}
	if probe {
		spec.probing = false
	}
	if spec.failureThreshold <= 0 {
		return
	}
	if outcome != hookRunInfraFailure {
		spec.failures = 0
		return
	}
	if spec.failures < spec.failureThreshold {
		spec.failures++
	}
	if spec.failures >= spec.failureThreshold {
		spec.openedAt = now
	}
}

// hookPayloadEnvKey is the environment variable carrying the JSON envelope.
const hookPayloadEnvKey = "AGENTSCOPE_HOOK_PAYLOAD"

// hookPayloadEnvValue returns the envelope for AGENTSCOPE_HOOK_PAYLOAD when the
// whole "KEY=value" entry fits the platform environment-entry limit, and a
// short marker pointing at stdin otherwise. stdin always carries the complete
// envelope regardless.
func hookPayloadEnvValue(body []byte) string {
	if len(hookPayloadEnvKey)+1+len(body) <= maxHookEnvEntryBytes {
		return string(body)
	}
	return fmt.Sprintf("[agentscope: payload of %d bytes exceeds the %d-byte environment entry limit; read the complete JSON envelope from stdin]",
		len(body), maxHookEnvEntryBytes)
}

// hookRunOutcome classifies a finished command run for the circuit breaker.
type hookRunOutcome int

const (
	// hookRunSuccess: the command ran and exited zero.
	hookRunSuccess hookRunOutcome = iota
	// hookRunDecision: the command ran to completion and exited non-zero.
	// That is a verdict on the event (a denial for a blocking hook), not an
	// infrastructure failure: it must keep surfacing and never opens the
	// breaker.
	hookRunDecision
	// hookRunInfraFailure: the run says nothing about the event — the command
	// timed out, could not start, or died from a signal. Only these feed the
	// breaker.
	hookRunInfraFailure
)

// runHookCommand runs one command and classifies the outcome for the breaker.
// A run that completed with a non-zero exit status is a decision (the shell
// reports a missing command as exit 127, which therefore keeps blocking);
// timeouts, start failures and signal deaths are infrastructure failures.
// The timeout check comes first because a timeout kill reports as a signal on
// Unix but as a plain non-zero exit on Windows.
func runHookCommand(event SessionHookEvent, spec *commandSpec, body []byte) (hookRunOutcome, error) {
	ctx, cancel := context.WithTimeout(context.Background(), spec.timeout)
	defer cancel()
	cmd := hookShellCommand(ctx, spec.command)
	cmd.Stdin = bytes.NewReader(body)
	cmd.Env = append(os.Environ(),
		"AGENTSCOPE_HOOK_EVENT="+event.String(),
		hookPayloadEnvKey+"="+hookPayloadEnvValue(body),
	)
	out := &cappedBuffer{limit: maxHookOutputBytes}
	cmd.Stdout = out
	cmd.Stderr = out
	runErr := cmd.Run()
	if runErr == nil {
		return hookRunSuccess, nil
	}
	outcome := hookRunInfraFailure
	if ctx.Err() == nil && cmd.ProcessState != nil && cmd.ProcessState.Exited() && cmd.ProcessState.ExitCode() != 0 {
		outcome = hookRunDecision
	}
	msg := strings.TrimSpace(out.String())
	if msg != "" {
		return outcome, fmt.Errorf("runtime: %s hook %q failed: %w: %s", event, spec.command, runErr, msg)
	}
	return outcome, fmt.Errorf("runtime: %s hook %q failed: %w", event, spec.command, runErr)
}

// cappedBuffer captures up to limit bytes and silently discards the rest, while
// satisfying io.Writer (it reports the full input as consumed).
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := c.limit - c.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = c.buf.Write(p)
	}
	return n, nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }

// hookEventByName maps settings event names to SessionHookEvent.
var hookEventByName = func() map[string]SessionHookEvent {
	m := make(map[string]SessionHookEvent, len(sessionHookEventNames))
	for i, name := range sessionHookEventNames {
		m[name] = SessionHookEvent(i)
	}
	return m
}()

// NewCommandHooks converts settings hooks (event name -> commands) into
// SessionHooks. Unknown event names, empty commands, and events with no
// automatic firing point (budget_warning) are errors; events with no commands
// are skipped.
func NewCommandHooks(hooks map[string][]config.HookConfig) ([]SessionHook, error) {
	var out []SessionHook
	for name, cmds := range hooks {
		if len(cmds) == 0 {
			continue
		}
		event, ok := hookEventByName[name]
		if !ok {
			return nil, fmt.Errorf("runtime: unknown hook event %q", name)
		}
		h, err := NewCommandHook(event, cmds)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, nil
}

// RegisterCommandHooks builds command hooks from settings and registers them
// with the manager. This is the settings-to-executor bridge: a host calls it
// once, e.g. RegisterCommandHooks(engine.Hooks(), projectCfg.Hooks).
func RegisterCommandHooks(m *SessionHookManager, hooks map[string][]config.HookConfig) error {
	if m == nil {
		return fmt.Errorf("runtime: nil hook manager")
	}
	hs, err := NewCommandHooks(hooks)
	if err != nil {
		return err
	}
	for _, h := range hs {
		m.Register(h)
	}
	return nil
}
