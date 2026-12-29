package lsp

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

type ServerConfig struct {
	Command string
	Args    []string
	RootDir string
}

type Server struct {
	cfg     ServerConfig
	cmd     *exec.Cmd
	conn    *Conn
	mu      sync.Mutex
	started bool
	opened  map[string]*openDocument
	// syncNone is true when the server explicitly advertised
	// TextDocumentSyncKind.None; such servers read files from disk themselves
	// and must not receive didChange.
	syncNone bool
}

// openDocument tracks the last content sent to the server for one URI, so
// EnsureOpen can detect on-disk drift and resync with a higher version.
type openDocument struct {
	path    string
	version int
	text    string
}

func NewServer(cfg ServerConfig) *Server {
	return &Server{
		cfg:    cfg,
		opened: make(map[string]*openDocument),
	}
}

func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}

	cmd := exec.CommandContext(ctx, s.cfg.Command, s.cfg.Args...)
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", s.cfg.Command, err)
	}

	s.cmd = cmd
	s.conn = NewConn(stdin, stdout)

	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	rootURI := fileURI(s.cfg.RootDir)
	params := InitializeParams{
		ProcessID: os.Getpid(),
		RootURI:   rootURI,
	}
	var result InitializeResult
	if err := s.conn.Call(initCtx, "initialize", params, &result); err != nil {
		_ = s.conn.Close()
		_ = cmd.Process.Kill()
		return fmt.Errorf("initialize: %w", err)
	}
	s.syncNone = syncKindNone(result.Capabilities.TextDocumentSync)

	if err := s.conn.Notify("initialized", struct{}{}); err != nil {
		_ = s.conn.Close()
		_ = cmd.Process.Kill()
		return fmt.Errorf("initialized notify: %w", err)
	}

	s.started = true
	return nil
}

// EnsureOpen makes the server's view of filePath match its on-disk content.
// The first touch sends textDocument/didOpen (version 1); later calls re-read
// the file and send textDocument/didChange with the next version when the
// content differs, so requests never run against a stale buffer. Every
// previously opened document is resynced the same way, covering the cross-file
// case (fixing util.go on disk, then touching only main.go). Files deleted or
// unreadable after being opened keep their last known content; an unreadable
// filePath itself is an error and is not marked opened, so a later call can
// retry. Files never opened through this client are not watched (no
// workspace/didChangeWatchedFiles); the server sees them only as its own
// disk reads allow.
func (s *Server) EnsureOpen(ctx context.Context, filePath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.syncOpenedLocked(); err != nil {
		return err
	}

	content, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read file for didOpen: %w", err)
	}
	text := string(content)
	uri := fileURI(filePath)
	doc, already := s.opened[uri]
	if !already {
		params := DidOpenTextDocumentParams{
			TextDocument: TextDocumentItem{
				URI:        uri,
				LanguageID: detectLanguageID(filePath),
				Version:    1,
				Text:       text,
			},
		}
		if err := s.conn.Notify("textDocument/didOpen", params); err != nil {
			return err
		}
		s.opened[uri] = &openDocument{path: filePath, version: 1, text: text}
		return nil
	}
	if doc.text == text {
		return nil
	}
	return s.changeLocked(doc, text)
}

// syncOpenedLocked re-reads every opened document and sends didChange for any
// whose on-disk content drifted. Read errors are skipped: the document keeps
// its last known content. Callers hold s.mu, which orders versions per document
// across concurrent operations.
func (s *Server) syncOpenedLocked() error {
	for _, doc := range s.opened {
		content, err := os.ReadFile(doc.path)
		if err != nil || string(content) == doc.text {
			continue
		}
		if err := s.changeLocked(doc, string(content)); err != nil {
			return err
		}
	}
	return nil
}

// changeLocked sends a full-text didChange at the next version and records the
// new content only after the notification succeeds. Callers hold s.mu.
func (s *Server) changeLocked(doc *openDocument, text string) error {
	version := doc.version + 1
	if !s.syncNone {
		params := DidChangeTextDocumentParams{
			TextDocument:   VersionedTextDocumentIdentifier{URI: fileURI(doc.path), Version: version},
			ContentChanges: []TextDocumentContentChangeEvent{{Text: text}},
		}
		if err := s.conn.Notify("textDocument/didChange", params); err != nil {
			return err
		}
	}
	doc.version = version
	doc.text = text
	return nil
}

// syncKindNone reports whether a textDocumentSync capability explicitly
// declares TextDocumentSyncKind.None (0), either as a bare kind number or as
// the change field of a TextDocumentSyncOptions object. Absent or unknown
// values keep syncing enabled.
func syncKindNone(value any) bool {
	switch v := value.(type) {
	case float64:
		return v == 0
	case map[string]any:
		change, ok := v["change"].(float64)
		return ok && change == 0
	}
	return false
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s.conn == nil {
		return nil
	}
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	_ = s.conn.Call(shutCtx, "shutdown", nil, nil)
	_ = s.conn.Notify("exit", nil)
	_ = s.conn.Close()

	if s.cmd == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			logrus.WithError(err).Debug("lsp: server process exited with error")
		}
	case <-time.After(5 * time.Second):
		_ = s.cmd.Process.Kill()
	}
	return nil
}

func fileURI(path string) string {
	if isWindowsAbsPath(path) {
		return absPathURI(path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return absPathURI(abs)
}

// isWindowsAbsPath detects drive-absolute (C:\x, C:/x) and UNC (\\srv\share)
// paths on any platform. Drive-relative paths like C:x are not absolute and
// stay on the filepath.Abs path.
func isWindowsAbsPath(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	return len(path) >= 3 && path[1] == ':' &&
		(path[0] >= 'a' && path[0] <= 'z' || path[0] >= 'A' && path[0] <= 'Z') &&
		(path[2] == '\\' || path[2] == '/')
}

// absPathURI converts an absolute OS path to a file URI. Windows paths are
// handled on every platform: drive paths become file:///C:/... (three slashes,
// forward slashes) and UNC paths become file://server/share/... . Backslashes
// in POSIX paths are legal filename characters and stay escaped. Verbatim
// \\?\ paths are not supported.
func absPathURI(abs string) string {
	u := &url.URL{Scheme: "file"}
	switch {
	case strings.HasPrefix(abs, `\\`):
		unc := strings.ReplaceAll(abs[2:], `\`, "/")
		host, rest, _ := strings.Cut(unc, "/")
		u.Host = host
		u.Path = "/" + rest
	case isWindowsAbsPath(abs):
		u.Path = "/" + strings.ReplaceAll(abs, `\`, "/")
	default:
		u.Path = abs
	}
	return u.String()
}

func uriToFile(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return `\\` + u.Host + strings.ReplaceAll(u.Path, "/", `\`)
	}
	path := u.Path
	// A leading slash before a drive letter is the file-URI form of C:/... .
	// A POSIX directory literally named like "c:" is ambiguous here; the drive
	// interpretation wins, matching common editor behavior.
	if strings.HasPrefix(path, "/") && len(path) >= 3 && path[2] == ':' &&
		(path[1] >= 'a' && path[1] <= 'z' || path[1] >= 'A' && path[1] <= 'Z') {
		path = path[1:]
	}
	return path
}

func detectLanguageID(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		return "go"
	case ".ts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".js":
		return "javascript"
	case ".jsx":
		return "javascriptreact"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".cxx", ".hpp":
		return "cpp"
	default:
		return "plaintext"
	}
}
