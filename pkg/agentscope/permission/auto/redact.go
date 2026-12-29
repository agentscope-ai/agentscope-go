package auto

import (
	"sort"
	"strings"
)

// sensitiveKeyMarkers are case-insensitive substrings that mark an argument
// key as secret-bearing. Matching is deliberately broad ("token" also covers
// "max_tokens"): over-redaction costs the classifier context, under-redaction
// leaks a secret.
var sensitiveKeyMarkers = []string{
	"password", "passwd", "secret", "token", "api_key", "apikey",
	"authorization", "credential", "private_key", "cookie", "session",
}

const (
	redactedMarker  = "[REDACTED]"
	truncatedMarker = "[truncated]"
	// maxRedactDepth bounds nested-map recursion; deeper content is replaced
	// by the truncation marker so the classifier treats it as unknown.
	maxRedactDepth = 8
	// maxRedactArrayLen bounds array elements kept; a cut array ends with
	// the truncation marker.
	maxRedactArrayLen = 64
)

func sensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	for _, marker := range sensitiveKeyMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// redact builds the disclosure projection of a tool input. The default walk
// masks secret-bearing keys, cuts long strings and arrays with an explicit
// marker, and bounds nesting. It assumes JSON-shaped input (maps, arrays,
// strings, numbers, booleans, nil) as produced by tool-call parsing; unknown
// value types pass through to the JSON marshaler, whose failure keeps the
// human path. A custom Policy.Redact replaces the walk entirely.
func (a *Advisor) redact(input map[string]any) map[string]any {
	if a.policy.Redact != nil {
		return a.policy.Redact(input)
	}
	return redactMap(input, a.policy.MaxStringRunes, 0)
}

func redactMap(input map[string]any, maxRunes, depth int) map[string]any {
	out := make(map[string]any, len(input))
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if sensitiveKey(key) {
			out[key] = redactedMarker
			continue
		}
		out[key] = redactValue(input[key], maxRunes, depth+1)
	}
	return out
}

func redactValue(value any, maxRunes, depth int) any {
	if depth > maxRedactDepth {
		return truncatedMarker
	}
	switch v := value.(type) {
	case string:
		if runes := []rune(v); len(runes) > maxRunes {
			return string(runes[:maxRunes]) + "…[truncated]"
		}
		return v
	case map[string]any:
		return redactMap(v, maxRunes, depth)
	case []any:
		kept := v
		if len(kept) > maxRedactArrayLen {
			kept = kept[:maxRedactArrayLen]
		}
		out := make([]any, 0, len(kept)+1)
		for _, item := range kept {
			out = append(out, redactValue(item, maxRunes, depth+1))
		}
		if len(v) > len(kept) {
			out = append(out, truncatedMarker)
		}
		return out
	default:
		return value
	}
}
