package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// WorkingFact is one salient piece of information retained across
// compaction: a stable Key identifying the fact (later extractions with the
// same key replace the value) and a bounded Value.
type WorkingFact struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// FactExtractor extracts salient facts from messages about to be discarded
// by compaction. It is the injectable seam of working memory: hosts wire a
// heuristic or a model-backed extractor, tests a mock. It runs synchronously
// on the compaction path, must honor ctx, and must not mutate the messages
// (it receives a copy of the slice). Returning an error only logs: extraction
// is best-effort and never blocks or fails a compaction.
type FactExtractor func(ctx context.Context, msgs []*message.Msg) ([]WorkingFact, error)

// WorkingMemoryConfig bounds the retained facts. The zero value (with an
// Extractor) selects the defaults: 32 facts of at most 256 runes each.
type WorkingMemoryConfig struct {
	// Extractor is required; WithWorkingMemory panics without it.
	Extractor FactExtractor
	// MaxFacts bounds the retained fact count, clamped to [1, 256]. When
	// full, the least recently confirmed fact is evicted; re-extracting a
	// key refreshes its position.
	MaxFacts int
	// MaxValueRunes bounds each fact value, clamped to [16, 4096]; longer
	// values are cut. Keys are trimmed and cut at 128 runes.
	MaxValueRunes int
}

const (
	defaultMaxWorkingFacts = 32
	defaultMaxFactRunes    = 256
	maxWorkingFactsCap     = 256
	maxFactValueRunesCap   = 4096
	maxFactKeyRunes        = 128
)

func (c WorkingMemoryConfig) withDefaults() WorkingMemoryConfig {
	if c.MaxFacts <= 0 {
		c.MaxFacts = defaultMaxWorkingFacts
	}
	if c.MaxFacts > maxWorkingFactsCap {
		c.MaxFacts = maxWorkingFactsCap
	}
	if c.MaxValueRunes <= 0 {
		c.MaxValueRunes = defaultMaxFactRunes
	}
	if c.MaxValueRunes > maxFactValueRunesCap {
		c.MaxValueRunes = maxFactValueRunesCap
	}
	return c
}

// WithWorkingMemory (EXPERIMENTAL) retains salient facts across compaction:
// before a compaction discards messages — synchronous summary, truncation
// fallback, applied background summary or strict compaction — the extractor
// sees the discarded messages, and the facts it returns live in the
// checkpointed agent state, outside Context, so they survive the compaction
// and crash-resume. They are injected into the model input after the summary
// on every call (the plan follows them) and counted in the compression split
// accounting. Retention is bounded (MaxFacts, MaxValueRunes) and deduplicated
// by key; extraction failures never block compaction. In-place tool-result
// truncation (overflow recovery) discards no messages and does not extract.
//
// The extractor is the host's choice: no model call is made by this option
// itself. Panics on a nil Extractor: programmer error, mirroring
// NewUpdatePlanTool.
func WithWorkingMemory(cfg WorkingMemoryConfig) AgentOption {
	if cfg.Extractor == nil {
		panic("agent: WithWorkingMemory requires a non-nil Extractor")
	}
	normalized := cfg.withDefaults()
	return func(a *UnifiedAgent) { a.workingMemory = &normalized }
}

// WorkingFacts returns a snapshot of the retained facts, oldest first.
func (a *UnifiedAgent) WorkingFacts() []WorkingFact {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.state.WorkingFacts)
}

// extractWorkingFacts runs the configured extractor over messages a
// compaction is discarding and merges the result. It is called after the
// compaction committed (the discarded slice still references the messages),
// outside the state lock, so a slow extractor delays only the reply, never
// the state transition, and a failing one only logs.
func (a *UnifiedAgent) extractWorkingFacts(ctx context.Context, discarded []*message.Msg) {
	if a.workingMemory == nil || len(discarded) == 0 {
		return
	}
	if ctx.Err() != nil {
		return
	}
	facts, err := a.workingMemory.Extractor(ctx, copyMsgs(discarded))
	if err != nil {
		logrus.WithError(err).WithField("agent", a.name).
			Warn("working memory extraction failed; compaction stands without new facts")
		return
	}
	a.mergeWorkingFacts(facts)
}

// mergeWorkingFacts normalizes, deduplicates and bounds facts into the state.
// An existing key is replaced and moved to the newest position; overflow
// evicts the least recently confirmed facts.
func (a *UnifiedAgent) mergeWorkingFacts(facts []WorkingFact) {
	if a.workingMemory == nil || len(facts) == 0 {
		return
	}
	cfg := a.workingMemory
	a.mu.Lock()
	defer a.mu.Unlock()
	a.invalidateRetentionLocked()
	merged := a.state.WorkingFacts
	for _, fact := range facts {
		key := strings.TrimSpace(fact.Key)
		value := strings.TrimSpace(fact.Value)
		if key == "" || value == "" {
			continue
		}
		if runes := []rune(key); len(runes) > maxFactKeyRunes {
			key = string(runes[:maxFactKeyRunes])
		}
		if runes := []rune(value); len(runes) > cfg.MaxValueRunes {
			value = string(runes[:cfg.MaxValueRunes])
		}
		if idx := slices.IndexFunc(merged, func(existing WorkingFact) bool { return existing.Key == key }); idx >= 0 {
			merged = slices.Delete(merged, idx, idx+1)
		}
		merged = append(merged, WorkingFact{Key: key, Value: value})
		if len(merged) > cfg.MaxFacts {
			merged = slices.Clone(merged[len(merged)-cfg.MaxFacts:])
		}
	}
	a.state.WorkingFacts = merged
}

// workingFactsMsg builds the user message that carries the retained facts
// into the model input (and into the compression split accounting).
func workingFactsMsg(agentName string, facts []WorkingFact) *message.Msg {
	var sb strings.Builder
	sb.WriteString("[Working memory]:\n")
	for _, fact := range facts {
		fmt.Fprintf(&sb, "- %s: %s\n", fact.Key, fact.Value)
	}
	return message.UserMsg(agentName, strings.TrimRight(sb.String(), "\n"))
}
