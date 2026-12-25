package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Diagnostics requests pull diagnostics (textDocument/diagnostic) for a file.
// Servers that only push diagnostics via publishDiagnostics may return an
// empty/unchanged report; this uses the LSP 3.17 pull model.
func (s *Server) Diagnostics(ctx context.Context, file string) ([]Diagnostic, error) {
	if err := s.EnsureOpen(ctx, file); err != nil {
		return nil, err
	}
	params := struct {
		TextDocument TextDocumentIdentifier `json:"textDocument"`
	}{TextDocument: TextDocumentIdentifier{URI: fileURI(file)}}

	var report DocumentDiagnosticReport
	if err := s.conn.Call(ctx, "textDocument/diagnostic", params, &report); err != nil {
		return nil, err
	}
	return report.Items, nil
}

// CodeActions requests the code actions (quick-fixes / refactorings) available
// for a range. The result may mix CodeAction and Command forms; both are
// normalized to CodeAction.
func (s *Server) CodeActions(ctx context.Context, file string, rng Range, diagnostics []Diagnostic) ([]CodeAction, error) {
	if err := s.EnsureOpen(ctx, file); err != nil {
		return nil, err
	}
	if diagnostics == nil {
		diagnostics = []Diagnostic{}
	}
	params := CodeActionParams{
		TextDocument: TextDocumentIdentifier{URI: fileURI(file)},
		Range:        rng,
		Context:      CodeActionContext{Diagnostics: diagnostics},
	}
	var raw json.RawMessage
	if err := s.conn.Call(ctx, "textDocument/codeAction", params, &raw); err != nil {
		return nil, err
	}
	return parseCodeActions(raw)
}

// Rename requests a rename WorkspaceEdit (textDocument/rename). It returns the
// proposed edits without applying them; the caller decides whether to write.
func (s *Server) Rename(ctx context.Context, file string, line, char int, newName string) (*WorkspaceEdit, error) {
	if err := s.EnsureOpen(ctx, file); err != nil {
		return nil, err
	}
	params := RenameParams{
		TextDocument: TextDocumentIdentifier{URI: fileURI(file)},
		Position:     Position{Line: line, Character: char},
		NewName:      newName,
	}
	var edit WorkspaceEdit
	if err := s.conn.Call(ctx, "textDocument/rename", params, &edit); err != nil {
		return nil, err
	}
	return &edit, nil
}

// parseCodeActions handles the polymorphic (Command | CodeAction)[] result.
func parseCodeActions(raw json.RawMessage) ([]CodeAction, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, fmt.Errorf("unexpected codeAction response: %s", raw)
	}
	var out []CodeAction
	for _, e := range elems {
		var ca CodeAction
		if err := json.Unmarshal(e, &ca); err == nil {
			out = append(out, ca)
			continue
		}
		var cmd Command
		if err := json.Unmarshal(e, &cmd); err == nil && cmd.Title != "" {
			out = append(out, CodeAction{Title: cmd.Title, Command: &cmd})
		}
	}
	return out, nil
}

// FormatDiagnostics renders diagnostics as "line:col: severity: message".
func FormatDiagnostics(diags []Diagnostic) string {
	if len(diags) == 0 {
		return "No diagnostics."
	}
	var b strings.Builder
	for _, d := range diags {
		fmt.Fprintf(&b, "%d:%d: %s: %s\n", d.Range.Start.Line+1, d.Range.Start.Character+1, DiagnosticSeverityName(d.Severity), d.Message)
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatCodeActions renders code actions as a numbered list of titles/kinds.
func FormatCodeActions(actions []CodeAction) string {
	if len(actions) == 0 {
		return "No code actions available."
	}
	var b strings.Builder
	for i, a := range actions {
		kind := a.Kind
		if kind == "" {
			kind = "action"
		}
		fmt.Fprintf(&b, "%d. %s (%s)\n", i+1, a.Title, kind)
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatWorkspaceEdit summarizes a rename/edit as per-file edit counts and the
// replacement text, without applying it.
func FormatWorkspaceEdit(edit *WorkspaceEdit) string {
	if edit == nil {
		return "No edits."
	}
	counts := map[string]int{}
	var order []string
	add := func(uri string, n int) {
		if _, ok := counts[uri]; !ok {
			order = append(order, uri)
		}
		counts[uri] += n
	}
	for uri, edits := range edit.Changes {
		add(uri, len(edits))
	}
	for _, dc := range edit.DocumentChanges {
		add(dc.TextDocument.URI, len(dc.Edits))
	}
	if len(order) == 0 {
		return "No edits."
	}
	var b strings.Builder
	for _, uri := range order {
		fmt.Fprintf(&b, "%s: %d edit(s)\n", uriToFile(uri), counts[uri])
	}
	return strings.TrimRight(b.String(), "\n")
}
