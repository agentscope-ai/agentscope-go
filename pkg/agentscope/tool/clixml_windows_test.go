//go:build windows

package tool

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func encodedPowerShell(t *testing.T, script string) string {
	t.Helper()
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("Windows PowerShell is unavailable")
	}
	units := utf16.Encode([]rune(script))
	data := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(data[i*2:], unit)
	}
	return "powershell.exe -NoLogo -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(data)
}

func TestPowerShellCLIXMLBuffered(t *testing.T) {
	cmd := encodedPowerShell(t, `Write-Output 'before'; Write-Error 'synthetic failure'; Write-Output 'after'`)
	response, err := BashTool().Execute(context.Background(), map[string]any{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal([]byte(getResponseText(response)), &result); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"before", "synthetic failure", "after"} {
		if !strings.Contains(result.Output, want) {
			t.Fatalf("output missing %q: %q", want, result.Output)
		}
	}
	if strings.Contains(result.Output, "#< CLIXML") || strings.Contains(result.Output, "<Objs ") {
		t.Fatalf("CLIXML escaped into buffered output: %q", result.Output)
	}
}

func TestPowerShellCLIXMLStreaming(t *testing.T) {
	cmd := encodedPowerShell(t, `Write-Output 'before'; Write-Error 'synthetic failure'; Write-Output 'after'`)
	stream, err := BashTool().(StreamingTool).ExecuteStream(context.Background(), map[string]any{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	var deltas strings.Builder
	var final string
	for chunk := range stream {
		for _, block := range chunk.Content {
			text, ok := block.(message.TextBlock)
			if !ok {
				t.Fatalf("unexpected content block: %T", block)
			}
			if chunk.IsFinal {
				final = text.Text
			} else {
				deltas.WriteString(text.Text)
			}
		}
	}
	var result struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal([]byte(final), &result); err != nil {
		t.Fatal(err)
	}
	if result.Output != deltas.String() {
		t.Fatalf("final output differs from streamed output: %q vs %q", result.Output, deltas.String())
	}
	for _, want := range []string{"before", "synthetic failure", "after"} {
		if !strings.Contains(result.Output, want) {
			t.Fatalf("output missing %q: %q", want, result.Output)
		}
	}
	if strings.Contains(result.Output, "#< CLIXML") || strings.Contains(result.Output, "<Objs ") {
		t.Fatalf("CLIXML escaped into streamed output: %q", result.Output)
	}
}

type fixedCLIXMLBackend struct {
	recordingBackend
	stdout, stderr string
}

func (b *fixedCLIXMLBackend) ExecShell(context.Context, string, time.Duration) (*ExecResult, error) {
	return &ExecResult{Stdout: b.stdout, Stderr: b.stderr}, nil
}

func TestPowerShellCLIXMLBackendPreservesRawLimitAndBoundaries(t *testing.T) {
	valid := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">error</S></Objs>`
	t.Run("truncated envelope remains raw", func(t *testing.T) {
		backend := &fixedCLIXMLBackend{stdout: valid, stderr: "must not appear"}
		response, err := BashTool(WithMaxOutputBytes(20)).Execute(WithBackend(context.Background(), backend), map[string]any{"command": "ignored"})
		if err != nil {
			t.Fatal(err)
		}
		text := getResponseText(response)
		if !strings.Contains(text, "[output truncated: ") || !strings.HasSuffix(text, valid[:20]) || strings.Contains(text, backend.stderr) {
			t.Fatalf("raw boundary changed: %q", text)
		}
	})
	t.Run("do not join separate streams into envelope", func(t *testing.T) {
		at := strings.Index(valid, "Objs") + 2
		backend := &fixedCLIXMLBackend{stdout: valid[:at], stderr: valid[at:]}
		response, err := BashTool().Execute(WithBackend(context.Background(), backend), map[string]any{"command": "ignored"})
		if err != nil {
			t.Fatal(err)
		}
		if text := getResponseText(response); text != valid {
			t.Fatalf("separate streams changed: %q", text)
		}
	})
	t.Run("decoded streams retain ordering", func(t *testing.T) {
		backend := &fixedCLIXMLBackend{stdout: "ordinary\n", stderr: valid}
		response, err := BashTool().Execute(WithBackend(context.Background(), backend), map[string]any{"command": "ignored"})
		if err != nil {
			t.Fatal(err)
		}
		if text := getResponseText(response); text != "ordinary\nerror" {
			t.Fatalf("unexpected output: %q", text)
		}
	})
}

func TestPowerShellCLIXMLSessionFlushesBeforeSentinel(t *testing.T) {
	t.Run("incomplete document", func(t *testing.T) {
		cur := &runningShellCmd{token: "unit", buf: newHeadTailBuffer(1000), done: make(chan struct{})}
		session := &shellSession{current: cur}
		session.handleLine("before")
		session.handleLine("#< CLIXML")
		session.handleLine("<Objs")
		session.handleLine("__ASG_SHELL_DONE_unit_0__")
		select {
		case <-cur.done:
		default:
			t.Fatal("sentinel did not complete command")
		}
		if got, want := cur.buf.String(), "before\n#< CLIXML\n<Objs\n"; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
	t.Run("pending respects view shrink", func(t *testing.T) {
		cur := &runningShellCmd{token: "unit", buf: newHeadTailBuffer(64), done: make(chan struct{})}
		session := &shellSession{id: "unit", current: cur}
		session.handleLine("#< CLIXML")
		session.handleLine("<Objs")
		if cur.decoder == nil || len(cur.decoder.pending) == 0 {
			t.Fatal("expected pending envelope")
		}
		_, err := session.writeStdin(context.Background(), "", time.Millisecond, 8)
		if err != nil {
			t.Fatal(err)
		}
		if len(cur.decoder.pending) != 0 {
			t.Fatal("shrinking the view must flush pending bytes")
		}
	})
}

func TestPowerShellCLIXMLSessionShrinkPreservesRejectedEnvelope(t *testing.T) {
	cur := &runningShellCmd{token: "unit", buf: newHeadTailBuffer(4096), done: make(chan struct{})}
	session := &shellSession{id: "unit", current: cur}
	outer := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">OUTER`
	inner := "#< CLIXML\n" + `<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><S S="Error">INNER</S></Objs>`
	suffix := `</S></Objs>`
	session.handlePartial([]byte(outer))
	if _, err := session.writeStdin(context.Background(), "", time.Millisecond, 8); err != nil {
		t.Fatal(err)
	}
	if _, err := session.writeStdin(context.Background(), "", time.Millisecond, 4096); err != nil {
		t.Fatal(err)
	}
	session.handlePartial([]byte(inner + suffix))
	session.handleLine("__ASG_SHELL_DONE_unit_0__")
	if got, want := cur.buf.String(), outer+inner+suffix; got != want {
		t.Fatalf("got %q, want original %q", got, want)
	}
}

func TestPowerShellCLIXMLSessionConcurrentPolling(t *testing.T) {
	cur := &runningShellCmd{token: "unit", buf: newHeadTailBuffer(4096), done: make(chan struct{})}
	session := &shellSession{id: "unit", current: cur}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 100 {
			session.handlePartial([]byte("ordinary output\n"))
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 100 {
			size := 256
			if i%2 == 0 {
				size = 4096
			}
			if _, err := session.writeStdin(context.Background(), "", time.Microsecond, size); err != nil {
				t.Errorf("poll: %v", err)
				return
			}
		}
	}()
	wg.Wait()
	session.handleLine("__ASG_SHELL_DONE_unit_0__")
	select {
	case <-cur.done:
	default:
		t.Fatal("command did not complete")
	}
}

func TestPowerShellCLIXMLSessionEOFAndCommandIsolation(t *testing.T) {
	first := &runningShellCmd{token: "one", buf: newHeadTailBuffer(4096), done: make(chan struct{})}
	session := &shellSession{id: "unit", current: first, cmd: &exec.Cmd{}, readerDone: make(chan struct{})}
	raw := "#< CLIXML\n<Objs"
	session.readLoop(strings.NewReader(raw))
	if got := first.buf.String(); !strings.HasPrefix(got, raw) || !strings.Contains(got, "shell session terminated") {
		t.Fatalf("EOF lost pending output: %q", got)
	}
	select {
	case <-first.done:
	default:
		t.Fatal("EOF did not finish command")
	}

	second := &runningShellCmd{token: "two", buf: newHeadTailBuffer(4096), done: make(chan struct{})}
	fresh := &shellSession{id: "unit2", current: second}
	fresh.handleLine("normal output")
	fresh.handleLine("__ASG_SHELL_DONE_two_0__")
	if got := second.buf.String(); got != "normal output\n" {
		t.Fatalf("state leaked into next command: %q", got)
	}
}
