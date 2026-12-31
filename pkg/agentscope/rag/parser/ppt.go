package parser

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/rag"
)

// PPTParser parses .pptx files (Office Open XML Presentation) into Document chunks.
// It extracts text from <a:t> tags in each slide's XML.
type PPTParser struct {
	Cfg ChunkConfig
}

// NewPPTParser creates a PPTParser with the given chunk configuration.
func NewPPTParser(cfg ChunkConfig) *PPTParser {
	return &PPTParser{Cfg: cfg}
}

// SupportedExtensions returns the file extensions this parser handles.
func (p *PPTParser) SupportedExtensions() []string {
	return []string{".pptx"}
}

// Parse reads a .pptx file from r, extracts slide text, and returns Document chunks.
func (p *PPTParser) Parse(_ context.Context, r io.Reader, filename string) ([]rag.Document, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("ppt parser: read failed: %w", err)
	}

	zipReader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("ppt parser: invalid zip archive: %w", err)
	}

	slides := presentationSlides(zipReader)
	if slides == nil {
		// Minimal archives may contain only the slide parts.
		slides = numberedSlides(zipReader)
		if len(slides) == 0 {
			return nil, fmt.Errorf("ppt parser: no slides found in archive")
		}
	}

	var docs []rag.Document
	chunkIdx := 0
	for _, slide := range slides {
		text, err := extractSlideText(slide.file)
		if err != nil {
			continue
		}
		if strings.TrimSpace(text) == "" {
			continue
		}

		chunks := ChunkText(text, p.Cfg)
		for _, chunk := range chunks {
			docs = append(docs, rag.Document{
				ID:      fmt.Sprintf("%s_slide%d_chunk_%d", filename, slide.number, chunkIdx),
				Content: chunk,
				Meta: map[string]any{
					"filename":     filename,
					"slide_number": slide.number,
					"chunk_index":  chunkIdx,
				},
			})
			chunkIdx++
		}
	}

	if len(docs) == 0 {
		return nil, nil
	}
	return docs, nil
}

type pptSlide struct {
	number int
	file   *zip.File
}

func numberedSlides(zipReader *zip.Reader) []pptSlide {
	var slides []pptSlide
	for _, f := range zipReader.File {
		if strings.HasPrefix(f.Name, "ppt/slides/slide") && strings.HasSuffix(f.Name, ".xml") {
			// Extract slide number from filename
			numStr := f.Name[len("ppt/slides/slide") : len(f.Name)-len(".xml")]
			num, err := strconv.Atoi(numStr)
			if err != nil {
				continue
			}
			slides = append(slides, pptSlide{number: num, file: f})
		}
	}

	sort.Slice(slides, func(i, j int) bool {
		return slides[i].number < slides[j].number
	})

	return slides
}

// presentationSlides resolves the deck order, which can change independently
// of part names. Return nil for incomplete metadata so the caller can fall
// back for the entire deck without mixing two numbering schemes.
func presentationSlides(z *zip.Reader) []pptSlide {
	const (
		transitional = "http://schemas.openxmlformats.org/presentationml/2006/main"
		strict       = "http://purl.oclc.org/ooxml/presentationml/main"
		rel          = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
		strictRel    = "http://purl.oclc.org/ooxml/officeDocument/relationships"
	)
	var deck struct {
		XMLName xml.Name `xml:"presentation"`
		List    *struct {
			XMLName xml.Name
			Slides  []struct {
				XMLName xml.Name
				Attrs   []xml.Attr `xml:",any,attr"`
			} `xml:"sldId"`
		} `xml:"sldIdLst"`
	}
	if !decodeOfficePart(z, "ppt/presentation.xml", &deck) || deck.List == nil {
		return nil
	}
	ns := deck.XMLName.Space
	if (ns != transitional && ns != strict) || deck.List.XMLName.Space != ns {
		return nil
	}
	slides := make([]pptSlide, 0, len(deck.List.Slides))
	if len(deck.List.Slides) == 0 {
		return slides
	}

	var links struct {
		XMLName xml.Name `xml:"http://schemas.openxmlformats.org/package/2006/relationships Relationships"`
		Items   []struct {
			ID     string `xml:"Id,attr"`
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
			Mode   string `xml:"TargetMode,attr"`
		} `xml:"http://schemas.openxmlformats.org/package/2006/relationships Relationship"`
	}
	if !decodeOfficePart(z, "ppt/_rels/presentation.xml.rels", &links) {
		return nil
	}
	files := make(map[string]*zip.File, len(z.File))
	for _, f := range z.File {
		files[f.Name] = f
	}
	targets := make(map[string]*zip.File)
	for _, link := range links.Items {
		if link.Type != rel+"/slide" && link.Type != strictRel+"/slide" || link.Mode == "External" {
			continue
		}
		name := link.Target
		if !path.IsAbs(name) {
			name = path.Join("ppt", name)
		}
		targets[link.ID] = files[strings.TrimPrefix(path.Clean(name), "/")]
	}
	for i, slide := range deck.List.Slides {
		var id string
		for _, attr := range slide.Attrs {
			if attr.Name.Local == "id" && (attr.Name.Space == rel || attr.Name.Space == strictRel) {
				id = attr.Value
				break
			}
		}
		if slide.XMLName.Space != ns || id == "" || targets[id] == nil {
			return nil
		}
		slides = append(slides, pptSlide{number: i + 1, file: targets[id]})
	}
	return slides
}

func decodeOfficePart(z *zip.Reader, name string, dst any) bool {
	f, err := z.Open(name)
	if err != nil {
		return false
	}
	err = xml.NewDecoder(f).Decode(dst)
	return f.Close() == nil && err == nil
}

// extractSlideText reads a slide XML file and extracts all text from <a:t> elements.
func extractSlideText(f *zip.File) (string, error) {
	const (
		transitionalNS = "http://schemas.openxmlformats.org/drawingml/2006/main"
		strictNS       = "http://purl.oclc.org/ooxml/drawingml/main"
	)
	isDrawingNamespace := func(space string) bool {
		return space == transitionalNS || space == strictNS
	}
	rc, err := f.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	var sb strings.Builder
	decoder := xml.NewDecoder(rc)
	inText := false

	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}

		switch t := tok.(type) {
		case xml.StartElement:
			// <a:t> contains the actual text
			if t.Name.Local == "t" && isDrawingNamespace(t.Name.Space) {
				inText = true
			}
		case xml.EndElement:
			if t.Name.Local == "t" && isDrawingNamespace(t.Name.Space) {
				inText = false
				sb.WriteString(" ")
			}
			// Add newline at paragraph end
			if t.Name.Local == "p" && isDrawingNamespace(t.Name.Space) {
				sb.WriteString("\n")
			}
		case xml.CharData:
			if inText {
				sb.Write(t)
			}
		}
	}
	return sb.String(), nil
}
