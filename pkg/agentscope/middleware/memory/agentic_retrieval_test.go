package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
)

func writeTopicFile(t *testing.T, path, content string, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatal(err)
		}
	}
}

func waitForRetrieval(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

func drainEvents(ch <-chan event.Event) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range ch {
		}
	}()
	return done
}

func TestParseFrontmatter(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"valid", "---\nname: Role\ndescription: when to read\ntype: user\n---\nbody", map[string]string{"name": "Role", "description": "when to read", "type": "user"}},
		{"bom", "\ufeff---\ntype: user\n---\nbody", map[string]string{"type": "user"}},
		{"leading blank lines", "\n\n---\ntype: project\n---\nbody", map[string]string{"type": "project"}},
		{"no frontmatter", "just text\n---\ntype: user\n---", nil},
		{"fence at eof", "---\ntype: user\n---", map[string]string{"type": "user"}},
		{"crlf", "---\r\ntype: user\r\n---\r\nbody", map[string]string{"type": "user"}},
		{"nested ignored", "---\nmeta:\n  nested: x\ntype: user\n---\n", map[string]string{"meta": "", "type": "user"}},
		{"colon in value", "---\ndescription: when: x happens\n---\n", map[string]string{"description": "when: x happens"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseFrontmatter(tc.content)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("expected no fields, got %v", got)
				}
				return
			}
			for key, want := range tc.want {
				if got[key] != want {
					t.Fatalf("field %q: want %q, got %q (all: %v)", key, want, got[key], got)
				}
			}
		})
	}
}

func TestListMemoryFiles_HeadersAndOrder(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	dir := m.MemoryDirPath()
	now := time.Now()
	writeTopicFile(t, filepath.Join(dir, FilenameMemoryMD), "- index\n", now)
	writeTopicFile(t, filepath.Join(dir, "notes.txt"), "not markdown", now)
	writeTopicFile(t, filepath.Join(dir, "user_role.md"), "---\nname: Role\ndescription: when collaborating\ntype: user\n---\nbody\n", now.Add(-2*time.Hour))
	writeTopicFile(t, filepath.Join(dir, "sub", "project.md"), "---\ntype: project\ndescription: when shipping\n---\nbody\n", now)
	writeTopicFile(t, filepath.Join(dir, "plain.md"), "no frontmatter here\n", now.Add(-time.Hour))

	headers, err := m.ListMemoryFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(headers) != 3 {
		t.Fatalf("expected 3 topic files, got %d: %+v", len(headers), headers)
	}
	// Newest first; MEMORY.md and non-md excluded; nested files included.
	if headers[0].Filename != "sub/project.md" || headers[1].Filename != "plain.md" || headers[2].Filename != "user_role.md" {
		t.Fatalf("unexpected order: %v", headers)
	}
	if headers[0].Type != "project" || headers[0].Description != "when shipping" {
		t.Fatalf("frontmatter not parsed: %+v", headers[0])
	}
	if headers[2].Type != "user" || headers[2].Description != "when collaborating" {
		t.Fatalf("frontmatter not parsed: %+v", headers[2])
	}
	if headers[1].Description != "" || headers[1].Type != "" {
		t.Fatalf("file without frontmatter must have empty fields: %+v", headers[1])
	}
}

func TestListMemoryFiles_MaxFilesCap(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{Workdir: workdir, RetrievalMaxFiles: 2})
	if err != nil {
		t.Fatal(err)
	}
	dir := m.MemoryDirPath()
	now := time.Now()
	writeTopicFile(t, filepath.Join(dir, "old.md"), "a", now.Add(-2*time.Hour))
	writeTopicFile(t, filepath.Join(dir, "mid.md"), "b", now.Add(-time.Hour))
	writeTopicFile(t, filepath.Join(dir, "new.md"), "c", now)

	headers, err := m.ListMemoryFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(headers) != 2 || headers[0].Filename != "new.md" || headers[1].Filename != "mid.md" {
		t.Fatalf("cap must keep the newest files: %+v", headers)
	}
}

func TestListMemoryFiles_MissingDir(t *testing.T) {
	m, err := NewAgenticMemory(AgenticMemoryConfig{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	headers, err := m.ListMemoryFiles()
	if err != nil || headers != nil {
		t.Fatalf("missing dir must yield an empty list, got %v, %v", headers, err)
	}
}

func TestRetrieveRelevantFiles_RanksFiltersCaps(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir:              workdir,
		RetrievalMaxSelected: 2,
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			return []string{"b.md", "ghost.md", "b.md", "a.md", "c.md"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := m.MemoryDirPath()
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(dir, "a.md"), "alpha content", time.Time{})
	writeTopicFile(t, filepath.Join(dir, "b.md"), "beta content", time.Time{})
	writeTopicFile(t, filepath.Join(dir, "c.md"), "gamma content", time.Time{})

	files, err := m.RetrieveRelevantFiles(context.Background(), "query")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 ranked files, got %d", len(files))
	}
	if files[0].Header.Filename != "b.md" || files[0].Content != "beta content" {
		t.Fatalf("rank order must follow the selector: %+v", files[0])
	}
	if files[1].Header.Filename != "a.md" {
		t.Fatalf("unknown names and duplicates must be filtered: %+v", files[1])
	}
}

func TestRetrieveRelevantFiles_TruncatesContent(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir:                   workdir,
		RetrievalMaxTokensPerFile: 10,
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			return []string{"big.md"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "big.md"), strings.Repeat("z", 800), time.Time{})

	files, err := m.RetrieveRelevantFiles(context.Background(), "query")
	if err != nil || len(files) != 1 {
		t.Fatalf("expected 1 file, got %d, %v", len(files), err)
	}
	if estimateTokens(files[0].Content) > 10 {
		t.Fatalf("content must respect the per-file budget: %d tokens", estimateTokens(files[0].Content))
	}
}

func TestRetrieveRelevantFiles_SelectorReceivesHeaders(t *testing.T) {
	workdir := t.TempDir()
	var gotQuery string
	var gotHeaders []MemoryFileHeader
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(_ context.Context, query string, headers []MemoryFileHeader) ([]string, error) {
			gotQuery = query
			gotHeaders = headers
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "user_role.md"), "---\ntype: user\ndescription: when collaborating\n---\nbody", time.Time{})

	files, err := m.RetrieveRelevantFiles(context.Background(), "who am I")
	if err != nil || files != nil {
		t.Fatalf("empty selection must yield nil, got %v, %v", files, err)
	}
	if gotQuery != "who am I" || len(gotHeaders) != 1 {
		t.Fatalf("selector must receive query and headers: %q, %+v", gotQuery, gotHeaders)
	}
	if gotHeaders[0].Description != "when collaborating" || gotHeaders[0].Type != "user" {
		t.Fatalf("headers must carry frontmatter: %+v", gotHeaders[0])
	}
}

func TestRetrieveRelevantFiles_ErrorPaths(t *testing.T) {
	boom := errors.New("selector boom")
	cases := []struct {
		name      string
		relevance RelevanceFunc
		wantErr   error
	}{
		{"no relevance func", nil, nil},
		{"selector error", func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			return nil, boom
		}, boom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := NewAgenticMemory(AgenticMemoryConfig{Workdir: t.TempDir(), Relevance: tc.relevance})
			if err != nil {
				t.Fatal(err)
			}
			if err := m.ensureLayout(); err != nil {
				t.Fatal(err)
			}
			writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "a.md"), "content", time.Time{})
			_, err = m.RetrieveRelevantFiles(context.Background(), "query")
			if err == nil {
				t.Fatal("expected error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected wrapped %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestRetrieveRelevantFiles_EmptyDir(t *testing.T) {
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: t.TempDir(),
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			t.Error("selector must not run without topic files")
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	files, err := m.RetrieveRelevantFiles(context.Background(), "query")
	if err != nil || files != nil {
		t.Fatalf("empty store must yield nil, got %v, %v", files, err)
	}
}

func TestFormatMemoryManifest(t *testing.T) {
	modTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	headers := []MemoryFileHeader{
		{Filename: "user_role.md", Type: "user", Description: "when collaborating", ModTime: modTime},
		{Filename: "plain.md"},
	}
	want := "- [user] user_role.md (2026-12-20): when collaborating\n- plain.md (unknown)"
	if got := FormatMemoryManifest(headers); got != want {
		t.Fatalf("manifest mismatch:\nwant %q\ngot  %q", want, got)
	}
}

func TestFormatRetrievalHint(t *testing.T) {
	now := time.Now()
	files := []RetrievedMemoryFile{
		{Header: MemoryFileHeader{Path: "/m/a.md", ModTime: now}, Content: "alpha"},
		{Header: MemoryFileHeader{Path: "/m/b.md", ModTime: now.Add(-24 * time.Hour)}, Content: "beta"},
		{Header: MemoryFileHeader{Path: "/m/c.md", ModTime: now.Add(-72 * time.Hour)}, Content: "gamma"},
		{Header: MemoryFileHeader{Path: "/m/d.md"}, Content: "delta"},
	}
	got := FormatRetrievalHint(files)
	for _, want := range []string{
		"Memory (saved today): /m/a.md:", "Memory (saved yesterday): /m/b.md:",
		"Memory (saved 3 days ago): /m/c.md:", "Memory: /m/d.md:",
		"alpha", "beta", "gamma", "delta", "\n\n---\n\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("hint missing %q:\n%s", want, got)
		}
	}
}

func TestAgenticRetrieval_OnReplyInjectsHintOnceReady(t *testing.T) {
	workdir := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(ctx context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			close(started)
			select {
			case <-release:
				return []string{"user_role.md"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "user_role.md"), "---\ntype: user\n---\nthe user is a data scientist\n", time.Time{})

	replyCh := make(chan event.Event, 1)
	replyCh <- event.NewTextBlockDeltaEvent("r1", "b1", "working")
	next := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event { return replyCh }
	outCh := m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent", UserInput: "who am I"}, next)
	drained := drainEvents(outCh)

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("retrieval did not start")
	}
	if prompt := m.OnSystemPrompt(context.Background(), "agent", "base"); strings.Contains(prompt, "auto-retrieved") {
		t.Fatalf("hint must not appear before the selection completes: %q", prompt)
	}

	close(release)
	var prompt string
	waitForRetrieval(t, 2*time.Second, func() bool {
		prompt = m.OnSystemPrompt(context.Background(), "agent", "base")
		return strings.Contains(prompt, "auto-retrieved")
	})
	if !strings.Contains(prompt, "the user is a data scientist") {
		t.Fatalf("hint must carry the selected file content: %q", prompt)
	}
	if count := strings.Count(prompt, "## Relevant memories (auto-retrieved)"); count != 1 {
		t.Fatalf("hint must appear exactly once, got %d", count)
	}
	// The hint persists for the rest of the reply (one-shot consumption).
	again := m.OnSystemPrompt(context.Background(), "agent", "base")
	if strings.Count(again, "## Relevant memories (auto-retrieved)") != 1 {
		t.Fatalf("hint must persist without duplication: %q", again)
	}

	close(replyCh)
	<-drained
	m.retrievalMu.Lock()
	remaining := len(m.retrievals)
	m.retrievalMu.Unlock()
	if remaining != 0 {
		t.Fatalf("retrieval state must be cleaned up at reply end, %d left", remaining)
	}
}

func TestAgenticRetrieval_DisabledByDefault(t *testing.T) {
	m, err := NewAgenticMemory(AgenticMemoryConfig{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	called := false
	next := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event {
		called = true
		ch := make(chan event.Event)
		close(ch)
		return ch
	}
	for range m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent", UserInput: "query"}, next) {
	}
	if !called {
		t.Fatal("OnReply must pass through without a Relevance function")
	}
	if prompt := m.OnSystemPrompt(context.Background(), "agent", "base"); strings.Contains(prompt, "auto-retrieved") {
		t.Fatalf("retrieval must stay off by default: %q", prompt)
	}
}

func TestAgenticRetrieval_EmptyQueryPassthrough(t *testing.T) {
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: t.TempDir(),
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			t.Error("relevance must not run for empty input")
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	next := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event {
		ch := make(chan event.Event)
		close(ch)
		return ch
	}
	for range m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent"}, next) {
	}
	m.retrievalMu.Lock()
	remaining := len(m.retrievals)
	m.retrievalMu.Unlock()
	if remaining != 0 {
		t.Fatal("no retrieval state may be created for empty input")
	}
}

func TestAgenticRetrieval_CanceledOnReplyEnd(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(ctx context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "a.md"), "content", time.Time{})

	replyCh := make(chan event.Event)
	next := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event { return replyCh }
	outCh := m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent", UserInput: "query"}, next)
	drained := drainEvents(outCh)

	m.retrievalMu.Lock()
	state := m.retrievals["agent"]
	m.retrievalMu.Unlock()
	if state == nil {
		t.Fatal("retrieval state must exist while the reply runs")
	}

	close(replyCh)
	<-drained
	// The goroutine delivers exactly one result; whether it was canceled
	// inside the selector or before it started, the error must be Canceled.
	select {
	case res := <-state.result:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("retrieval must be canceled when the reply ends, got %v", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retrieval must be canceled when the reply ends")
	}
}

func TestAgenticRetrieval_Timeout(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir:          workdir,
		RetrievalTimeout: 30 * time.Millisecond,
		Relevance: func(ctx context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "a.md"), "content", time.Time{})

	replyCh := make(chan event.Event)
	next := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event { return replyCh }
	outCh := m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent", UserInput: "query"}, next)
	drained := drainEvents(outCh)
	defer func() {
		close(replyCh)
		<-drained
	}()

	m.retrievalMu.Lock()
	state := m.retrievals["agent"]
	m.retrievalMu.Unlock()
	if state == nil {
		t.Fatal("retrieval state must exist while the reply runs")
	}
	select {
	case res := <-state.result:
		if !errors.Is(res.err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline exceeded, got %v", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retrieval timeout did not fire")
	}
}

func TestAgenticRetrieval_SelectorErrorNoHint(t *testing.T) {
	workdir := t.TempDir()
	done := make(chan struct{})
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			defer close(done)
			return nil, errors.New("selector down")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "a.md"), "content", time.Time{})

	replyCh := make(chan event.Event)
	next := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event { return replyCh }
	outCh := m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent", UserInput: "query"}, next)
	drained := drainEvents(outCh)
	defer func() {
		close(replyCh)
		<-drained
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("selector did not run")
	}
	var prompt string
	waitForRetrieval(t, 2*time.Second, func() bool {
		prompt = m.OnSystemPrompt(context.Background(), "agent", "base")
		m.retrievalMu.Lock()
		defer m.retrievalMu.Unlock()
		state := m.retrievals["agent"]
		return state != nil && state.consumed
	})
	if strings.Contains(prompt, "auto-retrieved") {
		t.Fatalf("failed selection must not inject a hint: %q", prompt)
	}
}

func TestAgenticRetrieval_NewReplySupersedes(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(ctx context.Context, query string, _ []MemoryFileHeader) ([]string, error) {
			if query == "first" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []string{"a.md"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "a.md"), "fresh content", time.Time{})

	replyCh1 := make(chan event.Event)
	next1 := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event { return replyCh1 }
	drained1 := drainEvents(m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent", UserInput: "first"}, next1))
	m.retrievalMu.Lock()
	state1 := m.retrievals["agent"]
	m.retrievalMu.Unlock()
	if state1 == nil {
		t.Fatal("first retrieval state must exist")
	}

	replyCh2 := make(chan event.Event)
	next2 := func(_ context.Context, _ middleware.ReplyInput) <-chan event.Event { return replyCh2 }
	drained2 := drainEvents(m.OnReply(context.Background(), middleware.ReplyInput{AgentName: "agent", UserInput: "second"}, next2))

	select {
	case res := <-state1.result:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("previous retrieval must be canceled, got %v", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("starting a new reply must cancel the previous retrieval")
	}

	// Ending the first reply must not wipe the second reply's state.
	close(replyCh1)
	<-drained1
	var prompt string
	waitForRetrieval(t, 2*time.Second, func() bool {
		prompt = m.OnSystemPrompt(context.Background(), "agent", "base")
		return strings.Contains(prompt, "fresh content")
	})

	close(replyCh2)
	<-drained2
}

func TestAgenticRetrieval_BoundedMap(t *testing.T) {
	workdir := t.TempDir()
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(ctx context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "a.md"), "content", time.Time{})

	var states []*agenticRetrieval
	for index := 0; index <= agenticRetrievalMapLimit; index++ {
		states = append(states, m.startRetrieval(context.Background(), fmt.Sprintf("agent-%d", index), "query"))
	}
	m.retrievalMu.Lock()
	size := len(m.retrievals)
	m.retrievalMu.Unlock()
	if size > agenticRetrievalMapLimit {
		t.Fatalf("retrieval map must stay bounded, got %d entries", size)
	}
	// Every retrieval goroutine delivers exactly one result; canceling the
	// collected states (including ones already dropped from the map) lets
	// them all exit before the test's temp dir is removed.
	for _, state := range states {
		state.cancel()
	}
	for _, state := range states {
		select {
		case <-state.result:
		case <-time.After(2 * time.Second):
			t.Fatal("retrieval goroutine did not exit")
		}
	}
}

func TestTruncateUTF8Bytes(t *testing.T) {
	cases := []struct {
		name   string
		text   string
		budget int
		want   string
	}{
		{"zero budget", "abc", 0, ""},
		{"negative budget", "abc", -1, ""},
		{"under budget", "abc", 10, "abc"},
		{"exact budget", "abc", 3, "abc"},
		{"ascii cut", "abcd", 2, "ab"},
		{"rune boundary backoff", "a好b", 3, "a"},
		{"mid-rune cut", "好好", 4, "好"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := truncateUTF8Bytes(tc.text, tc.budget); got != tc.want {
				t.Fatalf("want %q, got %q", tc.want, got)
			}
		})
	}
}

func TestReadFilePrefix_MissingFile(t *testing.T) {
	if got := readFilePrefix(filepath.Join(t.TempDir(), "absent.md"), 100); got != "" {
		t.Fatalf("missing file must yield empty prefix, got %q", got)
	}
}

func TestRetrieveRelevantFiles_CanceledContext(t *testing.T) {
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: t.TempDir(),
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			t.Error("selector must not run on a canceled context")
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.RetrieveRelevantFiles(ctx, "query"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx must abort, got %v", err)
	}
}

func TestRetrieveRelevantFiles_UnreadableSelectedFile(t *testing.T) {
	workdir := t.TempDir()
	var target string
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			// The file disappears between selection and read.
			if err := os.Remove(target); err != nil {
				t.Error(err)
			}
			return []string{"gone.md", "kept.md"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	target = filepath.Join(m.MemoryDirPath(), "gone.md")
	writeTopicFile(t, target, "vanishing", time.Time{})
	writeTopicFile(t, filepath.Join(m.MemoryDirPath(), "kept.md"), "surviving", time.Time{})

	files, err := m.RetrieveRelevantFiles(context.Background(), "query")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Header.Filename != "kept.md" {
		t.Fatalf("unreadable selected file must be skipped: %+v", files)
	}
}

func TestRetrieveRelevantFiles_LayoutError(t *testing.T) {
	workdir := t.TempDir()
	// A regular file where the memory dir must go breaks ensureLayout.
	blocker := filepath.Join(workdir, DefaultAgenticMemoryDir)
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: workdir,
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.RetrieveRelevantFiles(context.Background(), "query"); err == nil {
		t.Fatal("broken layout must surface as an error")
	}
}

func TestAgenticRetrieval_HintWithoutReply(t *testing.T) {
	m, err := NewAgenticMemory(AgenticMemoryConfig{
		Workdir: t.TempDir(),
		Relevance: func(_ context.Context, _ string, _ []MemoryFileHeader) ([]string, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// No OnReply ran, so there is no retrieval state to poll.
	prompt := m.OnSystemPrompt(context.Background(), "agent", "base")
	if strings.Contains(prompt, "auto-retrieved") {
		t.Fatalf("no hint may appear without a reply: %q", prompt)
	}
}

func TestFormatRetrievalHint_FutureModTime(t *testing.T) {
	files := []RetrievedMemoryFile{
		{Header: MemoryFileHeader{Path: "/m/future.md", ModTime: time.Now().Add(48 * time.Hour)}, Content: "content"},
	}
	if got := FormatRetrievalHint(files); !strings.Contains(got, "saved today") {
		t.Fatalf("future mod time must clamp to today: %q", got)
	}
}
