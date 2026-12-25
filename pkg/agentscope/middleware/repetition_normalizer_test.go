package middleware

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
)

func TestRepetitionNormalizer_DetectsVariableSpin(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionNormalizer(NormalizeCommonVariables))
	ctx, _ := actingCtx(t)
	for i := 0; i < 3; i++ {
		input := fmt.Sprintf(`{"q":"x","ts":"2026-12-25T10:00:%02dZ"}`, i)
		if _, err := runActing(m, ctx, "search", input, false); err != nil {
			t.Fatalf("call %d should pass, got %v", i+1, err)
		}
	}
	_, err := runActing(m, ctx, "search", `{"q":"x","ts":"2026-12-25T10:00:59Z"}`, false)
	if !errors.Is(err, agenterrors.ErrToolRepetition) {
		t.Fatalf("variable-timestamp spin should trip with normalizer, got %v", err)
	}
}

func TestRepetitionNoNormalizer_VaryingTimestampNotDetected(t *testing.T) {
	m := NewRepetitionBreaker()
	ctx, _ := actingCtx(t)
	for i := 0; i < 6; i++ {
		input := fmt.Sprintf(`{"q":"x","ts":"2026-12-25T10:00:%02dZ"}`, i)
		if _, err := runActing(m, ctx, "search", input, false); err != nil {
			t.Fatalf("without normalizer varying timestamps must not trip: %v", err)
		}
	}
}

func TestNormalizeCommonVariables(t *testing.T) {
	in := `{"ts":"2026-12-25T10:00:00Z","id":"550e8400-e29b-41d4-a716-446655440000","n":1234567890}`
	got := NormalizeCommonVariables("tool", in)
	if strings.Contains(got, "2026-12-25") || strings.Contains(got, "550e8400") || strings.Contains(got, "1234567890") {
		t.Fatalf("variables not masked: %s", got)
	}
	if !strings.Contains(got, "<ts>") || !strings.Contains(got, "<uuid>") || !strings.Contains(got, "<num>") {
		t.Fatalf("expected placeholders: %s", got)
	}
	a := NormalizeCommonVariables("t", `{"ts":"2026-12-25T10:00:00Z","q":"x"}`)
	b := NormalizeCommonVariables("t", `{"ts":"2026-12-25T11:30:00Z","q":"x"}`)
	if a != b {
		t.Fatalf("variable-only differences should normalize identically: %q vs %q", a, b)
	}
}
