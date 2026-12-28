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

// PR #322 review: the error-streak dimension hashes the NORMALIZED input too —
// the same call failing with a fresh timestamp each time is still one spin.
func TestRepetitionErrorStreakNormalizedVariables(t *testing.T) {
	m := NewRepetitionBreaker(
		WithRepetitionNormalizer(NormalizeCommonVariables),
		WithRepetitionErrorThreshold(2),
	)
	ctx, _ := actingCtx(t)
	for i := 0; i < 2; i++ {
		input := fmt.Sprintf(`{"q":"x","ts":"2026-12-25T10:00:%02dZ"}`, i)
		_, err := runActing(m, ctx, "fetch", input, true)
		if err == nil || errors.Is(err, agenterrors.ErrToolRepetition) {
			t.Fatalf("failure %d should pass through unchanged, got %v", i+1, err)
		}
	}
	prompt := m.OnSystemPrompt(ctx, "agent", "base")
	if !strings.Contains(prompt, "failed repeatedly") {
		t.Fatalf("error hint not injected for normalized failing spin: %q", prompt)
	}
	_, err := runActing(m, ctx, "fetch", `{"q":"x","ts":"2026-12-25T10:00:59Z"}`, true)
	if !errors.Is(err, agenterrors.ErrToolRepetition) {
		t.Fatalf("normalized failing spin should trip, got %v", err)
	}
}

// Control: without a normalizer the same varying-timestamp failures are
// distinct calls and must not trip the error streak.
func TestRepetitionErrorStreakWithoutNormalizerNotDetected(t *testing.T) {
	m := NewRepetitionBreaker(WithRepetitionErrorThreshold(2))
	ctx, _ := actingCtx(t)
	for i := 0; i < 6; i++ {
		input := fmt.Sprintf(`{"q":"x","ts":"2026-12-25T10:00:%02dZ"}`, i)
		if _, err := runActing(m, ctx, "fetch", input, true); errors.Is(err, agenterrors.ErrToolRepetition) {
			t.Fatalf("without normalizer varying timestamps must not trip: call %d", i+1)
		}
	}
}

// Exact masking behavior of the three documented patterns, including the
// boundaries: 5-digit runs and date-only strings stay, 6+ digits are masked.
func TestNormalizeCommonVariablesPatterns(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"iso_utc", `{"ts":"2026-12-25T10:00:00Z"}`, `{"ts":"<ts>"}`},
		{"iso_fractional_offset", `{"ts":"2026-12-25T10:00:00.123+08:00"}`, `{"ts":"<ts>"}`},
		{"iso_space_separator", `{"ts":"2026-12-25 10:00:00"}`, `{"ts":"<ts>"}`},
		{"iso_offset_no_colon", `{"ts":"2026-12-25T10:00:00+0800"}`, `{"ts":"<ts>"}`},
		{"iso_no_seconds_kept", `{"ts":"2026-12-25T10:00Z"}`, `{"ts":"2026-12-25T10:00Z"}`},
		{"uuid_lower", `{"id":"550e8400-e29b-41d4-a716-446655440000"}`, `{"id":"<uuid>"}`},
		{"uuid_upper", `{"id":"550E8400-E29B-41D4-A716-446655440000"}`, `{"id":"<uuid>"}`},
		{"epoch_millis", `{"n":1766656800000}`, `{"n":<num>}`},
		{"six_digits", `{"n":123456}`, `{"n":<num>}`},
		{"five_digits_kept", `{"n":12345}`, `{"n":12345}`},
		{"date_only_kept", `{"d":"2026-12-25"}`, `{"d":"2026-12-25"}`},
		{"short_digits_in_text_kept", `{"q":"order 42 shipped"}`, `{"q":"order 42 shipped"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeCommonVariables("tool", tc.in); got != tc.want {
				t.Fatalf("NormalizeCommonVariables(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
