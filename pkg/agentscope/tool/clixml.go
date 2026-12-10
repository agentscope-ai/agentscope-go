package tool

import (
	"bytes"
	"encoding/xml"
	"io"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const clixmlNamespace = "http://schemas.microsoft.com/powershell/2004/04"
const clixmlMaxPending = 1024 * 1024

var clixmlANSI = regexp.MustCompile(`\x1b\[[0-9;?]*[\x20-\x2f]*[\x40-\x7e]`)

// utf8StreamEmitter holds at most an incomplete final rune between writes, so
// independently serialized stream chunks do not corrupt valid UTF-8.
type utf8StreamEmitter struct {
	tail string
	emit func(string)
}

func (w *utf8StreamEmitter) write(s string) {
	if w.tail != "" {
		s = w.tail + s
		w.tail = ""
	}
	if s == "" {
		return
	}
	start := len(s) - 1
	for start > 0 && len(s)-start < utf8.UTFMax && !utf8.RuneStart(s[start]) {
		start--
	}
	if !utf8.FullRuneInString(s[start:]) {
		w.tail = s[start:]
		s = s[:start]
	}
	if s != "" {
		w.emit(s)
	}
}

func (w *utf8StreamEmitter) flush() {
	if w.tail != "" {
		w.emit(w.tail)
		w.tail = ""
	}
}

// clixmlDecoder keeps incomplete envelopes separate from emitted output. A
// candidate is never discarded unless its complete XML structure is accepted.
type clixmlDecoder struct {
	enabled        bool
	passthrough    bool
	unbufferedHash bool
	pending        []byte
	state          int // 0: marker, 1: root, 2: XML
	search         int
	root           int
	pos            int
	mode           int // 0: text, 1: tag prefix, 2: tag, 3: comment, 4: CDATA, 5: PI
	tag            int
	quote          byte
	depth          int
}

func newCLIXMLDecoder() *clixmlDecoder {
	return &clixmlDecoder{enabled: runtime.GOOS == "windows"}
}

func (d *clixmlDecoder) reset() {
	d.pending = nil
	d.state, d.search, d.root, d.pos, d.mode, d.tag, d.depth = 0, 0, 0, 0, 0, 0, 0
	d.quote = 0
	d.passthrough = false
	d.unbufferedHash = false
}

func (d *clixmlDecoder) flush(emit func(string)) {
	if len(d.pending) != 0 {
		emit(string(d.pending))
	}
	d.reset()
}

// feed accepts scanner-normalized text or shell-session text. limit returns
// the currently available logical bytes for an incomplete envelope. It is
// evaluated after any emitted prefix so callers can account for that output.
func (d *clixmlDecoder) feed(text string, emit func(string), limit func() int) {
	if !d.enabled || d.passthrough {
		emit(text)
		return
	}
	var ready strings.Builder
	flushReady := func() {
		if ready.Len() > 0 {
			emit(ready.String())
			ready.Reset()
		}
	}
	markers := []string{"#< CLIXML\n", "#< CLIXML\r\n"}
	for i := 0; i < len(text); i++ {
		if d.passthrough {
			flushReady()
			emit(text[i:])
			return
		}
		ch := text[i]
		if d.unbufferedHash {
			d.unbufferedHash = false
			if ch == '<' {
				ready.WriteByte(ch)
				d.passthrough = true
				continue
			}
		}
		if d.state == 0 && len(d.pending) == 0 && ch != '#' {
			next := strings.IndexByte(text[i:], '#')
			if next < 0 {
				next = len(text) - i
			}
			span := text[i : i+next]
			for len(span) > 0 {
				if ready.Len() >= 4096 || limit()-ready.Len() <= 0 {
					flushReady()
				}
				allowance := min(4096-ready.Len(), limit()-ready.Len())
				if allowance <= 0 {
					emit(span)
					break
				}
				n := min(len(span), allowance)
				// ToolChunk text is serialized independently. Avoid splitting a
				// UTF-8 character across chunks when the input contains it whole.
				for n > 0 && n < len(span) && !utf8.RuneStart(span[n]) {
					n--
				}
				if n == 0 {
					if ready.Len() > 0 {
						flushReady()
						continue
					}
					_, n = utf8.DecodeRuneInString(span)
					emit(span[:n])
					span = span[n:]
					continue
				}
				ready.WriteString(span[:n])
				span = span[n:]
			}
			i += next - 1
			continue
		}
		if ready.Len() >= 4096 {
			flushReady()
		}
		allowance := limit() - ready.Len()
		if allowance > clixmlMaxPending {
			allowance = clixmlMaxPending
		}
		if len(d.pending)+1 > allowance {
			inEnvelope := d.state != 0 || len(d.pending) > 1 || (len(d.pending) == 1 && ch == '<')
			ordinaryHash := d.state == 0 && ch == '#' && !inEnvelope
			ready.Write(d.pending)
			ready.WriteByte(ch)
			d.reset()
			d.passthrough = inEnvelope
			d.unbufferedHash = ordinaryHash
			continue
		}
		d.pending = append(d.pending, ch)
		if d.state == 0 {
			for len(d.pending) > 0 {
				prefix := false
				for _, marker := range markers {
					if strings.HasPrefix(marker, string(d.pending)) {
						prefix = true
						if string(d.pending) == marker {
							d.state = 1
							d.search = len(d.pending)
						}
						break
					}
				}
				if prefix {
					break
				}
				ready.WriteByte(d.pending[0])
				d.pending = d.pending[1:]
			}
			continue
		}
		if d.state == 1 {
			for d.search < len(d.pending) {
				tail := d.pending[d.search:]
				if tail[0] != '<' {
					d.search++
					continue
				}
				root := []byte("<Objs")
				if len(tail) < len(root) && bytes.Equal(tail, root[:len(tail)]) {
					break
				}
				if len(tail) >= len(root) && bytes.Equal(tail[:len(root)], root) {
					if len(tail) == len(root) {
						break
					}
					next := tail[len(root)]
					if next == '>' || next == '/' || next == ' ' || next == '\t' || next == '\r' || next == '\n' {
						d.root, d.pos, d.state = d.search, d.search, 2
						break
					}
				}
				d.search++
			}
		}
		if d.state == 2 {
			done, invalid := d.scanXML()
			if done || invalid {
				var output string
				ok, safeBoundary := false, false
				if done {
					output, ok = decodeCLIXMLDocument(d.pending[d.root:])
					if !ok {
						safeBoundary = completeCLIXMLSyntax(d.pending[d.root:])
					}
				}
				if ok {
					headerEnd := bytes.IndexByte(d.pending, '\n') + 1
					ready.Write(d.pending[headerEnd:d.root])
					ready.WriteString(output)
				} else {
					ready.Write(d.pending)
				}
				d.reset()
				if invalid || (done && !ok && !safeBoundary) {
					d.passthrough = true
				}
			}
		}
	}
	flushReady()
}

// scanXML recognizes markup boundaries in one pass. XML validity and record
// semantics are checked separately after the root closing tag is encountered.
func (d *clixmlDecoder) scanXML() (bool, bool) {
	for d.pos < len(d.pending) {
		ch := d.pending[d.pos]
		switch d.mode {
		case 0:
			if ch == '<' {
				d.tag, d.mode = d.pos, 1
			}
		case 1:
			token := string(d.pending[d.tag : d.pos+1])
			switch {
			case token == "<!--":
				d.mode = 3
			case token == "<![CDATA[":
				d.mode = 4
			case token == "<?":
				d.mode = 5
			case isPartialXMLToken(token, "<!--"), isPartialXMLToken(token, "<![CDATA["):
			case strings.HasPrefix(token, "<!"):
				return false, true
			default:
				d.mode = 2
				if ch == '\'' || ch == '"' {
					d.quote = ch
				}
				if ch == '>' {
					if d.endTag() {
						return true, false
					}
				}
			}
		case 2:
			if d.quote != 0 {
				if ch == d.quote {
					d.quote = 0
				}
			} else if ch == '\'' || ch == '"' {
				d.quote = ch
			} else if ch == '>' {
				if d.endTag() {
					return true, false
				}
			}
		case 3:
			if d.pos >= 2 && string(d.pending[d.pos-2:d.pos+1]) == "-->" {
				d.mode = 0
			}
		case 4:
			if d.pos >= 2 && string(d.pending[d.pos-2:d.pos+1]) == "]]>" {
				d.mode = 0
			}
		case 5:
			if d.pos >= 1 && string(d.pending[d.pos-1:d.pos+1]) == "?>" {
				d.mode = 0
			}
		}
		d.pos++
	}
	return false, false
}

func isPartialXMLToken(token, complete string) bool {
	return len(token) <= len(complete) && complete[:len(token)] == token
}

func (d *clixmlDecoder) endTag() bool {
	token := bytes.TrimSpace(d.pending[d.tag+1 : d.pos])
	if len(token) > 0 && token[0] == '/' {
		d.depth--
	} else if len(token) > 0 && token[len(token)-1] != '/' {
		d.depth++
	}
	d.mode = 0
	return d.depth == 0
}

func clixmlStream(attrs []xml.Attr) string {
	for _, attr := range attrs {
		if attr.Name.Space == "" && attr.Name.Local == "S" {
			return strings.ToLower(attr.Value)
		}
	}
	return ""
}

// completeCLIXMLSyntax verifies a rejected candidate really ended at a
// well-formed XML boundary before allowing later markers to be considered.
func completeCLIXMLSyntax(data []byte) bool {
	dec := xml.NewDecoder(bytes.NewReader(data))
	token, err := dec.Token()
	start, ok := token.(xml.StartElement)
	if err != nil || !ok || start.Name.Space != clixmlNamespace || start.Name.Local != "Objs" {
		return false
	}
	if err := dec.Skip(); err != nil {
		return false
	}
	_, err = dec.Token()
	return err == io.EOF
}

func validCLIXMLAttrs(attrs []xml.Attr, allowed ...string) bool {
	seen := make(map[string]bool, len(attrs))
	for _, attr := range attrs {
		if attr.Name.Space != "" || seen[attr.Name.Local] {
			return false
		}
		seen[attr.Name.Local] = true
		valid := false
		for _, name := range allowed {
			if attr.Name.Local == name {
				valid = true
				break
			}
		}
		if !valid || (attr.Name.Local == "xmlns" && attr.Value != clixmlNamespace) {
			return false
		}
		if attr.Name.Local == "RefId" {
			if _, err := strconv.ParseUint(attr.Value, 10, 64); err != nil {
				return false
			}
		}
	}
	return true
}

func decodeCLIXMLDocument(data []byte) (string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	first, err := dec.Token()
	root, ok := first.(xml.StartElement)
	if err != nil || !ok || root.Name.Space != clixmlNamespace || root.Name.Local != "Objs" || !validCLIXMLAttrs(root.Attr, "Version", "xmlns") {
		return "", false
	}
	var out strings.Builder
	records := 0
	for {
		token, err := dec.Token()
		if err != nil {
			return "", false
		}
		switch node := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(node)) != "" {
				return "", false
			}
		case xml.StartElement:
			if node.Name.Space != clixmlNamespace {
				return "", false
			}
			stream := clixmlStream(node.Attr)
			if node.Name.Local == "S" && !validCLIXMLAttrs(node.Attr, "S") {
				return "", false
			}
			if node.Name.Local == "Obj" && !validCLIXMLAttrs(node.Attr, "S", "RefId") {
				return "", false
			}
			if node.Name.Local == "Obj" && stream == "progress" {
				if !consumeCLIXMLObject(dec, node, false, nil) {
					return "", false
				}
				records++
				continue
			}
			if stream != "error" && stream != "warning" && stream != "verbose" && stream != "debug" && stream != "information" {
				return "", false
			}
			var value string
			if node.Name.Local == "S" {
				value, ok = readCLIXMLString(dec, node)
			} else if node.Name.Local == "Obj" && stream == "information" {
				ok = consumeCLIXMLObject(dec, node, true, &value)
			} else {
				return "", false
			}
			if !ok {
				return "", false
			}
			value = clixmlANSI.ReplaceAllString(decodePowerShellEscapes(value), "")
			out.WriteString(value)
			if stream != "error" && !strings.HasSuffix(value, "\n") && !strings.HasSuffix(value, "\r") {
				out.WriteByte('\n')
			}
			records++
		case xml.EndElement:
			if node.Name != root.Name || records == 0 {
				return "", false
			}
			if _, err := dec.Token(); err != io.EOF {
				return "", false
			}
			return out.String(), true
		default:
			return "", false
		}
	}
}

func readCLIXMLString(dec *xml.Decoder, start xml.StartElement) (string, bool) {
	var value strings.Builder
	for {
		token, err := dec.Token()
		if err != nil {
			return "", false
		}
		switch node := token.(type) {
		case xml.CharData:
			value.Write([]byte(node))
		case xml.EndElement:
			return value.String(), node.Name == start.Name
		default:
			return "", false
		}
	}
}

func consumeCLIXMLObject(dec *xml.Decoder, start xml.StartElement, information bool, value *string) bool {
	type frame struct {
		name string
		text *strings.Builder
	}
	stack := []frame{{name: start.Name.Local, text: &strings.Builder{}}}
	found := false
	for len(stack) > 0 {
		token, err := dec.Token()
		if err != nil {
			return false
		}
		switch node := token.(type) {
		case xml.StartElement:
			parent := stack[len(stack)-1].name
			if node.Name.Space != clixmlNamespace || !allowedCLIXMLChild(parent, node.Name.Local, information) || !validCLIXMLChildAttrs(parent, node, information) {
				return false
			}
			if information && len(stack) == 1 && node.Name.Local == "ToString" {
				if found {
					return false
				}
				v, ok := readCLIXMLString(dec, node)
				if !ok {
					return false
				}
				*value, found = v, true
				continue
			}
			stack = append(stack, frame{name: node.Name.Local, text: &strings.Builder{}})
		case xml.EndElement:
			current := &stack[len(stack)-1]
			if !validCLIXMLLeaf(current.name, current.text.String()) {
				return false
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			current := &stack[len(stack)-1]
			current.text.WriteString(string(node))
		default:
			return false
		}
	}
	return !information || found
}

func validCLIXMLLeaf(name, text string) bool {
	text = strings.TrimSpace(text)
	switch name {
	case "Obj", "TN", "MS", "Props", "PR", "Nil", "Ref", "TNRef":
		return text == ""
	case "I64":
		_, err := strconv.ParseInt(text, 10, 64)
		return err == nil
	case "I32", "AI", "PI", "PC", "SR":
		_, err := strconv.ParseInt(text, 10, 32)
		return err == nil
	case "U32":
		_, err := strconv.ParseUint(text, 10, 32)
		return err == nil
	case "B":
		return text == "true" || text == "false"
	case "DT":
		_, err := time.Parse(time.RFC3339Nano, text)
		return err == nil
	default:
		return true
	}
}

func allowedCLIXMLChild(parent, child string, information bool) bool {
	if information {
		// Information objects with additional metadata are left intact.
		return parent == "Obj" && child == "ToString"
	}
	switch parent {
	case "Obj":
		return child == "TN" || child == "TNRef" || child == "MS"
	case "TN":
		return child == "T"
	case "MS":
		return child == "I64" || child == "PR"
	case "PR":
		return child == "AV" || child == "AI" || child == "Nil" || child == "PI" || child == "PC" || child == "T" || child == "SR" || child == "SD"
	default:
		return false
	}
}

func validCLIXMLChildAttrs(parent string, child xml.StartElement, information bool) bool {
	if information {
		return validCLIXMLAttrs(child.Attr)
	}
	switch {
	case parent == "Obj" && (child.Name.Local == "TN" || child.Name.Local == "TNRef"):
		return validCLIXMLAttrs(child.Attr, "RefId")
	case parent == "MS" && child.Name.Local == "I64":
		return len(child.Attr) == 1 && child.Attr[0].Name.Local == "N" && child.Attr[0].Value == "SourceId" && validCLIXMLAttrs(child.Attr, "N")
	case parent == "MS" && child.Name.Local == "PR":
		return len(child.Attr) == 1 && child.Attr[0].Name.Local == "N" && child.Attr[0].Value == "Record" && validCLIXMLAttrs(child.Attr, "N")
	default:
		return validCLIXMLAttrs(child.Attr)
	}
}

func decodePowerShellEscapes(s string) string {
	units := make([]uint16, 0, len(s))
	for i := 0; i < len(s); {
		if i+7 <= len(s) && s[i] == '_' && (s[i+1] == 'x' || s[i+1] == 'X') && s[i+6] == '_' {
			if n, err := strconv.ParseUint(s[i+2:i+6], 16, 16); err == nil {
				units = append(units, uint16(n))
				i += 7
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		units = append(units, utf16.Encode([]rune{r})...)
		i += size
	}
	return string(utf16.Decode(units))
}

func decodeCapturedCLIXML(text string) string {
	decoder := newCLIXMLDecoder()
	var result strings.Builder
	emit := func(s string) { result.WriteString(s) }
	decoder.feed(text, emit, func() int { return clixmlMaxPending })
	decoder.flush(emit)
	return result.String()
}
