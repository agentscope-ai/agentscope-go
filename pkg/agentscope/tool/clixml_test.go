package tool

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPowerShellCLIXMLStreamChunksPreserveUTF8(t *testing.T) {
	for _, input := range []string{
		strings.Repeat("a", 4095) + "😀中文\n",
		strings.Repeat("a", 4094) + "#😀中文\n",
		"#< CLIXML\n<Objs xmlns=\"" + clixmlNamespace + "\">" + strings.Repeat("a", 32) + "😀中文\n",
	} {
		decoder := &clixmlDecoder{enabled: true}
		var output strings.Builder
		emit := func(s string) {
			if !utf8.ValidString(s) {
				t.Error("invalid UTF-8 chunk")
			}
			b, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var decoded string
			if err := json.Unmarshal(b, &decoded); err != nil {
				t.Fatal(err)
			}
			output.WriteString(decoded)
		}
		stream := &utf8StreamEmitter{emit: emit}
		budget := clixmlMaxPending
		if strings.HasPrefix(input, "#< CLIXML") {
			budget = len(input) - len("😀中文\n")
		}
		decoder.feed(input, stream.write, func() int { return budget })
		decoder.flush(stream.write)
		stream.flush()
		if output.String() != input {
			t.Fatal("JSON stream changed output")
		}
	}
}

func decodeFixtureChunks(parts []string, budget int) string {
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	emit := func(s string) { output.WriteString(s) }
	for _, part := range parts {
		decoder.feed(part, emit, func() int { return budget })
	}
	decoder.flush(emit)
	return output.String()
}

func TestPowerShellCLIXMLRealFixturesAndSplits(t *testing.T) {
	for _, name := range []string{"powershell51.xml.txt", "powershell7.xml.txt"} {
		raw, err := os.ReadFile("testdata/clixml/" + name)
		if err != nil {
			t.Fatal(err)
		}
		input := "before\n" + string(raw) + "after\n"
		result := decodeFixtureChunks([]string{input}, clixmlMaxPending)
		if !strings.Contains(result, "synthetic failure one") || !strings.Contains(result, "synthetic failure two") || !strings.Contains(result, "synthetic warning") || strings.Contains(result, "<Objs ") {
			t.Fatalf("unexpected decoded %s: %q", name, result)
		}
		if !strings.HasPrefix(result, "before\n") || !strings.HasSuffix(result, "after\n") {
			t.Fatalf("surrounding output lost: %q", result)
		}
		for i := range len(input) + 1 {
			got := decodeFixtureChunks([]string{input[:i], input[i:]}, clixmlMaxPending)
			if got != result {
				t.Fatalf("%s split at %d differs", name, i)
			}
		}
	}
}

func TestPowerShellCLIXMLFailOpen(t *testing.T) {
	valid := `#< CLIXML` + "\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">error</S></Objs>`
	cases := []struct {
		name, input string
		budget      int
	}{
		{"ordinary", "before\nafter\n", clixmlMaxPending},
		{"unfinished", "before\n#< CLIXML\n<Objs", clixmlMaxPending},
		{"malformed", `#< CLIXML` + "\n" + `<Objs><S>bad</Objs>`, clixmlMaxPending},
		{"unknown record", `#< CLIXML` + "\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="mystery">hello</S></Objs>`, clixmlMaxPending},
		{"limited", valid, 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var chunks []string
			for i := range len(tc.input) {
				chunks = append(chunks, tc.input[i:i+1])
			}
			if got := decodeFixtureChunks(chunks, tc.budget); got != tc.input {
				t.Fatalf("got %q, want original %q", got, tc.input)
			}
		})
	}
}

func TestPowerShellCLIXMLEscapesAndAdjacentDocuments(t *testing.T) {
	one := `#< CLIXML` + "\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">_xD83D__xDE00_ _x005F_x0041_</S></Objs>`
	input := "prefix\n" + one + "middle\n" + one + "suffix\n"
	want := "prefix\n😀 _x0041_middle\n😀 _x0041_suffix\n"
	if got := decodeFixtureChunks([]string{input}, clixmlMaxPending); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPowerShellCLIXMLCDATAAndSurrogateFallback(t *testing.T) {
	input := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error"><![CDATA[literal </Objs> text]]> _xD800_</S></Objs>`
	want := "literal </Objs> text �"
	var chunks []string
	for i := range len(input) {
		chunks = append(chunks, input[i:i+1])
	}
	if got := decodeFixtureChunks(chunks, clixmlMaxPending); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPowerShellCLIXMLUnexpectedProgressTextPassesThrough(t *testing.T) {
	input := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><Obj S="progress">KEEP_STDOUT</Obj><S S="Error">failure</S></Objs>`
	if got := decodeFixtureChunks([]string{input}, clixmlMaxPending); got != input {
		t.Fatalf("unexpected progress text was lost: %q", got)
	}
}

func TestPowerShellCLIXMLRejectedEnvelopeDoesNotDecodeNestedMarker(t *testing.T) {
	input := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><!bogus>` + "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">INNER</S></Objs></Objs>`
	if got := decodeFixtureChunks([]string{input}, clixmlMaxPending); got != input {
		t.Fatalf("rejected outer envelope changed: %q", got)
	}
}

func TestPowerShellCLIXMLLongPlainTextWithSmallBudget(t *testing.T) {
	input := strings.Repeat("ordinary ", 100000)
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	decoder.feed(input, func(s string) { output.WriteString(s) }, func() int { return 8 })
	decoder.flush(func(s string) { output.WriteString(s) })
	if output.String() != input {
		t.Fatal("ordinary output was lost or changed")
	}
	if len(decoder.pending) != 0 {
		t.Fatal("ordinary output must not remain pending")
	}
}

func TestPowerShellCLIXMLMalformedProgressLeavesPassThrough(t *testing.T) {
	for _, leaf := range []string{`<MS><PR><Nil>KEEP</Nil></PR></MS>`, `<MS><I64 N="SourceId">KEEP</I64></MS>`, `<MS><PR><AI>KEEP</AI></PR></MS>`} {
		input := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><Obj S="progress">` + leaf + `</Obj><S S="Error">failure</S></Objs>`
		if got := decodeFixtureChunks([]string{input}, clixmlMaxPending); got != input {
			t.Fatalf("unexpected %s lost: %q", leaf, got)
		}
	}
}

func TestPowerShellCLIXMLUnknownAttributesPassThrough(t *testing.T) {
	for _, input := range []string{
		"#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error" Unexpected="KEEP_METADATA">failure</S></Objs>`,
		"#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04" Unexpected="KEEP_METADATA"><S S="Error">failure</S></Objs>`,
		"#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error" S="Error">failure</S></Objs>`,
	} {
		if got := decodeFixtureChunks([]string{input}, clixmlMaxPending); got != input {
			t.Fatalf("unknown or duplicate attribute lost: %q", got)
		}
	}
}

func TestPowerShellCLIXMLPlainHashesDoNotFloodStream(t *testing.T) {
	input := strings.Repeat("#", 65536) + "\n"
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	chunks := 0
	emit := func(s string) { chunks++; output.WriteString(s) }
	decoder.feed(input, emit, func() int { return clixmlMaxPending })
	decoder.flush(emit)
	if got := output.String(); got != input {
		t.Fatal("ordinary hashes changed")
	}
	if chunks > 32 {
		t.Fatalf("ordinary line produced %d chunks", chunks)
	}
}

func TestPowerShellCLIXMLPreservesInterleavedPrefix(t *testing.T) {
	input := "prefix\n#< CLIXML\r\nordinary before root\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">failure</S></Objs>` + "suffix\n"
	want := "prefix\nordinary before root\nfailure" + "suffix\n"
	for i := range len(input) + 1 {
		got := decodeFixtureChunks([]string{input[:i], input[i:]}, clixmlMaxPending)
		if got != want {
			t.Fatalf("split %d got %q, want %q", i, got, want)
		}
	}
}

func TestPowerShellCLIXMLUnrecognizedRecordMetadataPassesThrough(t *testing.T) {
	for _, inner := range []string{
		`<Obj S="progress"><MS><PR><AV S="Error">KEEP_STDERR</AV></PR></MS></Obj>`,
		`<Obj S="information"><ToString>visible</ToString><MS><S N="UnknownProperty">KEEP_ME</S></MS></Obj>`,
		`<Obj S="information"><ToString>visible</ToString><MS><I32 N="Source">2147483648</I32></MS></Obj>`,
	} {
		input := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04">` + inner + `<S S="Error">failure</S></Objs>`
		if got := decodeFixtureChunks([]string{input}, clixmlMaxPending); got != input {
			t.Fatalf("unrecognized metadata lost: %q", got)
		}
	}
}

func TestPowerShellCLIXMLCanResumeAfterOrdinaryHashAtZeroBudget(t *testing.T) {
	valid := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">error</S></Objs>`
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	emit := func(s string) { output.WriteString(s) }
	limit := 0
	decoder.feed("ordinary #\n", emit, func() int { return limit })
	limit = clixmlMaxPending
	decoder.feed(valid, emit, func() int { return limit })
	decoder.flush(emit)
	if got, want := output.String(), "ordinary #\nerror"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPowerShellCLIXMLZeroBudgetDoesNotDecodeNestedEnvelope(t *testing.T) {
	input := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04">` + "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">INNER</S></Objs></Objs>`
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	emit := func(s string) { output.WriteString(s) }
	decoder.feed("#<", emit, func() int { return 0 })
	decoder.feed(input[2:], emit, func() int { return clixmlMaxPending })
	decoder.flush(emit)
	if output.String() != input {
		t.Fatalf("rejected envelope changed: %q", output.String())
	}
}

func TestPowerShellCLIXMLMismatchedOuterTagsDoNotDecodeNested(t *testing.T) {
	outer := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error"></Wrong></Wrong>`
	inner := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">INNER</S></Objs>`
	input := outer + inner + `</S></Objs>`
	if got := decodeFixtureChunks([]string{input}, clixmlMaxPending); got != input {
		t.Fatalf("malformed outer envelope changed: %q", got)
	}
}

func TestPowerShellCLIXMLAlternatingHashesDoNotFloodStream(t *testing.T) {
	input := strings.Repeat("a#", 32768) + "\n"
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	chunks := 0
	emit := func(s string) { chunks++; output.WriteString(s) }
	decoder.feed(input, emit, func() int { return clixmlMaxPending })
	decoder.flush(emit)
	if output.String() != input {
		t.Fatal("ordinary output changed")
	}
	if chunks > 32 {
		t.Fatalf("ordinary line produced %d chunks", chunks)
	}
}

func TestPowerShellCLIXMLRepeatedHashPairsDoNotFloodStream(t *testing.T) {
	input := strings.Repeat("a##", 32768) + "\n"
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	chunks := 0
	emit := func(s string) { chunks++; output.WriteString(s) }
	decoder.feed(input, emit, func() int { return clixmlMaxPending })
	decoder.flush(emit)
	if output.String() != input {
		t.Fatal("ordinary output changed")
	}
	if chunks > 32 {
		t.Fatalf("ordinary line produced %d chunks", chunks)
	}
}

func TestPowerShellCLIXMLRepeatedHashTextDoesNotFloodStream(t *testing.T) {
	input := strings.Repeat("#ab", 21845) + "\n"
	decoder := &clixmlDecoder{enabled: true}
	var output strings.Builder
	chunks := 0
	emit := func(s string) { chunks++; output.WriteString(s) }
	decoder.feed(input, emit, func() int { return clixmlMaxPending })
	decoder.flush(emit)
	if output.String() != input {
		t.Fatal("ordinary output changed")
	}
	if chunks > 32 {
		t.Fatalf("ordinary line produced %d chunks", chunks)
	}
}
