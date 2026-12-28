package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestStdioClient_RootsStatic: a client configured with static Roots answers a
// server-initiated roots/list, echoing the string request ID verbatim.
func TestStdioClient_RootsStatic(t *testing.T) {
	client := newGapfillClient(t, func(cfg *StdioConfig) {
		cfg.Roots = []Root{{URI: "file:///ws", Name: "ws"}}
	})
	text := gapfillCallText(t, client, "roots")
	for _, want := range []string{`id:"srv-roots"`, "roots:file:///ws"} {
		if !strings.Contains(text, want) {
			t.Errorf("roots result %q missing %q", text, want)
		}
	}
}

// TestStdioClient_RootsHandler: a dynamic RootsHandler supplies the roots.
func TestStdioClient_RootsHandler(t *testing.T) {
	var gotCtx bool
	client := newGapfillClient(t, func(cfg *StdioConfig) {
		cfg.RootsHandler = func(ctx context.Context) ([]Root, error) {
			gotCtx = ctx != nil
			return []Root{{URI: "file:///dynamic", Name: "dyn"}}, nil
		}
	})
	text := gapfillCallText(t, client, "roots")
	if !strings.Contains(text, "roots:file:///dynamic") {
		t.Errorf("roots result %q missing dynamic root", text)
	}
	if !gotCtx {
		t.Error("RootsHandler was invoked without a context")
	}
}

// TestStdioClient_RootsHandlerPrecedence: RootsHandler wins over static Roots.
func TestStdioClient_RootsHandlerPrecedence(t *testing.T) {
	client := newGapfillClient(t, func(cfg *StdioConfig) {
		cfg.Roots = []Root{{URI: "file:///static"}}
		cfg.RootsHandler = func(_ context.Context) ([]Root, error) {
			return []Root{{URI: "file:///dynamic"}}, nil
		}
	})
	text := gapfillCallText(t, client, "roots")
	if !strings.Contains(text, "file:///dynamic") {
		t.Errorf("handler must take precedence, got %q", text)
	}
	if strings.Contains(text, "file:///static") {
		t.Errorf("static roots must not be used when a handler is set, got %q", text)
	}
}

// TestStdioClient_RootsHandlerError: a handler error becomes a JSON-RPC
// internal error rather than hanging the in-flight call.
func TestStdioClient_RootsHandlerError(t *testing.T) {
	client := newGapfillClient(t, func(cfg *StdioConfig) {
		cfg.RootsHandler = func(_ context.Context) ([]Root, error) {
			return nil, errors.New("workspace unavailable")
		}
	})
	text := gapfillCallText(t, client, "roots")
	if !strings.Contains(text, "error:-32603") {
		t.Errorf("roots result %q missing -32603", text)
	}
}

// TestStdioClient_RootsNotConfigured: without roots capability, a roots/list
// request fails fast with -32601.
func TestStdioClient_RootsNotConfigured(t *testing.T) {
	client := newGapfillClient(t, nil)
	text := gapfillCallText(t, client, "roots")
	if !strings.Contains(text, "error:-32601") {
		t.Errorf("roots result %q missing -32601", text)
	}
}

// TestStdioClient_RootsCapabilityDeclared: the roots capability is declared
// during initialize exactly when roots are configured.
func TestStdioClient_RootsCapabilityDeclared(t *testing.T) {
	withRoots := newGapfillClient(t, func(cfg *StdioConfig) {
		cfg.Roots = []Root{{URI: "file:///ws"}}
	})
	if text := gapfillCallText(t, withRoots, "capcheck"); !strings.Contains(text, "roots-capable:true") {
		t.Errorf("with roots, capcheck = %q, want roots-capable:true", text)
	}

	withoutRoots := newGapfillClient(t, nil)
	if text := gapfillCallText(t, withoutRoots, "capcheck"); !strings.Contains(text, "roots-capable:false") {
		t.Errorf("without roots, capcheck = %q, want roots-capable:false", text)
	}
}
