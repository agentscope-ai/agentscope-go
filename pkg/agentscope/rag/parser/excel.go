package parser

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/rag"
)

// ExcelParser parses .xlsx files (Office Open XML Spreadsheet) into Document chunks.
// It reads the first worksheet in workbook order, including hidden sheets.
type ExcelParser struct {
	Cfg ChunkConfig
}

// NewExcelParser creates an ExcelParser with the given chunk configuration.
func NewExcelParser(cfg ChunkConfig) *ExcelParser {
	return &ExcelParser{Cfg: cfg}
}

// SupportedExtensions returns the file extensions this parser handles.
func (p *ExcelParser) SupportedExtensions() []string {
	return []string{".xlsx"}
}

// Parse reads an .xlsx file from r, extracts cell text, and returns Document chunks.
func (p *ExcelParser) Parse(_ context.Context, r io.Reader, filename string) ([]rag.Document, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("excel parser: read failed: %w", err)
	}

	zipReader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("excel parser: invalid zip archive: %w", err)
	}

	// Read shared strings
	sharedStrings, err := readSharedStrings(zipReader)
	if err != nil {
		// Not all xlsx files have shared strings; proceed with empty table
		sharedStrings = nil
	}

	sheet, name := firstWorksheet(zipReader)
	if sheet == nil {
		if name == "" {
			return nil, nil // The workbook contains no worksheets.
		}
		return nil, fmt.Errorf("excel parser: failed to read sheet data: sheet1.xml not found")
	}
	sheetText, err := readSheet(sheet, sharedStrings)
	if err != nil {
		return nil, fmt.Errorf("excel parser: failed to read sheet data: %w", err)
	}

	if strings.TrimSpace(sheetText) == "" {
		return nil, nil
	}

	chunks := ChunkText(sheetText, p.Cfg)
	docs := make([]rag.Document, 0, len(chunks))
	for i, chunk := range chunks {
		docs = append(docs, rag.Document{
			ID:      fmt.Sprintf("%s_chunk_%d", filename, i),
			Content: chunk,
			Meta: map[string]any{
				"filename":    filename,
				"sheet_name":  name,
				"chunk_index": i,
			},
		})
	}
	return docs, nil
}

// xlsxSST represents the shared string table.
type xlsxSST struct {
	SI []xlsxSI `xml:"si"`
}

type xlsxSI struct {
	T string  `xml:"t"`
	R []xlsxR `xml:"r"`
}

type xlsxR struct {
	T string `xml:"t"`
}

// Shared strings and inline strings use the same plain or rich text layout.
func (si xlsxSI) text() string {
	if si.T != "" {
		return si.T
	}
	var sb strings.Builder
	for _, r := range si.R {
		sb.WriteString(r.T)
	}
	return sb.String()
}

// readSharedStrings parses xl/sharedStrings.xml from the ZIP.
func readSharedStrings(zr *zip.Reader) ([]string, error) {
	var file *zip.File
	for _, f := range zr.File {
		if f.Name == "xl/sharedStrings.xml" {
			file = f
			break
		}
	}
	if file == nil {
		return nil, fmt.Errorf("sharedStrings.xml not found")
	}

	rc, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	var sst xlsxSST
	if err := xml.NewDecoder(rc).Decode(&sst); err != nil {
		return nil, err
	}

	values := make([]string, 0, len(sst.SI))
	for _, si := range sst.SI {
		values = append(values, si.text())
	}
	return values, nil
}

// xlsxWorksheet represents the worksheet XML structure.
type xlsxWorksheet struct {
	SheetData xlsxSheetData `xml:"sheetData"`
}

type xlsxSheetData struct {
	Rows []xlsxRow `xml:"row"`
}

type xlsxRow struct {
	Cells []xlsxCell `xml:"c"`
}

type xlsxCell struct {
	Ref    string  `xml:"r,attr"`
	Type   string  `xml:"t,attr"`
	Value  string  `xml:"v"`
	Inline *xlsxSI `xml:"is"`
}

// xlsxColumn returns the one-based column of an A1 reference, or zero for
// missing or invalid references. An Excel sheet spans A1 through XFD1048576.
func xlsxColumn(ref string) int {
	column, i := 0, 0
	for i < len(ref) && ref[i] >= 'A' && ref[i] <= 'Z' {
		column = column*26 + int(ref[i]-'A') + 1
		if column > 16384 {
			return 0
		}
		i++
	}
	if column == 0 || i == len(ref) || ref[i] == '0' {
		return 0
	}
	if row, err := strconv.ParseUint(ref[i:], 10, 32); err != nil || row > 1048576 {
		return 0
	}
	return column
}

// Match expanded names: a namespace declaration such as xmlns:name is
// not the sheet's unqualified name attribute.
type xlsxAttrs []xml.Attr

func (attrs xlsxAttrs) get(space, local string) string {
	for _, attr := range attrs {
		if attr.Name.Space == space && attr.Name.Local == local {
			return attr.Value
		}
	}
	return ""
}

// firstWorksheet resolves the display name and part together. Reordering tabs
// does not rename the parts. For minimal or incomplete archives, keep reading
// sheet1.xml under its original default label.
func firstWorksheet(z *zip.Reader) (*zip.File, string) {
	const (
		transitional = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
		strict       = "http://purl.oclc.org/ooxml/spreadsheetml/main"
		rel          = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
		strictRel    = "http://purl.oclc.org/ooxml/officeDocument/relationships"
	)
	files := make(map[string]*zip.File, len(z.File))
	for _, f := range z.File {
		files[f.Name] = f
	}
	fallback := files["xl/worksheets/sheet1.xml"]
	var book struct {
		XMLName xml.Name `xml:"workbook"`
		Sheets  *struct {
			XMLName xml.Name
			Items   []struct {
				XMLName xml.Name
				Attrs   xlsxAttrs `xml:",any,attr"`
			} `xml:"sheet"`
		} `xml:"sheets"`
	}
	var links struct {
		XMLName xml.Name `xml:"http://schemas.openxmlformats.org/package/2006/relationships Relationships"`
		Items   []struct {
			Attrs xlsxAttrs `xml:",any,attr"`
		} `xml:"http://schemas.openxmlformats.org/package/2006/relationships Relationship"`
	}
	if !decodeOfficePart(z, "xl/workbook.xml", &book) || book.Sheets == nil ||
		!decodeOfficePart(z, "xl/_rels/workbook.xml.rels", &links) {
		return fallback, "Sheet1"
	}
	ns := book.XMLName.Space
	if (ns != transitional && ns != strict) || book.Sheets.XMLName.Space != ns {
		return fallback, "Sheet1"
	}
	byID := make(map[string]xlsxAttrs, len(links.Items))
	for _, link := range links.Items {
		byID[link.Attrs.get("", "Id")] = link.Attrs
	}
	for _, sheet := range book.Sheets.Items {
		name := sheet.Attrs.get("", "name")
		id := sheet.Attrs.get(rel, "id")
		if id == "" {
			id = sheet.Attrs.get(strictRel, "id")
		}
		link, ok := byID[id]
		if sheet.XMLName.Space != ns || name == "" || id == "" || !ok || link.get("", "TargetMode") == "External" {
			return fallback, "Sheet1"
		}
		switch link.get("", "Type") {
		case rel + "/chartsheet", strictRel + "/chartsheet", rel + "/dialogsheet", strictRel + "/dialogsheet":
			continue
		case rel + "/worksheet", strictRel + "/worksheet":
			target := link.get("", "Target")
			if !path.IsAbs(target) {
				target = path.Join("xl", target)
			}
			if f := files[strings.TrimPrefix(path.Clean(target), "/")]; f != nil {
				return f, name
			}
		}
		return fallback, "Sheet1"
	}
	return nil, ""
}

// readSheet converts rows from a worksheet part to tab-separated text.
func readSheet(file *zip.File, sharedStrings []string) (string, error) {
	rc, err := file.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	var ws xlsxWorksheet
	if err := xml.NewDecoder(rc).Decode(&ws); err != nil {
		return "", err
	}

	var sb strings.Builder
	for _, row := range ws.SheetData.Rows {
		column, written := 0, 0
		for _, cell := range row.Cells {
			val := cell.Value
			if cell.Type == "inlineStr" && cell.Inline != nil {
				val = cell.Inline.text()
			} else if cell.Type == "s" && sharedStrings != nil {
				idx := 0
				for _, ch := range val {
					idx = idx*10 + int(ch-'0')
				}
				if idx >= 0 && idx < len(sharedStrings) {
					val = sharedStrings[idx]
				}
			}
			// Missing or out-of-order references keep their sequential position.
			column = max(column+1, xlsxColumn(cell.Ref))
			if written > 0 {
				sb.WriteByte('\t')
			}
			written++
			// Fill gaps only when a value needs them. A styled blank at the
			// far end of a row should not add thousands of trailing tabs.
			if val != "" && column > written {
				sb.WriteString(strings.Repeat("\t", column-written))
				written = column
			}
			sb.WriteString(val)
		}
		sb.WriteString("\n")
	}
	return sb.String(), nil
}
