package lsp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTempGo(t *testing.T, srv *Server) string {
	t.Helper()
	f := filepath.Join(srv.cfg.RootDir, "main.go")
	if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestServerDiagnostics(t *testing.T) {
	handlers := map[string]func(int, json.RawMessage) any{
		"textDocument/diagnostic": func(int, json.RawMessage) any {
			return DocumentDiagnosticReport{Kind: "full", Items: []Diagnostic{
				{Range: Range{Start: Position{Line: 3, Character: 2}}, Severity: SeverityError, Message: "undefined: x"},
				{Range: Range{Start: Position{Line: 7, Character: 0}}, Severity: SeverityWarning, Message: "unused variable"},
			}}
		},
	}
	srv := startMockServer(t, handlers)
	f := writeTempGo(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	diags, err := srv.Diagnostics(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 2 || diags[0].Message != "undefined: x" || diags[0].Severity != SeverityError {
		t.Fatalf("diagnostics not parsed: %+v", diags)
	}
}

func TestServerCodeActions(t *testing.T) {
	handlers := map[string]func(int, json.RawMessage) any{
		"textDocument/codeAction": func(int, json.RawMessage) any {
			return []any{
				CodeAction{Title: "Organize imports", Kind: "source.organizeImports"},
				map[string]any{"title": "Run command", "command": "editor.action.run"},
			}
		},
	}
	srv := startMockServer(t, handlers)
	f := writeTempGo(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	actions, err := srv.CodeActions(ctx, f, Range{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 2 {
		t.Fatalf("expected 2 actions, got %d: %+v", len(actions), actions)
	}
	if actions[0].Title != "Organize imports" || actions[0].Kind != "source.organizeImports" {
		t.Fatalf("code action form not parsed: %+v", actions[0])
	}
	if actions[1].Command == nil || actions[1].Command.Command != "editor.action.run" {
		t.Fatalf("command form not normalized: %+v", actions[1])
	}
}

func TestServerRename(t *testing.T) {
	handlers := map[string]func(int, json.RawMessage) any{
		"textDocument/rename": func(int, json.RawMessage) any {
			return WorkspaceEdit{Changes: map[string][]TextEdit{
				"file:///test/main.go":  {{Range: Range{Start: Position{Line: 1}}, NewText: "newName"}},
				"file:///test/other.go": {{Range: Range{Start: Position{Line: 2}}, NewText: "newName"}, {Range: Range{Start: Position{Line: 5}}, NewText: "newName"}},
			}}
		},
	}
	srv := startMockServer(t, handlers)
	f := writeTempGo(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	edit, err := srv.Rename(ctx, f, 1, 0, "newName")
	if err != nil {
		t.Fatal(err)
	}
	if len(edit.Changes) != 2 || len(edit.Changes["file:///test/other.go"]) != 2 {
		t.Fatalf("rename edit not parsed: %+v", edit)
	}
}

func TestParseCodeActionsEmpty(t *testing.T) {
	for _, raw := range []string{"", "null"} {
		actions, err := parseCodeActions(json.RawMessage(raw))
		if err != nil || len(actions) != 0 {
			t.Fatalf("raw %q: actions=%v err=%v", raw, actions, err)
		}
	}
}

func TestFormatDiagnostics(t *testing.T) {
	out := FormatDiagnostics([]Diagnostic{{Range: Range{Start: Position{Line: 0, Character: 0}}, Severity: SeverityError, Message: "boom"}})
	if !strings.Contains(out, "1:1: error: boom") {
		t.Fatalf("unexpected format: %q", out)
	}
	if FormatDiagnostics(nil) != "No diagnostics." {
		t.Fatal("empty diagnostics message")
	}
}

func TestFormatCodeActions(t *testing.T) {
	out := FormatCodeActions([]CodeAction{{Title: "Fix it", Kind: "quickfix"}})
	if !strings.Contains(out, "1. Fix it (quickfix)") {
		t.Fatalf("unexpected format: %q", out)
	}
	if FormatCodeActions(nil) != "No code actions available." {
		t.Fatal("empty actions message")
	}
}

func TestFormatWorkspaceEdit(t *testing.T) {
	edit := &WorkspaceEdit{Changes: map[string][]TextEdit{
		"file:///test/main.go": {{Range: Range{Start: Position{Line: 0, Character: 5}, End: Position{Line: 0, Character: 8}}, NewText: "x"}},
	}}
	out := FormatWorkspaceEdit(edit)
	want := `/test/main.go:1:6-1:9: "x"`
	if out != want {
		t.Fatalf("FormatWorkspaceEdit = %q, want %q", out, want)
	}
	if FormatWorkspaceEdit(nil) != "No edits." {
		t.Fatal("nil edit message")
	}
	if FormatWorkspaceEdit(&WorkspaceEdit{}) != "No edits." {
		t.Fatal("empty edit message")
	}
}

// TestFormatWorkspaceEditPerEditLines verifies every edit is rendered with its
// position and replacement text (not just a count), in deterministic file
// order.
func TestFormatWorkspaceEditPerEditLines(t *testing.T) {
	edit := &WorkspaceEdit{
		Changes: map[string][]TextEdit{
			"file:///test/b.go": {
				{Range: Range{Start: Position{Line: 4, Character: 1}, End: Position{Line: 4, Character: 4}}, NewText: "renamed"},
			},
			"file:///test/a.go": {
				{Range: Range{Start: Position{Line: 0, Character: 5}, End: Position{Line: 0, Character: 8}}, NewText: "renamed"},
				{Range: Range{Start: Position{Line: 9, Character: 0}, End: Position{Line: 9, Character: 3}}, NewText: "renamed"},
			},
		},
	}
	want := strings.Join([]string{
		`/test/a.go:1:6-1:9: "renamed"`,
		`/test/a.go:10:1-10:4: "renamed"`,
		`/test/b.go:5:2-5:5: "renamed"`,
	}, "\n")
	if out := FormatWorkspaceEdit(edit); out != want {
		t.Fatalf("FormatWorkspaceEdit =\n%s\nwant\n%s", out, want)
	}
}

// TestFormatWorkspaceEditDocumentChanges verifies the versioned form is
// preferred when both forms are present, and that URI-less entries (resource
// operations decoded as zero-value text edits) are skipped.
func TestFormatWorkspaceEditDocumentChanges(t *testing.T) {
	edit := &WorkspaceEdit{
		Changes: map[string][]TextEdit{
			"file:///test/ignored.go": {{NewText: "should not appear"}},
		},
		DocumentChanges: []TextDocumentEdit{
			{},
			{
				TextDocument: VersionedTextDocumentIdentifier{URI: "file:///test/c.go", Version: 3},
				Edits: []TextEdit{
					{Range: Range{Start: Position{Line: 2, Character: 2}, End: Position{Line: 3, Character: 6}}, NewText: "multi\nline"},
				},
			},
		},
	}
	want := `/test/c.go:3:3-4:7: "multi\nline"`
	if out := FormatWorkspaceEdit(edit); out != want {
		t.Fatalf("FormatWorkspaceEdit = %q, want %q", out, want)
	}
	if out := FormatWorkspaceEdit(&WorkspaceEdit{DocumentChanges: []TextDocumentEdit{{}}}); out != "No edits." {
		t.Fatalf("URI-less documentChanges = %q, want No edits.", out)
	}
}
