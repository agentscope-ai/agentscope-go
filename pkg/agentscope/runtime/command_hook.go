package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
)

// defaultHookTimeout is the per-command timeout when HookConfig.Timeout is unset
// (config documents a 30s default).
const defaultHookTimeout = 30 * time.Second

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
// The event name and the same JSON envelope are also exposed through the
// AGENTSCOPE_HOOK_EVENT and AGENTSCOPE_HOOK_PAYLOAD environment variables, which
// the shell interpolates in the command (e.g. `echo "$AGENTSCOPE_HOOK_EVENT"`).
//
// Each command runs under a per-command timeout (default 30s). A non-zero exit status
// returns an error, which stops the SessionHookManager.Fire chain — so a
// pre_turn or pre_tool_use command can block the turn/tool by exiting non-zero.
// Commands for one event run in configuration order.
//
// The SessionHook.On interface carries no context, so a running command is not
// canceled by the caller; it is bounded only by its own timeout. Environment
// variable interpolation, a failure circuit breaker, async hooks, file-change
// events, and auto-registration into a live SessionEngine are follow-ups; a host
// wires settings to the executor with RegisterCommandHooks.
//
// On Unix a timeout kills the hook's whole process group (the shell and any
// children it spawned); on Windows only the direct process is killed, so
// spawned children may survive. WaitDelay bounds the wait for I/O pipes after
// cancellation so a timed-out hook cannot hang the caller.
type CommandHook struct {
	event    SessionHookEvent
	commands []commandSpec
}

type commandSpec struct {
	command string
	timeout time.Duration
}

// NewCommandHook builds a hook for one event from config commands. It errors on
// an empty command. A Timeout <= 0 uses the 30s default.
func NewCommandHook(event SessionHookEvent, cmds []config.HookConfig) (*CommandHook, error) {
	h := &CommandHook{event: event}
	for _, c := range cmds {
		if strings.TrimSpace(c.Command) == "" {
			return nil, fmt.Errorf("runtime: %s hook has an empty command", event)
		}
		timeout := time.Duration(c.Timeout) * time.Second
		if timeout <= 0 {
			timeout = defaultHookTimeout
		}
		h.commands = append(h.commands, commandSpec{command: c.Command, timeout: timeout})
	}
	return h, nil
}

// Events implements SessionHook.
func (h *CommandHook) Events() []SessionHookEvent { return []SessionHookEvent{h.event} }

// On implements SessionHook: it runs each configured command with the event
// payload on stdin, stopping at the first failure.
func (h *CommandHook) On(event SessionHookEvent, payload any) error {
	body, err := json.Marshal(map[string]any{"event": event.String(), "payload": payload})
	if err != nil {
		return fmt.Errorf("runtime: %s hook payload: %w", event, err)
	}
	for _, spec := range h.commands {
		if err := runHookCommand(event, spec, body); err != nil {
			return err
		}
	}
	return nil
}

func runHookCommand(event SessionHookEvent, spec commandSpec, body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), spec.timeout)
	defer cancel()
	cmd := hookShellCommand(ctx, spec.command)
	cmd.Stdin = bytes.NewReader(body)
	cmd.Env = append(os.Environ(),
		"AGENTSCOPE_HOOK_EVENT="+event.String(),
		"AGENTSCOPE_HOOK_PAYLOAD="+string(body),
	)
	out := &cappedBuffer{limit: maxHookOutputBytes}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if msg != "" {
			return fmt.Errorf("runtime: %s hook %q failed: %w: %s", event, spec.command, err, msg)
		}
		return fmt.Errorf("runtime: %s hook %q failed: %w", event, spec.command, err)
	}
	return nil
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
// SessionHooks. Unknown event names and empty commands are errors; events with
// no commands are skipped.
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
