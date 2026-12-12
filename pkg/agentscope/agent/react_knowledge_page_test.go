package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/qdrant/go-client/qdrant"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/rag"
)

func TestRetrieveKnowledgeFormatsPageCitations(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		meta map[string]any
		json bool
		want string
	}{
		{"physical page", map[string]any{"page": 3, "filename": "book.pdf"}, false, "[books]\n[book.pdf, page 3]\nexcerpt"},
		{"JSON storage", map[string]any{"page": 3, "filename": "book.pdf"}, true, "[books]\n[book.pdf, page 3]\nexcerpt"},
		{"Qdrant storage", map[string]any{"page": qdrant.NewValueInt(3), "filename": qdrant.NewValueString("book.pdf")}, false, "[books]\n[book.pdf, page 3]\nexcerpt"},
		{"Qdrant float page", map[string]any{"page": qdrant.NewValueDouble(3)}, false, "[books]\n[page 3]\nexcerpt"},
		{"Qdrant invalid page", map[string]any{"page": qdrant.NewValueString("3")}, false, "[books]\nexcerpt"},
		{"legacy storage", map[string]any{"filename": "book.pdf", "chunk_index": 2}, true, "[books]\nexcerpt"},
		{"fractional page", map[string]any{"page": 3.5}, false, "[books]\nexcerpt"},
		{"nonpositive page", map[string]any{"page": int64(0)}, false, "[books]\nexcerpt"},
		{"string page", map[string]any{"page": "3"}, false, "[books]\nexcerpt"},
		{"filename with line break", map[string]any{"page": 3, "filename": "part\none.pdf"}, false, "[books]\n[part one.pdf, page 3]\nexcerpt"},
		{"no filename", map[string]any{"page": int64(3)}, false, "[books]\n[page 3]\nexcerpt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := rag.Document{Content: "excerpt", Meta: tc.meta}
			if tc.json {
				b, err := json.Marshal(d)
				if err != nil {
					t.Fatal(err)
				}
				d = rag.Document{}
				if err := json.Unmarshal(b, &d); err != nil {
					t.Fatal(err)
				}
			}
			idx := rag.NewInMemoryIndex()
			if err := idx.AddDocuments(ctx, []rag.Document{d}); err != nil {
				t.Fatal(err)
			}
			a := ReActAgent{Knowledge: []rag.KnowledgeBase{rag.NewSimpleKnowledgeBase("books", idx)}}
			if got := a.retrieveKnowledge(ctx, "page"); got != tc.want {
				t.Fatalf("context = %q, want %q", got, tc.want)
			}
		})
	}
}
