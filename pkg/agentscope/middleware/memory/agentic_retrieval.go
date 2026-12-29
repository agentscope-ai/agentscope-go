package memory

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
)

// MemoryFileHeader is the lightweight header of one topic file, read from
// its frontmatter only (port of Python's _MemoryFileHeader).
type MemoryFileHeader struct {
	Filename    string    // slash-separated path relative to the memory dir (e.g. "user_role.md")
	Path        string    // absolute path on disk
	Description string    // frontmatter description; "" when absent
	Type        string    // frontmatter type tag (user/feedback/project/reference); "" when absent
	ModTime     time.Time // file modification time; zero when unavailable
}

// RetrievedMemoryFile is a selected topic file with its (possibly
// truncated) content, in relevance order.
type RetrievedMemoryFile struct {
	Header  MemoryFileHeader
	Content string
}

// RelevanceFunc selects the memory files relevant to query and returns
// their filenames ranked most-relevant first. Unknown filenames are
// discarded and duplicates ignored by the caller. Hosts typically render
// the prompt with DefaultAgenticRetrievalInstructions as the system text
// and FormatMemoryManifest(headers) plus the query as the user text, then
// call an LLM; tests inject a deterministic function.
type RelevanceFunc func(ctx context.Context, query string, files []MemoryFileHeader) ([]string, error)

const (
	// frontmatterReadLimit bounds the file prefix read for header parsing.
	// Deliberate delta from Python: the window does not extend past the cap
	// to a later closing fence, so frontmatter must fit within the prefix.
	frontmatterReadLimit = 4096

	// frontmatterBudgetBytes is the shared byte budget for type and
	// description (Python's retrieval_max_tokens_per_frontmatter, 256
	// estimated tokens), type first.
	frontmatterBudgetBytes = 1024

	// agenticRetrievalMapLimit bounds the per-agent retrieval map; overflow
	// cancels and drops all in-flight retrievals (advisory feature).
	agenticRetrievalMapLimit = 1024
)

type agenticRetrievalResult struct {
	files []RetrievedMemoryFile
	err   error
}

type agenticRetrieval struct {
	result   chan agenticRetrievalResult // buffered 1
	cancel   context.CancelFunc
	hint     string
	consumed bool
}

// OnReply starts the asynchronous relevance retrieval when configured and
// forwards the reply events unchanged. The retrieval runs concurrently
// with the reply and is canceled when the reply ends; OnSystemPrompt
// injects its result once ready. Without a Relevance function or user
// input this is a pure pass-through.
func (m *AgenticMemoryMiddleware) OnReply(ctx context.Context, input middleware.ReplyInput, next middleware.ReplyHandler) <-chan event.Event {
	if m.cfg.Relevance == nil || input.UserInput == "" {
		return next(ctx, input)
	}

	state := m.startRetrieval(ctx, input.AgentName, input.UserInput)
	innerCh := next(ctx, input)
	outCh := make(chan event.Event, 16)
	go func() {
		defer close(outCh)
		for ev := range innerCh {
			outCh <- ev
		}
		m.finishRetrieval(input.AgentName, state)
	}()
	return outCh
}

func (m *AgenticMemoryMiddleware) startRetrieval(ctx context.Context, agentName, query string) *agenticRetrieval {
	var runCtx context.Context
	var cancel context.CancelFunc
	if m.cfg.RetrievalTimeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, m.cfg.RetrievalTimeout)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}
	state := &agenticRetrieval{
		result: make(chan agenticRetrievalResult, 1),
		cancel: cancel,
	}

	m.retrievalMu.Lock()
	if prev := m.retrievals[agentName]; prev != nil {
		prev.cancel()
	}
	if len(m.retrievals) >= agenticRetrievalMapLimit {
		for _, old := range m.retrievals {
			old.cancel()
		}
		m.retrievals = map[string]*agenticRetrieval{}
	}
	m.retrievals[agentName] = state
	m.retrievalMu.Unlock()

	go func() {
		files, err := m.RetrieveRelevantFiles(runCtx, query)
		state.result <- agenticRetrievalResult{files: files, err: err}
	}()
	return state
}

func (m *AgenticMemoryMiddleware) finishRetrieval(agentName string, state *agenticRetrieval) {
	m.retrievalMu.Lock()
	if m.retrievals[agentName] == state {
		delete(m.retrievals, agentName)
	}
	m.retrievalMu.Unlock()
	state.cancel()
}

// appendRetrievalHint polls the in-flight retrieval without blocking and,
// once a result is consumed, keeps the hint in the prompt for the rest of
// the reply (mirroring Python's one-shot context hint).
func (m *AgenticMemoryMiddleware) appendRetrievalHint(agentName, prompt string) string {
	if m.cfg.Relevance == nil {
		return prompt
	}
	m.retrievalMu.Lock()
	defer m.retrievalMu.Unlock()
	state := m.retrievals[agentName]
	if state == nil {
		return prompt
	}
	if !state.consumed {
		select {
		case res := <-state.result:
			state.consumed = true
			if res.err == nil && len(res.files) > 0 {
				state.hint = FormatRetrievalHint(res.files)
			}
		default:
		}
	}
	if state.hint == "" {
		return prompt
	}
	return prompt + "\n\n## Relevant memories (auto-retrieved)\n" + state.hint
}

// RetrieveRelevantFiles ranks the topic files relevant to query: it scans
// the memory directory headers, asks the injected Relevance function to
// select filenames, discards unknown names and duplicates, and reads the
// selected files in rank order, truncating each to
// RetrievalMaxTokensPerFile. It returns nil when no files exist or none
// were selected. Requires a Relevance function.
func (m *AgenticMemoryMiddleware) RetrieveRelevantFiles(ctx context.Context, query string) ([]RetrievedMemoryFile, error) {
	if m.cfg.Relevance == nil {
		return nil, fmt.Errorf("memory: agentic retrieval requires a Relevance function")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.ensureLayout(); err != nil {
		return nil, err
	}
	headers, err := m.ListMemoryFiles()
	if err != nil {
		return nil, err
	}
	if len(headers) == 0 {
		return nil, nil
	}

	selected, err := m.cfg.Relevance(ctx, query, headers)
	if err != nil {
		return nil, fmt.Errorf("memory: relevance selection: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	byName := make(map[string]MemoryFileHeader, len(headers))
	for _, header := range headers {
		byName[header.Filename] = header
	}
	seen := make(map[string]bool)
	var files []RetrievedMemoryFile
	for _, name := range selected {
		if seen[name] {
			continue
		}
		header, ok := byName[name]
		if !ok {
			continue
		}
		seen[name] = true
		content, err := os.ReadFile(header.Path)
		if err != nil {
			continue
		}
		text := truncateToTokens(strings.TrimPrefix(string(content), "\ufeff"), m.cfg.RetrievalMaxTokensPerFile)
		files = append(files, RetrievedMemoryFile{Header: header, Content: text})
		if len(files) >= m.cfg.RetrievalMaxSelected {
			break
		}
	}
	return files, nil
}

// ListMemoryFiles scans the memory directory recursively for topic files
// (".md", excluding the MEMORY.md index), parses their frontmatter headers
// and returns them newest-first, capped at RetrievalMaxFiles. A missing
// directory yields an empty list; unreadable files are skipped.
func (m *AgenticMemoryMiddleware) ListMemoryFiles() ([]MemoryFileHeader, error) {
	dir := m.MemoryDirPath()
	var headers []MemoryFileHeader
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasSuffix(rel, ".md") || rel == FilenameMemoryMD {
			return nil
		}
		header := MemoryFileHeader{Filename: rel, Path: path}
		if info, err := entry.Info(); err == nil {
			header.ModTime = info.ModTime()
		}
		fields := parseFrontmatter(readFilePrefix(path, frontmatterReadLimit))
		remaining := frontmatterBudgetBytes
		header.Type = truncateUTF8Bytes(fields["type"], remaining)
		remaining -= len(header.Type)
		header.Description = truncateUTF8Bytes(fields["description"], remaining)
		headers = append(headers, header)
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("memory: list memory files: %w", err)
	}
	sort.SliceStable(headers, func(left, right int) bool {
		return headers[left].ModTime.After(headers[right].ModTime)
	})
	if len(headers) > m.cfg.RetrievalMaxFiles {
		headers = headers[:m.cfg.RetrievalMaxFiles]
	}
	return headers, nil
}

// FormatMemoryManifest renders headers as the one-line-per-file manifest
// for the relevance prompt: "- [type] filename (2006-01-02): description".
func FormatMemoryManifest(headers []MemoryFileHeader) string {
	lines := make([]string, 0, len(headers))
	for _, header := range headers {
		tag := ""
		if header.Type != "" {
			tag = "[" + header.Type + "] "
		}
		date := "unknown"
		if !header.ModTime.IsZero() {
			date = header.ModTime.Format("2006-01-02")
		}
		desc := ""
		if header.Description != "" {
			desc = ": " + header.Description
		}
		lines = append(lines, "- "+tag+header.Filename+" ("+date+")"+desc)
	}
	return strings.Join(lines, "\n")
}

// FormatRetrievalHint renders ranked files as the injectable hint text
// (port of Python's retrieval result formatting).
func FormatRetrievalHint(files []RetrievedMemoryFile) string {
	parts := make([]string, 0, len(files))
	for _, file := range files {
		header := "Memory: " + file.Header.Path + ":"
		if !file.Header.ModTime.IsZero() {
			days := int(time.Since(file.Header.ModTime).Hours() / 24)
			if days < 0 {
				days = 0
			}
			age := fmt.Sprintf("%d days ago", days)
			switch days {
			case 0:
				age = "today"
			case 1:
				age = "yesterday"
			}
			header = "Memory (saved " + age + "): " + file.Header.Path + ":"
		}
		parts = append(parts, header+"\n\n"+file.Content)
	}
	return strings.Join(parts, "\n\n---\n\n")
}

var (
	frontmatterRe      = regexp.MustCompile(`(?s)^\s*---\s*\n(.*?)\n---\s*(?:\n|$)`)
	frontmatterFieldRe = regexp.MustCompile(`(?m)^(\w+)[ \t]*:[ \t]*(.*)$`)
)

// parseFrontmatter extracts scalar key: value fields from the leading
// frontmatter block; nested structures are ignored.
func parseFrontmatter(content string) map[string]string {
	content = strings.TrimPrefix(content, "\ufeff")
	match := frontmatterRe.FindStringSubmatch(content)
	if match == nil {
		return nil
	}
	fields := make(map[string]string)
	for _, field := range frontmatterFieldRe.FindAllStringSubmatch(match[1], -1) {
		fields[field[1]] = strings.TrimSpace(field[2])
	}
	return fields
}

func readFilePrefix(path string, limit int64) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	prefix, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return ""
	}
	return string(prefix)
}

// truncateUTF8Bytes cuts text to at most budget bytes without splitting a
// rune.
func truncateUTF8Bytes(text string, budget int) string {
	if budget <= 0 {
		return ""
	}
	if len(text) <= budget {
		return text
	}
	cut := budget
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}
