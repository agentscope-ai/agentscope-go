package parser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Detective-XH/gopdf"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/rag"
)

// PDFParser extracts text from PDFs in physical page order. Image-only pages
// do not emit chunks; encrypted PDFs and PDFs with no extractable text error.
type PDFParser struct {
	Cfg ChunkConfig
}

// NewPDFParser creates a PDFParser with the given chunk configuration.
func NewPDFParser(cfg ChunkConfig) *PDFParser {
	return &PDFParser{Cfg: cfg}
}

// SupportedExtensions returns the file extensions this parser handles.
func (p *PDFParser) SupportedExtensions() []string {
	return []string{".pdf"}
}

// Parse extracts and chunks each page independently. Each returned document has
// a one-based physical page number in Meta["page"].
func (p *PDFParser) Parse(ctx context.Context, r io.Reader, filename string) (docs []rag.Document, err error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("pdf parser: read failed: %w", err)
	}
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return nil, fmt.Errorf("pdf parser: not a valid PDF file")
	}
	// PDF value access can panic on malformed object references.
	defer func() {
		if v := recover(); v != nil {
			docs, err = nil, fmt.Errorf("pdf parser: malformed PDF: %v", v)
		}
	}()
	normalizePDFHeaderPadding(data)
	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if errors.Is(err, pdf.ErrInvalidPassword) {
		return nil, encryptedPDFError()
	}
	if err != nil {
		return nil, fmt.Errorf("pdf parser: %w", err)
	}
	trailer := reader.Trailer()
	if !trailer.Key("Encrypt").IsNull() {
		return nil, encryptedPDFError()
	}

	pageTree := trailer.Key("Root").Key("Pages")
	if pageTree.Key("Count").Int64() > int64(reader.NumPage()) {
		return nil, fmt.Errorf("pdf parser: page count exceeds reader limit")
	}
	// Every distinct page-tree node uses an entry in the cross-reference table.
	// Bound the declared Size by the input size before using it as a visit limit.
	remainingNodes := min(trailer.Key("Size").Int64(), int64(len(data)))
	page := 0
	_, err = walkPDFPages(ctx, pageTree, 0, &remainingNodes, func(node pdf.Value) error {
		page++
		text, err := pdfPageText(node)
		if err != nil {
			return fmt.Errorf("page %d: %w", page, err)
		}
		for _, chunk := range ChunkText(strings.TrimSpace(text), p.Cfg) {
			i := len(docs)
			docs = append(docs, rag.Document{
				ID:      fmt.Sprintf("%s_chunk_%d", filename, i),
				Content: chunk,
				Meta:    map[string]any{"filename": filename, "chunk_index": i, "page": page},
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("pdf parser: %w", err)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("pdf parser: no extractable text found; the PDF may use image-based content or complex encoding; use an external tool (e.g., pdftotext) for extraction")
	}
	return docs, nil
}

// normalizePDFHeaderPadding maps NUL or form-feed padding to a byte the
// dependency accepts. Keep the version and offsets of every PDF object.
func normalizePDFHeaderPadding(data []byte) {
	const versionEnd = len("%PDF-1.4")
	if len(data) <= versionEnd || (data[versionEnd] != 0 && data[versionEnd] != '\f') {
		return
	}
	rest := bytes.TrimLeft(data[versionEnd:], "\x00\f \t")
	if len(rest) > 0 && (rest[0] == '\n' || rest[0] == '\r') {
		data[versionEnd] = ' '
	}
}

func encryptedPDFError() error {
	return fmt.Errorf("pdf parser: encrypted PDF detected; use an external tool (e.g., pdftotext) for extraction")
}

const maxPDFPageDepth = 128

// Traverse Kids in order rather than trusting Count to skip entire subtrees.
func walkPDFPages(ctx context.Context, node pdf.Value, depth int, remainingNodes *int64, visit func(pdf.Value) error) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if depth >= maxPDFPageDepth {
		return 0, fmt.Errorf("page tree is too deeply nested")
	}
	if *remainingNodes <= 0 {
		return 0, fmt.Errorf("page tree exceeds cross-reference object budget")
	}
	*remainingNodes -= 1
	if node.Kind() != pdf.Dict {
		return 0, fmt.Errorf("invalid page tree node")
	}
	switch node.Key("Type").Name() {
	case "Page":
		if depth > 0 {
			return 1, visit(node)
		}
	case "Pages":
		kids, count := node.Key("Kids"), node.Key("Count")
		if kids.Kind() != pdf.Array || count.Kind() != pdf.Integer || count.Int64() < 0 {
			return 0, fmt.Errorf("invalid page tree")
		}
		var actual int64
		for i := 0; i < kids.Len(); i++ {
			n, err := walkPDFPages(ctx, kids.Index(i), depth+1, remainingNodes, visit)
			if err != nil {
				return 0, err
			}
			actual += n
			if actual > count.Int64() {
				break
			}
		}
		if actual != count.Int64() {
			return 0, fmt.Errorf("inconsistent page count: declared %d, read %d", count.Int64(), actual)
		}
		return actual, nil
	}
	return 0, fmt.Errorf("invalid page tree node")
}

func pdfPageText(node pdf.Value) (string, error) {
	if node.Key("Contents").IsNull() {
		return "", nil
	}
	// The extractor follows Parent to locate inherited Resources. Check that
	// the walk it will make terminates before asking it to read the page.
	for i, n := 0, node; i < maxPDFPageDepth; i, n = i+1, n.Key("Parent") {
		if n.IsNull() || !n.Key("Resources").IsNull() {
			return (pdf.Page{V: node}).GetPlainText(nil)
		}
	}
	return "", fmt.Errorf("page resource inheritance is too deeply nested")
}
