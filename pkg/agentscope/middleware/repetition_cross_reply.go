package middleware

const defaultRepetitionCrossReplyHint = "<system-reminder>The exact same tool call keeps repeating across replies without progress. Stop retrying it: change strategy, or report that the task cannot be completed.</system-reminder>"

// WithRepetitionCrossReplyThreshold enables cross-reply pattern detection
// (RFC #315 A17): a streak of consecutive identical successful calls keyed
// by agent name only, so it survives reply boundaries. At the threshold a
// strategy-change hint is injected (WithRepetitionCrossReplyHint); the
// identical call past it aborts with ErrToolRepetition, mirroring the
// within-reply semantics. n <= 0 keeps the dimension disabled (default).
//
// Only successful calls count; a failed call or a different call resets
// the streak, and allowlisted tools are exempt. OnReply does not reset it.
// The streak map is bounded by the same overflow reset as the per-reply
// maps. Concurrent replies of one agent interleave on this shared streak;
// like the within-reply breaker it is advisory cost protection, and the
// per-reply streaks remain isolated.
func WithRepetitionCrossReplyThreshold(n int) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		if n > 0 {
			m.crossThreshold = n
		}
	}
}

// WithRepetitionCrossReplyHint overrides the cross-reply reminder text.
func WithRepetitionCrossReplyHint(hint string) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		if hint != "" {
			m.crossHint = hint
		}
	}
}
