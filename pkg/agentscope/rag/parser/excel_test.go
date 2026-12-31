package parser

import (
	"archive/zip"
	"bytes"
	"context"
	"strings"
	"testing"
)

func buildMinimalXlsx(sharedStrings, sheet1 string) *bytes.Buffer {
	buf := new(bytes.Buffer)
	w := zip.NewWriter(buf)
	if sharedStrings != "" {
		f, _ := w.Create("xl/sharedStrings.xml")
		f.Write([]byte(sharedStrings))
	}
	f, _ := w.Create("xl/worksheets/sheet1.xml")
	f.Write([]byte(sheet1))
	w.Close()
	return buf
}

func TestExcelParser_ParseSimpleXlsx(t *testing.T) {
	sharedStrings := `<?xml version="1.0" encoding="UTF-8"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="3" uniqueCount="3">
  <si><t>Name</t></si>
  <si><t>Age</t></si>
  <si><t>Alice</t></si>
</sst>`

	sheet1 := `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row>
      <c t="s"><v>0</v></c>
      <c t="s"><v>1</v></c>
    </row>
    <row>
      <c t="s"><v>2</v></c>
      <c><v>30</v></c>
    </row>
  </sheetData>
</worksheet>`

	buf := buildMinimalXlsx(sharedStrings, sheet1)
	p := NewExcelParser(ChunkConfig{MaxChunkSize: 1000, Overlap: 100})
	docs, err := p.Parse(context.Background(), bytes.NewReader(buf.Bytes()), "data.xlsx")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(docs) == 0 {
		t.Fatal("expected at least one document")
	}
	// Verify that row data is extracted (tab-separated)
	content := docs[0].Content
	if !strings.Contains(content, "Name") {
		t.Errorf("expected content to contain Name, got %q", content)
	}
	if !strings.Contains(content, "Alice") {
		t.Errorf("expected content to contain Alice, got %q", content)
	}
	if !strings.Contains(content, "30") {
		t.Errorf("expected content to contain 30, got %q", content)
	}
}

func TestExcelParser_EmptySheet(t *testing.T) {
	sheet1 := `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData></sheetData>
</worksheet>`

	buf := buildMinimalXlsx("", sheet1)
	p := NewExcelParser(ChunkConfig{MaxChunkSize: 1000, Overlap: 100})
	docs, err := p.Parse(context.Background(), bytes.NewReader(buf.Bytes()), "empty.xlsx")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if docs != nil {
		t.Fatalf("expected nil for empty sheet, got %d docs", len(docs))
	}
}

func TestExcelParser_InlineStrings(t *testing.T) {
	const worksheet = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData><row>
    <c t="inlineStr"><is><t>City &amp; Region</t></is></c>
    <c t="inlineStr"><is>
      <r><t xml:space="preserve">New </t></r>
      <r><rPr><b/></rPr><t>York</t></r>
      <rPh sb="0" eb="3"><t>phonetic guide</t></rPh>
    </is></c>
  </row></sheetData>
</worksheet>`
	docs, err := NewExcelParser(DefaultChunkConfig()).Parse(
		context.Background(), buildMinimalXlsx("", worksheet), "inline.xlsx",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[0].Content != "City & Region\tNew York\n" {
		t.Fatalf("expected one row of inline text, got %+v", docs)
	}
}

func TestExcelParser_MixedCellTypes(t *testing.T) {
	const shared = `<sst><si><r><t>第</t></r><r><t>一</t></r></si></sst>`
	const sheet = `<worksheet><sheetData>
  <row>
    <c t="s"><v>0</v></c>
    <c t="inlineStr"><is><t>北京</t></is></c>
    <c t="inlineStr"/>
    <c><v>42</v></c>
  </row>
</sheetData></worksheet>`
	docs, err := NewExcelParser(DefaultChunkConfig()).Parse(
		context.Background(), buildMinimalXlsx(shared, sheet), "mixed.xlsx",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[0].Content != "第一\t北京\t\t42\n" {
		t.Fatalf("expected ordered columns including the empty cell, got %+v", docs)
	}
}

func TestExcelParser_SparseColumns(t *testing.T) {
	const shared = `<sst><si><t>Total</t></si></sst>`
	const sheet = `<worksheet><sheetData>
  <row><c r="A1" t="inlineStr"><is><t>Name</t></is></c><c r="B1" t="inlineStr"><is><t>Tax</t></is></c><c r="C1" t="s"><v>0</v></c></row>
  <row><c r="A2" t="inlineStr"><is><t>Basil</t></is></c><c r="C2"><v>42</v></c></row>
  <row><c r="C3" t="s"><v>0</v></c><c r="E3"/><c r="G3"><v>7</v></c><c><v>8</v></c></row>
  <row><c r="AA4"><v>27</v></c></row>
</sheetData></worksheet>`
	docs, err := NewExcelParser(DefaultChunkConfig()).Parse(
		context.Background(), buildMinimalXlsx(shared, sheet), "sparse.xlsx",
	)
	if err != nil {
		t.Fatal(err)
	}
	want := "Name\tTax\tTotal\nBasil\t\t42\n\t\tTotal\t\t\t\t7\t8\n" + strings.Repeat("\t", 26) + "27\n"
	if len(docs) != 1 || docs[0].Content != want {
		t.Fatalf("expected columns %q, got %+v", want, docs)
	}
}

func TestExcelParser_ColumnBounds(t *testing.T) {
	const sheet = `<worksheet><sheetData>
  <row><c r="B1"><v>2</v></c><c r="A1"><v>3</v></c><c r="XFE1"><v>4</v></c><c r="Z0"><v>5</v></c></row>
  <row><c r="Z"/><c r="Z-1"/><c r="Z1048577"/><c><v>4</v></c><c r="XFD2" s="1"/></row>
  <row><c r="XFD3"><v>last</v></c></row>
</sheetData></worksheet>`
	docs, err := NewExcelParser(ChunkConfig{MaxChunkSize: 20000}).Parse(
		context.Background(), buildMinimalXlsx("", sheet), "bounds.xlsx",
	)
	if err != nil {
		t.Fatal(err)
	}
	want := "\t2\t3\t4\t5\n\t\t\t4\t\n" + strings.Repeat("\t", 16383) + "last\n"
	if len(docs) != 1 || docs[0].Content != want {
		t.Fatal("expected sequential fallback, a compact empty tail and a value in XFD")
	}
}

func TestExcelParser_WorkbookOrder(t *testing.T) {
	const (
		ns        = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
		rel       = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
		strict    = "http://purl.oclc.org/ooxml/spreadsheetml/main"
		strictRel = "http://purl.oclc.org/ooxml/officeDocument/relationships"
		current   = `<sheet name="R&amp;D" sheetId="7" r:id="new" state="hidden"/>`
		archive   = `<sheet name="Archive" sheetId="1" r:id="old"/>`
		chart     = `<sheet name="Chart" sheetId="2" r:id="chart"/>`
	)
	for _, tc := range []struct {
		name, namespace, relNS, tabs, target, wantName, wantText string
	}{
		{"reordered", ns, rel, current + archive, "worksheets/sheet7.xml", "R&D", "renew"},
		{"namespace prefix", ns, rel, `<sheet name="R&amp;D" sheetId="7" xmlns:name="` + rel + `" name:id="new"/>`, "worksheets/sheet7.xml", "R&D", "renew"},
		{"chart first", strict, strictRel, chart + current + archive, "/xl/worksheets/sheet7.xml", "R&D", "renew"},
		{"renamed", ns, rel, archive + current, "worksheets/sheet7.xml", "Archive", "cancel"},
		{"empty first", ns, rel, current + archive, "worksheets/empty.xml", "", ""},
		{"only chart", ns, rel, chart, "worksheets/sheet7.xml", "", ""},
		{"unknown namespace", "urn:other", rel, current, "worksheets/sheet7.xml", "Sheet1", "cancel"},
		{"foreign id namespace", ns, "urn:other", current, "worksheets/sheet7.xml", "Sheet1", "cancel"},
		{"external", ns, rel, `<sheet name="External" sheetId="8" r:id="outside"/>` + current, "worksheets/sheet7.xml", "Sheet1", "cancel"},
		{"wrong type", ns, rel, `<sheet name="Other" sheetId="9" r:id="other"/>` + current, "worksheets/sheet7.xml", "Sheet1", "cancel"},
		{"broken later", ns, rel, current + `<sheet name="Broken" sheetId="3"/>`, "worksheets/sheet7.xml", "R&D", "renew"},
		{"missing part", ns, rel, current + archive, "worksheets/missing.xml", "Sheet1", "cancel"},
		{"unresolved first", ns, rel, `<sheet name="Unknown" sheetId="3" r:id="missing"/>` + current, "worksheets/sheet7.xml", "Sheet1", "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := zip.NewWriter(&buf)
			part := func(name, data string) {
				f, err := w.Create(name)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.Write([]byte(data)); err != nil {
					t.Fatal(err)
				}
			}
			part("xl/workbook.xml", `<workbook xmlns="`+tc.namespace+`" xmlns:r="`+tc.relNS+`"><sheets>`+tc.tabs+`</sheets></workbook>`)
			part("xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
				<Relationship Id="outside" Type="`+tc.relNS+`/worksheet" Target="worksheets/sheet7.xml" TargetMode="External"/>
				<Relationship Id="other" Type="`+tc.relNS+`/styles" Target="worksheets/sheet7.xml"/>
				<Relationship Id="old" Type="`+tc.relNS+`/worksheet" Target="worksheets/sheet1.xml"/>
				<Relationship Id="chart" Type="`+tc.relNS+`/chartsheet" Target="chartsheets/sheet1.xml"/>
				<Target:Relationship Id="new" Type="`+tc.relNS+`/worksheet" Target="`+tc.target+`" xmlns:Target="http://schemas.openxmlformats.org/package/2006/relationships"/>
			</Relationships>`)
			part("xl/worksheets/sheet1.xml", `<worksheet><sheetData><row><c t="inlineStr"><is><t>cancel</t></is></c></row></sheetData></worksheet>`)
			part("xl/worksheets/sheet7.xml", `<worksheet><sheetData><row><c t="inlineStr"><is><t>renew</t></is></c></row></sheetData></worksheet>`)
			part("xl/worksheets/empty.xml", `<worksheet><sheetData/></worksheet>`)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			docs, err := NewExcelParser(ChunkConfig{MaxChunkSize: 4}).Parse(context.Background(), &buf, "report.xlsx")
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantText == "" {
				if len(docs) != 0 {
					t.Fatalf("want no chunks, got %v", docs)
				}
				return
			}
			var text strings.Builder
			for i, doc := range docs {
				if doc.Meta["sheet_name"] != tc.wantName || doc.Meta["chunk_index"] != i {
					t.Fatalf("chunk %d: want sheet %q, got %v", i, tc.wantName, doc.Meta)
				}
				text.WriteString(doc.Content)
			}
			if got := strings.TrimSpace(text.String()); got != tc.wantText {
				t.Fatalf("want %q from %q, got %q", tc.wantText, tc.wantName, got)
			}
		})
	}
}
