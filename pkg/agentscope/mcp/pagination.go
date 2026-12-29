package mcp

import (
	"context"
	"encoding/json"
	"fmt"
)

// maxListPages bounds cursor pagination for the list methods so a server that
// keeps returning a nextCursor (bug or cursor loop) cannot spin the client
// forever. Exceeding it is an explicit error, not a silent truncation.
const maxListPages = 100

// listAllPages follows nextCursor across list calls (tools/list,
// resources/list, prompts/list) and concatenates the items in page order.
// parse decodes one page into its items and next cursor. The first request
// carries no params; later requests carry {"cursor": next}. A server that
// repeats the same cursor or exceeds maxListPages fails explicitly instead of
// looping or truncating silently.
func listAllPages[T any](ctx context.Context, call func(context.Context, string, any) (json.RawMessage, error), method string, parse func(json.RawMessage) ([]T, string, error)) ([]T, error) {
	var all []T
	cursor := ""
	for page := 0; page < maxListPages; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := call(ctx, method, params)
		if err != nil {
			return nil, err
		}
		items, next, err := parse(raw)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if next == "" {
			return all, nil
		}
		if next == cursor {
			return nil, fmt.Errorf("mcp: %s pagination cursor repeated: %q", method, next)
		}
		cursor = next
	}
	return nil, fmt.Errorf("mcp: %s pagination exceeded %d pages", method, maxListPages)
}
