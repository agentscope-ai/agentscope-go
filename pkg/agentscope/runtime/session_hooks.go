package runtime

import "sync"

// SessionHookEvent identifies the type of session lifecycle event.
type SessionHookEvent int

const (
	// HookSessionStart fires when a session begins.
	HookSessionStart SessionHookEvent = iota
	// HookSessionEnd fires when a session ends.
	HookSessionEnd
	// HookPreTurn fires before each conversation turn.
	HookPreTurn
	// HookPostTurn fires after each conversation turn completes.
	HookPostTurn
	// HookPreToolUse fires before a tool call executed by a SessionEngine's
	// loop reaches its ToolExecutor. A hook error blocks the call: it never
	// executes and the block surfaces to the model as an error tool result.
	HookPreToolUse
	// HookPostToolUse fires after a tool call executed by a SessionEngine's
	// loop completes. It is advisory: the tool already ran, so hook errors do
	// not change the tool result.
	HookPostToolUse
	// HookBudgetWarning is reserved for resource consumption approaching the
	// budget limit. Nothing fires it automatically yet; a host may fire it
	// manually via SessionHookManager.Fire. NewCommandHook/NewCommandHooks
	// reject it so a configured command hook cannot silently never run.
	HookBudgetWarning
	// HookSubagentStart fires when a sub-agent is spawned.
	HookSubagentStart
	// HookSubagentEnd fires when a sub-agent finishes.
	HookSubagentEnd
	// HookFileChange fires when files in the session workspace change. It is
	// advisory (non-blocking): hosts fire it via SessionEngine.FireFileChange
	// after observing a change, e.g. from a file watcher or a tool result.
	HookFileChange
)

var sessionHookEventNames = [...]string{
	"session_start",
	"session_end",
	"pre_turn",
	"post_turn",
	"pre_tool_use",
	"post_tool_use",
	"budget_warning",
	"subagent_start",
	"subagent_end",
	"file_change",
}

// String returns the snake_case name of the event.
func (e SessionHookEvent) String() string {
	if int(e) < len(sessionHookEventNames) {
		return sessionHookEventNames[e]
	}
	return "unknown"
}

// SessionHook is the interface for hooks that react to session lifecycle events.
type SessionHook interface {
	On(event SessionHookEvent, payload any) error
	Events() []SessionHookEvent
}

// FuncHook is a convenience SessionHook backed by a plain function.
type FuncHook struct {
	Fn   func(SessionHookEvent, any) error
	Evts []SessionHookEvent
}

// On calls the wrapped function.
func (h *FuncHook) On(event SessionHookEvent, payload any) error {
	return h.Fn(event, payload)
}

// Events returns the set of events this hook subscribes to.
func (h *FuncHook) Events() []SessionHookEvent {
	return h.Evts
}

// SessionHookManager manages a set of SessionHooks and dispatches events to
// the subset of hooks that subscribed to each event type.
type SessionHookManager struct {
	mu    sync.RWMutex
	hooks []SessionHook
	index map[SessionHookEvent][]SessionHook
}

// NewSessionHookManager creates an empty SessionHookManager.
func NewSessionHookManager() *SessionHookManager {
	return &SessionHookManager{
		index: make(map[SessionHookEvent][]SessionHook),
	}
}

// Register adds a hook. It is indexed by the events returned from hook.Events().
func (m *SessionHookManager) Register(hook SessionHook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hooks = append(m.hooks, hook)
	for _, e := range hook.Events() {
		m.index[e] = append(m.index[e], hook)
	}
}

// Fire dispatches an event to every hook subscribed to it, in registration
// order. If any hook returns an error the chain stops and the error is returned.
func (m *SessionHookManager) Fire(event SessionHookEvent, payload any) error {
	m.mu.RLock()
	hooks := m.index[event]
	m.mu.RUnlock()

	for _, h := range hooks {
		if err := h.On(event, payload); err != nil {
			return err
		}
	}
	return nil
}

// HookCount returns the total number of registered hooks.
func (m *SessionHookManager) HookCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.hooks)
}
