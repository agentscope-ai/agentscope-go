package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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

// FormatWorkspaceEdit renders a rename/edit preview as one line per text edit:
//
//	path:startLine:startCol-endLine:endCol: "newText"
//
// Positions are 1-based and newText is quoted (escapes newlines), so each
// change can be reviewed and applied individually. DocumentChanges is
// preferred when present (per the LSP spec); otherwise Changes is used with
// files sorted for a deterministic preview. Entries without a document URI
// (e.g. resource operations) are skipped. Nothing is applied.
func FormatWorkspaceEdit(edit *WorkspaceEdit) string {
	if edit == nil {
		return "No edits."
	}
	var b strings.Builder
	if len(edit.DocumentChanges) > 0 {
		for _, dc := range edit.DocumentChanges {
			if dc.TextDocument.URI == "" {
				continue
			}
			writeTextEdits(&b, dc.TextDocument.URI, dc.Edits)
		}
	} else {
		uris := make([]string, 0, len(edit.Changes))
		for uri := range edit.Changes {
			uris = append(uris, uri)
		}
		slices.Sort(uris)
		for _, uri := range uris {
			writeTextEdits(&b, uri, edit.Changes[uri])
		}
	}
	if b.Len() == 0 {
		return "No edits."
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeTextEdits(b *strings.Builder, uri string, edits []TextEdit) {
	path := uriToFile(uri)
	for _, te := range edits {
		fmt.Fprintf(b, "%s:%d:%d-%d:%d: %q\n", path,
			te.Range.Start.Line+1, te.Range.Start.Character+1,
			te.Range.End.Line+1, te.Range.End.Character+1, te.NewText)
	}
}
