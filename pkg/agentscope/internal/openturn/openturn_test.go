package openturn

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
)

func TestPrefillContext(t *testing.T) {
	if IsPrefill(nil) {
		t.Fatal("nil context should not request prefill")
	}
	base := context.Background()
	if IsPrefill(base) {
		t.Fatal("background context should not request prefill")
	}
	prefillCtx := WithPrefill(base)
	if !IsPrefill(prefillCtx) {
		t.Fatal("prefill context should report true")
	}
	if IsPrefill(base) {
		t.Fatal("parent context was mutated")
	}
	derived, cancel := context.WithCancel(prefillCtx)
	defer cancel()
	if !IsPrefill(derived) {
		t.Fatal("derived context should preserve prefill marker")
	}
}

func TestIsHTTPPrefillRejection(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("boom"), false},
		{"http 400", &httpx.StatusError{StatusCode: http.StatusBadRequest, Body: []byte("bad request")}, true},
		{"wrapped http 400", fmt.Errorf("openai: %w", &httpx.StatusError{StatusCode: http.StatusBadRequest}), true},
		{"http 422", &httpx.StatusError{StatusCode: http.StatusUnprocessableEntity, Body: []byte("unprocessable")}, true},
		{"wrapped http 422", fmt.Errorf("openai: %w", &httpx.StatusError{StatusCode: http.StatusUnprocessableEntity}), true},
		{"http 401", &httpx.StatusError{StatusCode: http.StatusUnauthorized}, false},
		{"http 404", &httpx.StatusError{StatusCode: http.StatusNotFound}, false},
		{"http 413", &httpx.StatusError{StatusCode: http.StatusRequestEntityTooLarge}, false},
		{"http 429", &httpx.StatusError{StatusCode: http.StatusTooManyRequests}, false},
		{"http 500", &httpx.StatusError{StatusCode: http.StatusInternalServerError}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsHTTPPrefillRejection(tc.err); got != tc.want {
				t.Fatalf("IsHTTPPrefillRejection(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
