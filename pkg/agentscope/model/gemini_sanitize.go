package model

import (
	"encoding/json"
	"sort"
	"strings"
)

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
	// Look targets up in an unmodified copy: resolving definitions in place
	// would feed already-expanded subtrees back into later lookups (exponential
	// copies / OOM on recursive schemas) and make output map-order dependent.
	pristine, _ := copyGeminiSchemaValue(schema).(map[string]any)
	budget := geminiMaxInlineNodes
	resolveGeminiSchemaRefs(pristine, schema, 0, map[string]bool{}, &budget)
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
		"examples", "deprecated", "patternProperties", "$defs", "definitions",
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

// geminiMaxRefDepth bounds the number of nested $ref resolutions (not map
// levels), so cyclic references terminate.
const geminiMaxRefDepth = 32

// geminiMaxInlineNodes bounds the total number of schema nodes copied while
// inlining, so the budget limits the size of the emitted schema rather than
// just the number of $ref resolutions. Densely connected definitions can
// expand factorially many simple paths; once the budget is exhausted the
// remaining $ref is left for the sanitizer to strip, as unresolvable refs are.
const geminiMaxInlineNodes = 4096

// geminiPropertyMapKeywords are schema keywords whose immediate keys are
// arbitrary property names rather than schema keywords. A property may legitimately
// be named "$defs" or "definitions", so the keyword skip below must not apply
// to names inside these maps (review regression: a dictionary-style tool lost
// the referenced type for a property named "definitions").
var geminiPropertyMapKeywords = map[string]bool{
	"properties":        true,
	"patternProperties": true,
	"dependencies":      true,
	"dependentSchemas":  true,
}

// resolveGeminiSchemaRefs inlines local "#/..." $ref pointers (e.g. into
// $defs/definitions) before sanitizing, so referenced subschemas survive
// Gemini's unsupported-keyword stripping (upstream Python #3898, board #239
// item 6). root is an unmodified copy used only for lookups; node is the tree
// being rewritten. Merged subtrees are deep-copied, a path-scoped visited set
// skips re-entering a pointer already being resolved, and $defs/definitions are
// not walked as schema keywords (they are stripped afterwards, so expanding
// them is discarded work). Traversal and merges are sorted so output is
// map-order independent.
func resolveGeminiSchemaRefs(root, node map[string]any, refDepth int, visiting map[string]bool, budget *int) {
	resolveGeminiSchemaRefsIn(root, node, refDepth, visiting, budget, false)
}

// resolveGeminiSchemaRefsIn walks a schema node, or a property-name map when
// propertyMap is true. The $ref inline and the $defs/definitions keyword skip
// apply only to schema nodes, never to property names.
func resolveGeminiSchemaRefsIn(root, node map[string]any, refDepth int, visiting map[string]bool, budget *int, propertyMap bool) {
	if !propertyMap {
		if ref, ok := node["$ref"].(string); ok && !visiting[ref] && refDepth < geminiMaxRefDepth && *budget > 0 {
			if target := lookupGeminiSchemaPointer(root, ref); target != nil {
				if cost := countGeminiSchemaNodes(target); cost <= *budget {
					*budget -= cost
					visiting[ref] = true
					delete(node, "$ref")
					for _, k := range sortedGeminiKeys(target) {
						if _, exists := node[k]; !exists {
							node[k] = copyGeminiSchemaValue(target[k])
						}
					}
					resolveGeminiSchemaRefsIn(root, node, refDepth+1, visiting, budget, false)
					delete(visiting, ref)
					return
				}
			}
		}
	}
	for _, k := range sortedGeminiKeys(node) {
		if !propertyMap && (k == "$defs" || k == "definitions") {
			continue
		}
		childPropertyMap := !propertyMap && geminiPropertyMapKeywords[k]
		switch child := node[k].(type) {
		case map[string]any:
			resolveGeminiSchemaRefsIn(root, child, refDepth, visiting, budget, childPropertyMap)
		case []any:
			for _, item := range child {
				if m, ok := item.(map[string]any); ok {
					resolveGeminiSchemaRefsIn(root, m, refDepth, visiting, budget, false)
				}
			}
		}
	}
}

// countGeminiSchemaNodes counts the value nodes (maps, arrays and scalars) in a
// schema subtree, approximating the size of the JSON it emits.
func countGeminiSchemaNodes(v any) int {
	switch t := v.(type) {
	case map[string]any:
		n := 1
		for _, val := range t {
			n += countGeminiSchemaNodes(val)
		}
		return n
	case []any:
		n := 1
		for _, val := range t {
			n += countGeminiSchemaNodes(val)
		}
		return n
	default:
		return 1
	}
}

func sortedGeminiKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// copyGeminiSchemaValue deep-copies maps/slices so inlining never aliases the
// shared $defs subtrees into the referencing node.
func copyGeminiSchemaValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = copyGeminiSchemaValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = copyGeminiSchemaValue(val)
		}
		return out
	default:
		return v
	}
}

// lookupGeminiSchemaPointer resolves a local JSON pointer against root.
func lookupGeminiSchemaPointer(root map[string]any, ref string) map[string]any {
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	cur := any(root)
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		part = strings.ReplaceAll(part, "~1", "/")
		part = strings.ReplaceAll(part, "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[part]
		if !ok {
			return nil
		}
	}
	m, _ := cur.(map[string]any)
	return m
}
