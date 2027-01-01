// Package openturn coordinates single-request open-turn assistant-prefill
// length continuations between agent and OpenAI-compatible model adapters.
package openturn

import (
	"context"
	"errors"
	"net/http"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

type prefillContextKey struct{}

// WithPrefill returns a derived context requesting open-turn assistant-prefill
// wire flags for a single model call.
func WithPrefill(ctx context.Context) context.Context {
	return context.WithValue(ctx, prefillContextKey{}, true)
}

// IsPrefill reports whether ctx requests open-turn assistant-prefill wire flags.
func IsPrefill(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(prefillContextKey{}).(bool)
	return v
}

// IsHTTPPrefillRejection reports whether err wraps an HTTP 400 or 422 status
// error. Callers must exclude context-window overflow and content-policy errors
// before treating a rejection as unsupported open-turn prefill.
func IsHTTPPrefillRejection(err error) bool {
	var status *httpx.StatusError
	if !errors.As(err, &status) {
		return false
	}
	return status.StatusCode == http.StatusBadRequest || status.StatusCode == http.StatusUnprocessableEntity
}
