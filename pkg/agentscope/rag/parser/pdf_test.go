package parser

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestPDFPageChunks(t *testing.T) {
	pdf := testPagePDF(t, "<< /Type /Pages /Count 3 /Kids [3 0 R 4 0 R] >>", "<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 6 0 R] >>")
	docs, err := NewPDFParser(ChunkConfig{MaxChunkSize: 10, Overlap: 2}).Parse(context.Background(), bytes.NewReader(pdf), "fixture.pdf")
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	var pages []any
	for i, doc := range docs {
		contents = append(contents, doc.Content)
		pages = append(pages, doc.Meta["page"])
		if doc.ID != fmt.Sprintf("fixture.pdf_chunk_%d", i) || doc.Meta["filename"] != "fixture.pdf" || doc.Meta["chunk_index"] != i {
			t.Errorf("chunk %d legacy metadata: %#v", i, doc)
		}
	}
	if !slices.Equal(contents, []string{"abcdefghij", "ijklmno", "last"}) || !slices.Equal(pages, []any{1, 1, 3}) {
		t.Fatalf("got chunks %q, pages %v", contents, pages)
	}
}

func TestPDFHeaderTextCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
	}{
		{"PDF 1.4", "%PDF-1.4\n"},
		{"PDF 2.0", "%PDF-2.0\n"},
		{"PDF 1.x space and tab padding", "%PDF-1.4 \t \r\n"},
		{"PDF 1.x NUL padding", "%PDF-1.4\x00\n"},
		{"PDF 1.x form-feed padding", "%PDF-1.4\f \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const content = "Compatibility sample text"
			data := writeVersionedTestPDF(tc.header, []string{
				"<< /Type /Catalog /Pages 2 0 R >>",
				"<< /Type /Pages /Count 1 /Kids [3 0 R] >>",
				"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
				testPDFStream("BT /F1 12 Tf 20 70 Td\n("+content+") Tj\nET\n", ""),
				"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
			}, "")
			docs, err := NewPDFParser(DefaultChunkConfig()).Parse(t.Context(), bytes.NewReader(data), "compatibility.pdf")
			if err != nil {
				t.Fatal(err)
			}
			if len(docs) != 1 || docs[0].Content != content || docs[0].Meta["page"] != 1 {
				t.Fatalf("got %#v, want one page-1 chunk containing %q", docs, content)
			}
		})
	}
}

func TestPDFPageErrors(t *testing.T) {
	p := NewPDFParser(DefaultChunkConfig())
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"non PDF", []byte("hello"), "not a valid PDF"},
		{"unreadable PDF header", []byte("%PDF-1.4\n"), "pdf parser:"},
		{"encrypted PDF", decodePDFTestFixture(t, encryptedPDF), "encrypted PDF"},
		{"encrypted PDF with empty password", decodePDFTestFixture(t, emptyPasswordPDF), "encrypted PDF"},
		{"image-only PDF", imageOnlyPDF(), "no extractable text"},
		{"incorrect page count", testPagePDF(t, "<< /Type /Pages /Count 1 /Kids [3 0 R 4 0 R] >>", "<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 6 0 R] >>"), "page count"},
		{"unresolved page", testPagePDF(t, "<< /Type /Pages /Count 2 /Kids [3 0 R 99 0 R] >>", "<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 6 0 R] >>"), "page tree"},
		{"incorrect nested count", testPagePDF(t, "<< /Type /Pages /Count 3 /Kids [3 0 R 4 0 R] >>", "<< /Type /Pages /Parent 2 0 R /Count 1 /Kids [5 0 R 6 0 R] >>"), "page count"},
		{"declared page count exceeds limit", testPagePDF(t, "<< /Type /Pages /Count 2000000 /Kids [3 0 R 4 0 R] >>", "<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 6 0 R] >>"), "page count exceeds reader limit"},
		{"page nodes exceed xref size", testPagePDF(t, "<< /Type /Pages /Count 11 /Kids ["+strings.Repeat("3 0 R ", 11)+"] >>", "<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 6 0 R] >>"), "cross-reference object budget"},
		{"cyclic page tree", testPagePDF(t, "<< /Type /Pages /Count 3 /Kids [3 0 R 4 0 R] >>", "<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 2 0 R] >>"), "cross-reference object budget"},
		{"blank PDF", writeTestPDF([]string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Count 1 /Kids [3 0 R] >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << >> >>"}, ""), "no extractable text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs, err := p.Parse(context.Background(), bytes.NewReader(tc.data), "fixture.pdf")
			if docs != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, %v; want nil and error containing %q", docs, err, tc.want)
			}
		})
	}
}

func decodePDFTestFixture(t *testing.T, data string) []byte {
	t.Helper()
	pdf, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		t.Fatal(err)
	}
	return pdf
}

func imageOnlyPDF() []byte {
	return writeTestPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 1 /Kids [3 0 R] >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 72 72] /Resources << /XObject << /Im 5 0 R >> >> /Contents 4 0 R >>",
		testPDFStream("q 72 0 0 72 0 0 cm /Im Do Q\n", ""),
		testPDFStream("\xff", "/Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceGray /BitsPerComponent 8"),
	}, "")
}

func TestPDFPageReaderErrorAndCancel(t *testing.T) {
	p := NewPDFParser(DefaultChunkConfig())
	if docs, err := p.Parse(context.Background(), iotest.ErrReader(fmt.Errorf("test read failure")), "fixture.pdf"); docs != nil || err == nil || !strings.Contains(err.Error(), "test read failure") {
		t.Fatalf("reader error: got %v, %v", docs, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pdf := testPagePDF(t, "<< /Type /Pages /Count 3 /Kids [3 0 R 4 0 R] >>", "<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 6 0 R] >>")
	if docs, err := p.Parse(ctx, bytes.NewReader(pdf), "fixture.pdf"); docs != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: got %v, %v", docs, err)
	}
}

func testPagePDF(t *testing.T, rootPages, branch string) []byte {
	t.Helper()
	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	if _, err := zw.Write([]byte("(klmno) Tj\nET\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return writeTestPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		rootPages,
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 10 0 R >> >> /Contents [8 0 R 9 0 R] >>",
		branch,
		"<< /Type /Page /Parent 4 0 R /MediaBox [0 0 200 200] /Resources << >> >>",
		"<< /Type /Page /Parent 4 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 10 0 R >> >> /Contents 7 0 R >>",
		testPDFStream("BT\n/F1 12 Tf\n(last) Tj\nET\n", ""),
		testPDFStream("BT\n/F1 12 Tf\n(abcdefghij) Tj\n", ""),
		testPDFStream(compressed.String(), "/Filter /FlateDecode"),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}, "")
}

func testPDFStream(content, extra string) string {
	return fmt.Sprintf("<< /Length %d %s >>\nstream\n%s\nendstream", len(content), extra, content)
}

func writeTestPDF(objects []string, trailerFields string) []byte {
	return writeVersionedTestPDF("%PDF-1.4\n", objects, trailerFields)
}

func writeVersionedTestPDF(header string, objects []string, trailerFields string) []byte {
	var b bytes.Buffer
	b.WriteString(header)
	offsets := []int{0}
	for i, obj := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R %s >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), trailerFields, xref)
	return b.Bytes()
}

// Single blank PDF page protected by pypdf RC4-128 with a test-only password.
// Base64 preserves the fixed-width PDF xref records in version control.
const encryptedPDF = `JVBERi0xLjMKJeLjz9MKMSAwIG9iago8PAovUHJvZHVjZXIgPDg1ZjdjNTUwMzM+Cj4+CmVuZG9i
agoyIDAgb2JqCjw8Ci9UeXBlIC9QYWdlcwovQ291bnQgMQovS2lkcyBbIDQgMCBSIF0KPj4KZW5k
b2JqCjMgMCBvYmoKPDwKL1R5cGUgL0NhdGFsb2cKL1BhZ2VzIDIgMCBSCj4+CmVuZG9iago0IDAg
b2JqCjw8Ci9UeXBlIC9QYWdlCi9SZXNvdXJjZXMgPDwKPj4KL01lZGlhQm94IFsgMC4wIDAuMCA3
MiA3MiBdCi9QYXJlbnQgMiAwIFIKPj4KZW5kb2JqCjUgMCBvYmoKPDwKL1YgMgovUiAzCi9MZW5n
dGggMTI4Ci9QIDQyOTQ5NjcyOTIKL0ZpbHRlciAvU3RhbmRhcmQKL08gPDQxNGVlOTlmMTUxZWE4
ZWZlNzNjYjAzYmQ5YzliY2U0NTM0MWRmZjNkNTQyOWI2OTc1MGFiOTQwNWE0M2ViMmI+Ci9VIDw3
ODg3ZWJhZTk1NGE4MDU1MzQwZThhZDk4MzcxZWZjZTI4YmY0ZTVlNGU3NThhNDE2NDAwNGU1NmZm
ZmEwMTA4Pgo+PgplbmRvYmoKeHJlZgowIDYKMDAwMDAwMDAwMCA2NTUzNSBmIAowMDAwMDAwMDE1
IDAwMDAwIG4gCjAwMDAwMDAwNTkgMDAwMDAgbiAKMDAwMDAwMDExOCAwMDAwMCBuIAowMDAwMDAw
MTY3IDAwMDAwIG4gCjAwMDAwMDAyNTkgMDAwMDAgbiAKdHJhaWxlcgo8PAovU2l6ZSA2Ci9Sb290
IDMgMCBSCi9JbmZvIDEgMCBSCi9JRCBbIDw2NDY2NjM2MTY2MzUzNDMyMzczOTMwMzMzMjMwMzY2
NDY0MzEzMTM0MzQzMTY0MzA2MjM1NjI2MTM5MzYzMTYyPiA8NjQ2NjYzNjE2NjM1MzQzMjM3Mzkz
MDMzMzIzMDM2NjQ2NDMxMzEzNDM0MzE2NDMwNjIzNTYyNjEzOTM2MzE2Mj4gXQovRW5jcnlwdCA1
IDAgUgo+PgpzdGFydHhyZWYKNDc0CiUlRU9GCg==`

// Single blank page with RC4-128 encryption and an empty pypdf user password.
const emptyPasswordPDF = `JVBERi0xLjMKJeLjz9MKMSAwIG9iago8PAovUHJvZHVjZXIgPGYzY2ZlZGRkNGQ+Cj4+CmVuZG9i
agoyIDAgb2JqCjw8Ci9UeXBlIC9QYWdlcwovQ291bnQgMQovS2lkcyBbIDQgMCBSIF0KPj4KZW5k
b2JqCjMgMCBvYmoKPDwKL1R5cGUgL0NhdGFsb2cKL1BhZ2VzIDIgMCBSCj4+CmVuZG9iago0IDAg
b2JqCjw8Ci9UeXBlIC9QYWdlCi9SZXNvdXJjZXMgPDwKPj4KL01lZGlhQm94IFsgMC4wIDAuMCA3
MiA3MiBdCi9QYXJlbnQgMiAwIFIKPj4KZW5kb2JqCjUgMCBvYmoKPDwKL1YgMgovUiAzCi9MZW5n
dGggMTI4Ci9QIDQyOTQ5NjcyOTIKL0ZpbHRlciAvU3RhbmRhcmQKL08gPDU1OTYzNDFjNTgyY2Zk
ZmIwMjE2NzI2MTVkNThiNzcxMzc5MzNlOTJmMTczYWRhNzVkNzZjNTU0NmQ5OTI4YzE+Ci9VIDxl
ZjRmM2VhYjNjNDY0ZGZmNDlmOTU2ZGJlYzA5ZjgwZTI4YmY0ZTVlNGU3NThhNDE2NDAwNGU1NmZm
ZmEwMTA4Pgo+PgplbmRvYmoKeHJlZgowIDYKMDAwMDAwMDAwMCA2NTUzNSBmIAowMDAwMDAwMDE1
IDAwMDAwIG4gCjAwMDAwMDAwNTkgMDAwMDAgbiAKMDAwMDAwMDExOCAwMDAwMCBuIAowMDAwMDAw
MTY3IDAwMDAwIG4gCjAwMDAwMDAyNTkgMDAwMDAgbiAKdHJhaWxlcgo8PAovU2l6ZSA2Ci9Sb290
IDMgMCBSCi9JbmZvIDEgMCBSCi9JRCBbIDxlZmM2YzcyMmZlNTI5MmVkMWU1NTMzNDExZjRjMzUy
Nz4gPGVmYzZjNzIyZmU1MjkyZWQxZTU1MzM0MTFmNGMzNTI3PiBdCi9FbmNyeXB0IDUgMCBSCj4+
CnN0YXJ0eHJlZgo0NzQKJSVFT0YK`
