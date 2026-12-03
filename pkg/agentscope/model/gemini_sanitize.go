package model

import "encoding/json"

// SanitizeSchemaForGemini prepares a copy of a JSON schema for Gemini's
// function declaration parameters. It removes unsupported keywords and
// approximates constructs such as positional tuple items and exclusive unions.
func SanitizeSchemaForGemini(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return raw
	}
	sanitizeGeminiSchemaMap(schema)
	out, err := json.Marshal(schema)
	if err != nil {
		return raw
	}
	return out
}

func sanitizeGeminiSchemaMap(s map[string]any) {
	// Convert const to enum (Gemini does not support const)
	if c, ok := s["const"]; ok {
		delete(s, "const")
		if _, hasEnum := s["enum"]; !hasEnum {
			s["enum"] = []any{c}
		}
	}

	// Remove unsupported keys at schema nodes, preserving property names.
	for _, key := range []string{
		"$ref", "$schema", "additionalProperties", "discriminator",
		"exclusiveMinimum", "exclusiveMaximum", "multipleOf", "uniqueItems",
		"examples", "deprecated", "patternProperties",
	} {
		delete(s, key)
	}

	// Rewrite null-only schemas to {"type":"object"} and simplify nullable
	// type arrays (upstream #2437): ["string","null"] -> "string"; multiple
	// non-null types -> anyOf of single-type schemas; ["null"] -> "object".
	// A multi-type array alongside an existing anyOf is left untouched so
	// Gemini rejects it loudly instead of us silently dropping the
	// conjunctive constraint (Python raises ValueError in this case).
	switch t := s["type"].(type) {
	case string:
		if t == "null" {
			s["type"] = "object"
		}
	case []any:
		var nonNull []string
		allStrings := true
		for _, item := range t {
			str, ok := item.(string)
			if !ok {
				allStrings = false
				break
			}
			if str != "null" {
				nonNull = append(nonNull, str)
			}
		}
		if allStrings {
			switch {
			case len(nonNull) == 1:
				s["type"] = nonNull[0]
			case len(nonNull) > 1:
				if _, hasAnyOf := s["anyOf"]; !hasAnyOf {
					anyOf := make([]any, 0, len(nonNull))
					for _, tn := range nonNull {
						anyOf = append(anyOf, map[string]any{"type": tn})
					}
					delete(s, "type")
					s["anyOf"] = anyOf
				}
			default:
				s["type"] = "object"
			}
		}
	}

	// A sibling anyOf is a separate constraint. Leave the collision visible
	// to Gemini, as with a multi-type array and an existing anyOf.
	oneOf, hasOneOf := s["oneOf"].([]any)
	_, hasAnyOf := s["anyOf"]
	unionCollision := hasOneOf && hasAnyOf
	// The oneOf rewrite covers object-shaped Schema alternatives.
	for _, branch := range oneOf {
		if _, ok := branch.(map[string]any); !ok {
			oneOf = nil
			break
		}
	}
	convertedOneOf := len(oneOf) > 0 && !unionCollision
	if convertedOneOf {
		s["anyOf"] = oneOf
		delete(s, "oneOf")
	}

	// Simplify anyOf with null entries.
	if anyOf, ok := s["anyOf"].([]any); ok && !unionCollision {
		var filtered []any
		for _, item := range anyOf {
			if m, ok := item.(map[string]any); ok {
				if isNullSchemaNode(m) {
					continue
				}
				sanitizeGeminiSchemaMap(m)
				filtered = append(filtered, m)
			}
		}
		// Inlining a converted oneOf could overwrite sibling constraints.
		if len(filtered) == 1 && !convertedOneOf {
			if m, ok := filtered[0].(map[string]any); ok {
				// Remove the wrapper before copying a branch with its own anyOf.
				delete(s, "anyOf")
				for k, v := range m {
					s[k] = v
				}
			}
		} else if len(filtered) > 0 {
			s["anyOf"] = filtered
		} else {
			delete(s, "anyOf")
		}
	}

	// Recurse into properties
	if props, ok := s["properties"].(map[string]any); ok {
		for _, v := range props {
			if m, ok := v.(map[string]any); ok {
				sanitizeGeminiSchemaMap(m)
			}
		}
	}

	sanitizeGeminiTupleItems(s)
	if items, ok := s["items"].(map[string]any); ok {
		sanitizeGeminiSchemaMap(items)
	}

	// Recurse into composition branches that were not handled above.
	for _, key := range []string{"allOf", "oneOf", "anyOf"} {
		if key == "anyOf" && !unionCollision {
			continue
		}
		if arr, ok := s[key].([]any); ok {
			for _, item := range arr {
				if m, ok := item.(map[string]any); ok {
					sanitizeGeminiSchemaMap(m)
				}
			}
		}
	}
}

// sanitizeGeminiTupleItems approximates position-specific schemas with a
// single item schema that allows the values from any permitted position.
func sanitizeGeminiTupleItems(s map[string]any) {
	prefixItems, ok := s["prefixItems"].([]any)
	if !ok || len(prefixItems) == 0 {
		return
	}
	delete(s, "prefixItems")

	tail := s["items"]
	maxItems, hasMax := s["maxItems"].(float64)
	prefixLength := float64(len(prefixItems))
	if tail == false && (!hasMax || maxItems > prefixLength) {
		maxItems, hasMax = prefixLength, true
		s["maxItems"] = maxItems
	}
	var candidates []any
	allowsAnyItem := false
	for index, prefix := range prefixItems {
		position := float64(index)
		if hasMax && position >= maxItems {
			break
		}
		if prefix == false {
			// No array can extend as far as an impossible position.
			maxItems, hasMax = position, true
			s["maxItems"] = maxItems
			break
		}
		if prefix == true {
			allowsAnyItem = true
		} else {
			candidates = append(candidates, prefix)
		}
	}
	if !hasMax || maxItems > prefixLength {
		if tailSchema, ok := tail.(map[string]any); ok && len(tailSchema) > 0 {
			candidates = append(candidates, tailSchema)
		} else {
			allowsAnyItem = true
		}
	}

	switch {
	case allowsAnyItem || len(candidates) == 0:
		s["items"] = map[string]any{}
	case len(candidates) == 1:
		s["items"] = candidates[0]
	default:
		s["items"] = map[string]any{"anyOf": candidates}
	}
}

// isNullSchemaNode reports whether a schema node represents only JSON null,
// covering both {"type":"null"} and {"type":["null"]} (upstream #2437).
func isNullSchemaNode(m map[string]any) bool {
	switch v := m["type"].(type) {
	case string:
		return v == "null"
	case []any:
		return len(v) == 1 && v[0] == "null"
	}
	return false
}
