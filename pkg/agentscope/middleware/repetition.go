package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sync"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/audit"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// RepetitionBreakerMiddleware stops an agent from spinning on identical
// tool calls (HARNESS_DESIGN E1) — a common cost blowout shape. The call
// signature key includes the tool name and input; only successful calls
// count (a failed call legitimately may be retried and resets the streak).
// At the threshold a system-prompt hint is injected asking the model to
// change strategy; the identical call past the threshold still executes
// (middleware cannot un-run side effects) but its result is discarded —
// the typed ErrToolRepetition becomes the tool result the model sees on
// the next turn.
//
// Spins whose inputs vary only by timestamps/random values are caught by
// installing a normalizer (WithRepetitionNormalizer) that masks the variable
// parts before hashing; NormalizeCommonVariables is a ready-made normalizer
// for ISO-8601 timestamps, UUIDs, and long digit runs. Without a normalizer,
// matching is exact (hash-based).
//
// Streak state lives on the middleware instance guarded by a mutex because
// OnActing runs concurrently for parallel tool batches — MiddleContext is
// not synchronized and must not be touched from concurrent hooks. Streaks
// are keyed per (agent, reply) via the reply ID attached to ctx
// (audit.WithReplyID) so concurrent replies of one agent do not reset or
// contaminate each other (HARNESS review L-3).
type RepetitionBreakerMiddleware struct {
	BaseMiddleware
	threshold int
	hint      string
	allowlist map[string]bool

	// Error-streak dimension (upstream #1816): the SAME call failing
	// repeatedly is a distinct spin shape from identical successes.
	errThreshold int
	errHint      string
	errStreak    map[string]repetitionStreak

	// normalizer, when set, rewrites the call input before hashing so a spin
	// that varies only in timestamps/random values still matches. nil keeps
	// exact matching. Immutable after construction; invoked outside m.mu —
	// see WithRepetitionNormalizer for the concurrency contract.
	normalizer func(name, input string) string

	// Model-aware thresholds (RFC #315 A17): per-model overrides of the
	// success/error thresholds. The model name comes from the context
	// (WithRepetitionModelName) or, when the host populates it, from
	// ModelCallInput.ModelName observed in OnModelCall. Empty maps keep the
	// global thresholds for every model.
	modelThresholds    map[string]int
	modelErrThresholds map[string]int
	modelNames         map[string]string // per agent name + reply ID

	// Cross-reply pattern streak (RFC #315 A17): keyed by agent name only,
	// it survives reply boundaries and catches the same call repeating
	// across replies. crossThreshold <= 0 disables the dimension.
	crossThreshold int
	crossHint      string
	crossStreak    map[string]repetitionStreak

	mu     sync.Mutex
	streak map[string]repetitionStreak // per agent name + reply ID
}

type repetitionStreak struct {
	lastKey string
	count   int
}

const defaultRepetitionHint = "<system-reminder>You have repeated the exact same tool call several times without progress. Stop retrying it and try a different approach, or report that the task cannot be completed.</system-reminder>"

const defaultRepetitionErrorHint = "<system-reminder>The exact same tool call has failed repeatedly. Do not retry it unchanged: fix the arguments, use a different tool, or report that the task cannot be completed.</system-reminder>"

// RepetitionBreakerOption configures NewRepetitionBreaker.
type RepetitionBreakerOption func(*RepetitionBreakerMiddleware)

// WithRepetitionThreshold sets how many consecutive identical successful
// calls trigger the hint (default 3). The call after the hint is aborted.
func WithRepetitionThreshold(n int) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		if n > 0 {
			m.threshold = n
		}
	}
}

// WithRepetitionHint overrides the injected reminder text.
func WithRepetitionHint(hint string) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		if hint != "" {
			m.hint = hint
		}
	}
}

// WithRepetitionAllowlist exempts tools (by name) from repetition breaking —
// use for read-only/idempotent tools that legitimately repeat.
func WithRepetitionAllowlist(names ...string) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		for _, n := range names {
			m.allowlist[n] = true
		}
	}
}

// WithRepetitionErrorThreshold sets how many consecutive identical FAILING
// calls trigger the error hint (default 3); the call after that is aborted
// (upstream #1816).
func WithRepetitionErrorThreshold(n int) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		if n > 0 {
			m.errThreshold = n
		}
	}
}

// WithRepetitionErrorHint overrides the repeated-failure reminder text.
func WithRepetitionErrorHint(hint string) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		if hint != "" {
			m.errHint = hint
		}
	}
}

// WithRepetitionNormalizer installs a function that rewrites the call input
// before the repetition signature is hashed, so spins that vary only in
// timestamps, UUIDs, or random numbers are detected. The function receives the
// tool name and raw input and returns the normalized input. nil restores exact
// matching. NormalizeCommonVariables is a ready-made normalizer.
//
// Concurrency contract: fn runs outside the streak lock and may run
// concurrently for parallel tool calls and for different agents sharing the
// middleware, so it must be safe for concurrent use. Treat it as a pure
// function of (name, input): it must not call back into this middleware
// synchronously (re-entering OnActing would recurse), and a slow fn delays
// its own agent's acting hook.
func WithRepetitionNormalizer(fn func(name, input string) string) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) { m.normalizer = fn }
}

// NewRepetitionBreaker creates the middleware with defaults (threshold 3).
func NewRepetitionBreaker(opts ...RepetitionBreakerOption) *RepetitionBreakerMiddleware {
	m := &RepetitionBreakerMiddleware{
		BaseMiddleware:     BaseMiddleware{MiddlewareKey: "repetition-breaker"},
		threshold:          3,
		hint:               defaultRepetitionHint,
		errThreshold:       3,
		errHint:            defaultRepetitionErrorHint,
		allowlist:          map[string]bool{},
		streak:             map[string]repetitionStreak{},
		errStreak:          map[string]repetitionStreak{},
		modelThresholds:    map[string]int{},
		modelErrThresholds: map[string]int{},
		modelNames:         map[string]string{},
		crossHint:          defaultRepetitionCrossReplyHint,
		crossStreak:        map[string]repetitionStreak{},
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// streakMapLimit bounds the per-reply streak map on long-lived middleware
// instances: one entry per reply would otherwise accumulate unboundedly.
// Overflow drops all streaks at once — repetition detection is advisory,
// and the cap only trips after many thousands of replies on one instance.
const streakMapLimit = 8192

// OnReply resets the fallback (reply-ID-less) streak key. In agent-attached
// flows the reply ID is minted inside the reply loop — after this hook —
// so per-reply isolation there comes from the keyed streaks themselves
// (each reply gets a fresh key); the reset below covers standalone use
// where ctx carries no reply ID. The map stays bounded via streakMapLimit.
func (m *RepetitionBreakerMiddleware) OnReply(ctx context.Context, input ReplyInput, next ReplyHandler) <-chan event.Event {
	key := repetitionStreakKey(ctx, input.AgentName)
	m.mu.Lock()
	if len(m.streak) >= streakMapLimit {
		m.streak = map[string]repetitionStreak{}
		m.errStreak = map[string]repetitionStreak{}
		m.crossStreak = map[string]repetitionStreak{}
		m.modelNames = map[string]string{}
	}
	m.streak[key] = repetitionStreak{}
	m.errStreak[key] = repetitionStreak{}
	delete(m.modelNames, key)
	m.mu.Unlock()
	return next(ctx, input)
}

// OnActing tracks identical successful calls and breaks the loop.
func (m *RepetitionBreakerMiddleware) OnActing(ctx context.Context, input *ActingInput, next ActingHandler) (*tool.ToolResponse, error) {
	resp, err := next(ctx, input)

	if m.allowlist[input.ToolCall.Name] {
		return resp, err
	}

	callInput := input.ToolCall.Input
	if m.normalizer != nil {
		callInput = m.normalizer(input.ToolCall.Name, callInput)
	}
	key := repetitionKey(input.ToolCall.Name, callInput)

	m.mu.Lock()
	defer m.mu.Unlock()
	streakKey := repetitionStreakKey(ctx, input.AgentName)
	successThreshold, errThreshold := m.effectiveThresholds(ctx, streakKey)

	// Upstream #1816: a failed result (handler error OR error-state tool
	// response) feeds the error streak and resets the success streak — the
	// doc contract always said only successful calls count toward the spin
	// streak; error-state responses with a nil Go error used to slip in.
	failed := err != nil || (resp != nil && resp.State == message.ToolResultError)
	if failed {
		m.streak[streakKey] = repetitionStreak{}
		if m.crossThreshold > 0 {
			m.crossStreak[input.AgentName] = repetitionStreak{}
		}
		es := m.errStreak[streakKey]
		if es.lastKey == key {
			es.count++
		} else {
			es = repetitionStreak{lastKey: key, count: 1}
		}
		m.errStreak[streakKey] = es
		if es.count > errThreshold {
			return nil, agenterrors.ErrToolRepetition
		}
		return resp, err
	}

	m.errStreak[streakKey] = repetitionStreak{}
	st := m.streak[streakKey]
	if st.lastKey == key {
		st.count++
	} else {
		st = repetitionStreak{lastKey: key, count: 1}
	}
	m.streak[streakKey] = st

	var cross repetitionStreak
	if m.crossThreshold > 0 {
		cross = m.crossStreak[input.AgentName]
		if cross.lastKey == key {
			cross.count++
		} else {
			cross = repetitionStreak{lastKey: key, count: 1}
		}
		m.crossStreak[input.AgentName] = cross
	}

	if st.count > successThreshold {
		return nil, agenterrors.ErrToolRepetition
	}
	if m.crossThreshold > 0 && cross.count > m.crossThreshold {
		return nil, agenterrors.ErrToolRepetition
	}
	return resp, nil
}

// OnSystemPrompt injects the strategy-change hint once the streak reaches
// the threshold.
func (m *RepetitionBreakerMiddleware) OnSystemPrompt(ctx context.Context, agentName string, currentPrompt string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := repetitionStreakKey(ctx, agentName)
	successThreshold, errThreshold := m.effectiveThresholds(ctx, key)
	if st, ok := m.streak[key]; ok && st.count >= successThreshold {
		return currentPrompt + "\n\n" + m.hint
	}
	// Upstream #1816: the error-streak hint is an independent dimension.
	if es, ok := m.errStreak[key]; ok && es.count >= errThreshold {
		return currentPrompt + "\n\n" + m.errHint
	}
	if m.crossThreshold > 0 {
		if cross, ok := m.crossStreak[agentName]; ok && cross.count >= m.crossThreshold {
			return currentPrompt + "\n\n" + m.crossHint
		}
	}
	return currentPrompt
}

// repetitionStreakKey derives the per-reply streak key. The agent attaches
// the reply ID to ctx (audit.WithReplyID); without one (standalone use) the
// key falls back to the agent name.
func repetitionStreakKey(ctx context.Context, agentName string) string {
	if rid := audit.ReplyIDFromCtx(ctx); rid != "" {
		return agentName + "\x00" + rid
	}
	return agentName
}

func repetitionKey(name, input string) string {
	sum := sha256.Sum256([]byte(name + "\x00" + input))
	return hex.EncodeToString(sum[:16])
}

// Normalizer patterns for NormalizeCommonVariables.
var (
	isoTimestampRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`)
	uuidRe         = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	longDigitsRe   = regexp.MustCompile(`\d{6,}`)
)

// NormalizeCommonVariables masks ISO-8601 timestamps, UUIDs, and long digit
// runs (epoch millis, random IDs) in a tool-call input so a spin that varies
// only in those values hashes identically. It is a ready-made normalizer for
// WithRepetitionNormalizer; hosts with other variable shapes can supply their
// own. The tool name is returned unchanged in the signature (only the input is
// normalized).
//
// Masking is a heuristic and can over-mask meaningful values, not just noise:
// long digit runs may be significant IDs or constants, and a timestamp or UUID
// may be the very target of the call (the record to read, update, or delete).
// Prefer opting in per tool — the normalizer receives the tool name — only
// where those values are genuinely noise, especially for state-changing tools;
// hosts needing finer control should supply a custom normalizer.
//
// Detecting or breaking a repetition does not roll back already-executed
// effects: the tool call runs before the streak is checked, so a repetition
// result is not evidence of rollback.
func NormalizeCommonVariables(_, input string) string {
	s := isoTimestampRe.ReplaceAllString(input, "<ts>")
	s = uuidRe.ReplaceAllString(s, "<uuid>")
	s = longDigitsRe.ReplaceAllString(s, "<num>")
	return s
}
