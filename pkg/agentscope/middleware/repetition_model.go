package middleware

import (
	"context"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// WithRepetitionModelThresholds overrides the success-spin threshold per
// model name (RFC #315 A17). Models without an entry keep the global
// WithRepetitionThreshold default. Entries <= 0 are ignored. The map is
// copied; later calls merge into the existing overrides.
//
// The model name is resolved per call: a name attached to the context with
// WithRepetitionModelName wins; otherwise the middleware uses the last
// ModelCallInput.ModelName observed in OnModelCall for the same (agent,
// reply). The main ReAct loop currently leaves ModelName empty, so hosts
// that want model-aware thresholds there should attach the name to the
// reply context with WithRepetitionModelName. Without any name the global
// thresholds apply, keeping the default behavior unchanged.
func WithRepetitionModelThresholds(thresholds map[string]int) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		for name, threshold := range thresholds {
			if threshold > 0 {
				m.modelThresholds[name] = threshold
			}
		}
	}
}

// WithRepetitionModelErrorThresholds overrides the error-streak threshold
// per model name, mirroring WithRepetitionModelThresholds for the failing-
// call dimension. Entries <= 0 are ignored; the map is copied.
func WithRepetitionModelErrorThresholds(thresholds map[string]int) RepetitionBreakerOption {
	return func(m *RepetitionBreakerMiddleware) {
		for name, threshold := range thresholds {
			if threshold > 0 {
				m.modelErrThresholds[name] = threshold
			}
		}
	}
}

type repetitionModelKey struct{}

// WithRepetitionModelName attaches the acting model's name to ctx so the
// repetition breaker can resolve model-specific thresholds. Hosts set it
// on the reply context (e.g. before calling the agent). An empty name
// leaves ctx unchanged.
func WithRepetitionModelName(ctx context.Context, modelName string) context.Context {
	if modelName == "" {
		return ctx
	}
	return context.WithValue(ctx, repetitionModelKey{}, modelName)
}

// RepetitionModelNameFromCtx extracts the model name attached by
// WithRepetitionModelName, or "".
func RepetitionModelNameFromCtx(ctx context.Context) string {
	name, _ := ctx.Value(repetitionModelKey{}).(string)
	return name
}

// OnModelCall passively records ModelCallInput.ModelName per (agent, reply)
// so model-aware thresholds work without host wiring when the name is
// populated. It is a pure pass-through: the input and result are unchanged.
// Recording only happens when model overrides are configured.
func (m *RepetitionBreakerMiddleware) OnModelCall(ctx context.Context, input *ModelCallInput, next ModelCallHandler) (*model.ChatResponse, error) {
	if (len(m.modelThresholds) > 0 || len(m.modelErrThresholds) > 0) && input.ModelName != "" {
		key := repetitionStreakKey(ctx, input.AgentName)
		m.mu.Lock()
		if len(m.modelNames) >= streakMapLimit {
			m.modelNames = map[string]string{}
		}
		m.modelNames[key] = input.ModelName
		m.mu.Unlock()
	}
	return next(ctx, input)
}

// effectiveThresholds resolves the success/error thresholds for a streak
// key. Callers hold m.mu. Context model name wins over the observed one.
func (m *RepetitionBreakerMiddleware) effectiveThresholds(ctx context.Context, streakKey string) (int, int) {
	successThreshold, errThreshold := m.threshold, m.errThreshold
	if len(m.modelThresholds) == 0 && len(m.modelErrThresholds) == 0 {
		return successThreshold, errThreshold
	}
	name := RepetitionModelNameFromCtx(ctx)
	if name == "" {
		name = m.modelNames[streakKey]
	}
	if name != "" {
		if threshold, ok := m.modelThresholds[name]; ok {
			successThreshold = threshold
		}
		if threshold, ok := m.modelErrThresholds[name]; ok {
			errThreshold = threshold
		}
	}
	return successThreshold, errThreshold
}
