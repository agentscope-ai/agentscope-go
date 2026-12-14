package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/rag"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/rag/parser"
)

func TestReActReplyIncludesPhysicalPDFPageCitations(t *testing.T) {
	ctx := t.Context()
	pdf := parser.NewPDFParser(parser.DefaultChunkConfig())
	docs, err := pdf.Parse(ctx, strings.NewReader(citationTestPDF()), "book.pdf")
	if err != nil {
		t.Fatalf("parse PDF: %v", err)
	}
	docs = append(docs, rag.Document{
		ID:      "legacy",
		Content: "Older indexed text",
		Meta:    map[string]any{"filename": "book.pdf", "chunk_index": 2},
	})

	index := rag.NewInMemoryIndex()
	if err := index.AddDocuments(ctx, docs); err != nil {
		t.Fatalf("index documents: %v", err)
	}
	var messages []*message.Msg
	chat := &captureMockModel{
		captured: &messages,
		response: model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Text: "Answer"}}},
	}
	react := NewReActAgent("reader", "Use the source material.", chat, nil, nil).
		WithKnowledge(rag.NewSimpleKnowledgeBase("docs", index))
	react.SetConsoleOutputEnabled(false)
	if _, err := react.Reply(ctx, "What is in the book?"); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if len(messages) == 0 || messages[0].Role != message.RoleSystem {
		t.Fatalf("first model message is not a system prompt: %v", messages)
	}
	prompt := messages[0].GetTextContent("\n")
	if prompt == nil {
		t.Fatal("system message has no text")
	}
	snippets, ok := strings.CutPrefix(*prompt, "Use the source material.\n\n[KNOWLEDGE]\n[docs]\n")
	if !ok {
		t.Fatalf("missing knowledge section in system prompt: %q", *prompt)
	}
	hits := strings.Split(snippets, "\n---\n")
	if len(hits) != 3 {
		t.Fatalf("got %d hits, want two page citations and a legacy hit: %q", len(hits), hits)
	}
	for i, want := range []struct{ citation, text string }{
		{"[book.pdf, page 1]", "Foreword"},
		{"[book.pdf, page 3]", "Conclusion"},
	} {
		text, ok := strings.CutPrefix(hits[i], want.citation)
		if !ok || strings.TrimSpace(text) != want.text {
			t.Errorf("hit %d = %q, want citation %q followed by %q", i, hits[i], want.citation, want.text)
		}
	}
	if hits[2] != "Older indexed text" {
		t.Errorf("legacy hit = %q, want original text without a citation", hits[2])
	}
}

// citationTestPDF creates three physical pages. Page two has no content stream.
func citationTestPDF() string {
	stream := func(text string) string {
		content := fmt.Sprintf("BT /F1 12 Tf 20 70 Td\n(%s) Tj\nET\n", text)
		return fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(content), content)
	}
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R 5 0 R] /Count 3 /MediaBox [0 0 100 100] /Resources << /Font << /F1 6 0 R >> >> >>",
		"<< /Type /Page /Parent 2 0 R /Contents 7 0 R >>",
		"<< /Type /Page /Parent 2 0 R >>",
		"<< /Type /Page /Parent 2 0 R /Contents 8 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		stream("Foreword"),
		stream("Conclusion"),
	}
	var pdf strings.Builder
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = pdf.Len()
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return pdf.String()
}
