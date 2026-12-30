package lsp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	// exited is closed by the waiter goroutine when the process exits. It is
	// nil for servers built without Start (pipe mocks in tests).
	exited chan struct{}
	// waitErr holds the process wait result, guarded by mu and meaningful
	// once exited is closed.
	waitErr error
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

// Start launches the server process and performs the LSP handshake. The
// process is detached from ctx (context.WithoutCancel): canceling the
// starting call's context does not kill the server, which lives until
// Shutdown. ctx still bounds the initialize handshake, and a failed handshake
// kills the process. A single waiter goroutine reaps the process whenever it
// exits, recording the wait error and closing s.exited.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}

	cmd := exec.CommandContext(context.WithoutCancel(ctx), s.cfg.Command, s.cfg.Args...)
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

	exited := make(chan struct{})
	s.exited = exited
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		s.waitErr = err
		s.mu.Unlock()
		close(exited)
	}()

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
		_ = cmd.Process.Kill()
		_ = s.conn.Close()
		return fmt.Errorf("initialize: %w", err)
	}
	s.syncNone = syncKindNone(result.Capabilities.TextDocumentSync)

	if err := s.conn.Notify("initialized", struct{}{}); err != nil {
		_ = cmd.Process.Kill()
		_ = s.conn.Close()
		return fmt.Errorf("initialized notify: %w", err)
	}

	s.started = true
	return nil
}

// Running reports whether the server is still usable: Start succeeded, the
// process has not exited and the connection's read loop is alive. A false
// result means requests would fail; callers should release the server with
// Shutdown and start a new one.
func (s *Server) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return false
	}
	if s.exited != nil {
		select {
		case <-s.exited:
			return false
		default:
		}
	}
	if s.conn != nil {
		select {
		case <-s.conn.done:
			return false
		default:
		}
	}
	return true
}

// EnsureOpen makes the server's view of filePath match its on-disk content.
// The first touch sends textDocument/didOpen (version 1); later calls re-read
// the file and send textDocument/didChange with the next version when the
// content differs, so requests never run against a stale buffer. Every
// previously opened document is resynced the same way, covering the cross-file
// case (fixing util.go on disk, then touching only main.go). Files deleted or
// unreadable after being opened keep their last known content; an unreadable
// filePath itself is an error and is not marked opened, so a later call can
// retry. Files never opened through this client are not resynced here; use
// NotifyFilesChanged (workspace/didChangeWatchedFiles) to report on-disk
// changes to such files.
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

// NotifyFilesChanged reports on-disk changes to files the server may not have
// open, via workspace/didChangeWatchedFiles. Existing paths are reported as
// Changed, which also covers files newly created on disk (the server re-reads
// them); missing paths are reported as Deleted. A deleted file that was opened
// through EnsureOpen is also closed (textDocument/didClose) and forgotten, so
// the server's open overlay cannot keep its old content alive and a later
// recreate re-opens it at version 1. Changed events for open documents are
// redundant with EnsureOpen's resync but harmless. An empty list is a no-op.
// Notifications are at-most-once: on error the caller may retry the operation.
func (s *Server) NotifyFilesChanged(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	events := make([]FileEvent, 0, len(paths))
	for _, path := range paths {
		uri := fileURI(path)
		kind := FileChanged
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			kind = FileDeleted
			if _, ok := s.opened[uri]; ok {
				params := DidCloseTextDocumentParams{TextDocument: TextDocumentIdentifier{URI: uri}}
				if err := s.conn.Notify("textDocument/didClose", params); err != nil {
					return err
				}
				delete(s.opened, uri)
			}
		}
		events = append(events, FileEvent{URI: uri, Type: kind})
	}
	return s.conn.Notify("workspace/didChangeWatchedFiles", DidChangeWatchedFilesParams{Changes: events})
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

// Shutdown asks the server to exit, closes the connection and waits for the
// process to be reaped. Once the connection is closed, a process that does
// not exit within 5s is killed. It returns promptly for an already-dead
// server and is safe to call more than once.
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
	select {
	case <-s.exited:
		s.mu.Lock()
		err := s.waitErr
		s.mu.Unlock()
		if err != nil {
			logrus.WithError(err).Debug("lsp: server process exited with error")
		}
	case <-time.After(5 * time.Second):
		_ = s.cmd.Process.Kill()
		select {
		case <-s.exited:
		case <-time.After(5 * time.Second):
		}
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
