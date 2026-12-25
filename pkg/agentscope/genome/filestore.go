package genome

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/logging"
)

// ErrProvenanceCorrupt is returned when a provenance log file cannot be
// replayed: a line before the last does not parse, or the entries break the
// contiguous-seq or dedup rules the store enforces.
var ErrProvenanceCorrupt = errors.New("genome: provenance log file is corrupt")

// provenanceLogFile is the part of *os.File a file store writes through.
type provenanceLogFile interface {
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Close() error
}

// FileProvenanceStore is a ProvenanceStore kept in a JSON Lines file. Each line
// is one ProvenanceEntry, so a torn write loses a whole entry, never part of one.
// The whole log is also held in memory for reads.
type FileProvenanceStore struct {
	mu         sync.RWMutex
	path       string
	file       provenanceLogFile
	size       int64
	noSync     bool
	state      *provenanceState
	closed     bool
	broken     error
	lockFile   *os.File
	readOnly   bool
	openedInfo os.FileInfo
}

var _ ProvenanceStore = (*FileProvenanceStore)(nil)

// provenanceLockPath returns a lock file named by the log's file identity in a
// shared directory, so aliases of the same file in different directories still
// share one lock (a per-directory lock file would not).
func provenanceLockPath(identity string) (string, error) {
	dir := filepath.Join(os.TempDir(), "agentscope-genome-locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, identity+".lock"), nil
}

// OpenFileProvenanceStore opens or creates the log at path and replays it. A
// final line that does not parse is a torn write and is truncated away; any
// other unreadable line, or entries whose seqs are not contiguous from 1, fail
// with ErrProvenanceCorrupt. The parent directory is created when missing.
func OpenFileProvenanceStore(path string, opts ...ProvenanceOption) (*FileProvenanceStore, error) {
	cfg := newProvenanceConfig(opts)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("genome: create provenance directory: %w", err)
	}
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, fs.ErrNotExist)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("genome: open provenance log: %w", err)
	}
	if created && !cfg.noSync {
		if err := syncProvenanceDir(dir); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("genome: sync provenance directory: %w", err)
		}
	}
	// Lock by file identity (device + inode / volume + file index) so hard links
	// and symlinks to the same file share one lock. Opening does not truncate; the
	// torn-line truncation in openProvenanceLog happens under the lock.
	identity, err := fileIdentity(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("genome: identify provenance log: %w", err)
	}
	lockPath, err := provenanceLockPath(identity)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("genome: provenance lock path: %w", err)
	}
	lockFile, err := acquireProvenanceLock(lockPath)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %s: %w", ErrProvenanceLocked, path, err)
	}
	s, err := openProvenanceLog(path, f, cfg, false)
	if err != nil {
		_ = f.Close()
		releaseProvenanceLock(lockFile)
		return nil, err
	}
	s.lockFile = lockFile
	return s, nil
}

// OpenFileProvenanceStoreReadOnly opens the log for reading without taking the
// writer lock and without truncating a torn final line, so a tool can run
// Lineage/Blame while another process holds the log for writing. Append on the
// returned store returns ErrProvenanceReadOnly. A torn final line (an append in
// progress) is skipped, not repaired.
func OpenFileProvenanceStoreReadOnly(path string, opts ...ProvenanceOption) (*FileProvenanceStore, error) {
	cfg := newProvenanceConfig(opts)
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("genome: open provenance log read-only: %w", err)
	}
	s, err := openProvenanceLog(path, f, cfg, true)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return s, nil
}

func openProvenanceLog(path string, f *os.File, cfg provenanceConfig, readOnly bool) (*FileProvenanceStore, error) {
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("genome: read provenance log: %w", err)
	}
	state := newProvenanceState(cfg.clock)
	size, err := replayProvenance(state, data)
	if err != nil {
		return nil, err
	}
	if !readOnly {
		changed := false
		if size < int64(len(data)) {
			logging.Warn("genome: truncated a torn provenance log line; an entry may have been lost",
				"path", path, "dropped_bytes", int64(len(data))-size)
			if err := f.Truncate(size); err != nil {
				return nil, fmt.Errorf("genome: truncate torn provenance line: %w", err)
			}
			changed = true
		}
		if size > 0 && data[size-1] != '\n' {
			if _, err := f.WriteAt([]byte{'\n'}, size); err != nil {
				return nil, fmt.Errorf("genome: end provenance line: %w", err)
			}
			size++
			changed = true
		}
		if changed && !cfg.noSync {
			if err := f.Sync(); err != nil {
				return nil, fmt.Errorf("genome: sync provenance log: %w", err)
			}
		}
	}
	info, _ := f.Stat()
	return &FileProvenanceStore{path: path, file: f, size: size, noSync: cfg.noSync, state: state, readOnly: readOnly, openedInfo: info}, nil
}

// replayProvenance applies every entry in data to state and returns the length
// of the prefix that holds them. A final line that does not parse is left out.
func replayProvenance(state *provenanceState, data []byte) (int64, error) {
	pos, lineNo := 0, 0
	for pos < len(data) {
		lineNo++
		end, next := len(data), len(data)
		if i := bytes.IndexByte(data[pos:], '\n'); i >= 0 {
			end, next = pos+i, pos+i+1
		}
		line := data[pos:end]
		var e ProvenanceEntry
		if err := json.Unmarshal(line, &e); err != nil {
			if next >= len(data) {
				return int64(pos), nil
			}
			return 0, fmt.Errorf("%w: line %d: %w", ErrProvenanceCorrupt, lineNo, err)
		}
		// A parseable record — newline-terminated or a complete-but-unterminated
		// final record — must be valid UTF-8 without unpaired surrogates; decoding
		// would otherwise rewrite invalid input to U+FFFD silently. Only an
		// unparseable final line is a genuinely torn tail (handled above).
		if err := rejectInvalidUnicode(line); err != nil {
			return 0, fmt.Errorf("%w: line %d: %w", ErrProvenanceCorrupt, lineNo, err)
		}
		if err := validateProvenance(&e); err != nil {
			return 0, fmt.Errorf("%w: line %d: %w", ErrProvenanceCorrupt, lineNo, err)
		}
		if e.Schema != ProvenanceSchemaVersion {
			return 0, fmt.Errorf("%w: line %d has schema %d, want %d", ErrProvenanceCorrupt, lineNo, e.Schema, ProvenanceSchemaVersion)
		}
		if e.Seq != uint64(lineNo) {
			return 0, fmt.Errorf("%w: line %d has seq %d", ErrProvenanceCorrupt, lineNo, e.Seq)
		}
		if e.ParentSeq >= e.Seq {
			return 0, fmt.Errorf("%w: line %d parent seq %d is not below its seq %d", ErrProvenanceCorrupt, lineNo, e.ParentSeq, e.Seq)
		}
		if e.DedupKey != "" {
			if _, dup := state.dedup[e.DedupKey]; dup {
				return 0, fmt.Errorf("%w: line %d repeats dedup key %q", ErrProvenanceCorrupt, lineNo, e.DedupKey)
			}
		}
		state.apply(&e)
		pos = next
	}
	return int64(pos), nil
}

// Append implements ProvenanceStore. The entry is written as one line and,
// unless WithoutProvenanceSync was given, synced before Append returns.
//
// One process must own the log: each handle writes at its own cached offset, so
// two handles on one path would overwrite each other. As a best-effort guard,
// Append refuses with ErrProvenanceStale when the file size differs from this
// handle's offset (another writer changed it); this does not close the
// time-of-check/time-of-use race, so single-writer ownership is still required.
//
// When the sync fails, Append returns an error and the store refuses every later
// write, but the entry may still be durable: the file is cut back without a
// sync, so after a crash the entry can be present although the caller was told
// it failed. A retry after restart must use a DedupKey, which makes such a retry
// write nothing.
func (s *FileProvenanceStore) Append(ctx context.Context, e *ProvenanceEntry) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrProvenanceClosed
	}
	if s.readOnly {
		return 0, ErrProvenanceReadOnly
	}
	if s.broken != nil {
		return 0, fmt.Errorf("genome: provenance log %s is unusable after a failed write: %w", s.path, s.broken)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	info, err := os.Stat(s.path)
	if err != nil {
		return 0, fmt.Errorf("%w: stat %s: %w", ErrProvenanceStale, s.path, err)
	}
	if info.Size() != s.size {
		return 0, fmt.Errorf("%w: %s has %d bytes, this handle holds %d", ErrProvenanceStale, s.path, info.Size(), s.size)
	}
	if s.openedInfo != nil && !os.SameFile(info, s.openedInfo) {
		return 0, fmt.Errorf("%w: %s was replaced by a different file", ErrProvenanceStale, s.path)
	}
	planned, retry, ok, err := s.state.plan(e)
	if err != nil {
		return 0, err
	}
	if !ok {
		return retry, nil
	}
	line, err := json.Marshal(planned)
	if err != nil {
		return 0, fmt.Errorf("genome: encode provenance entry: %w", err)
	}
	line = append(line, '\n')
	if err := s.write(line); err != nil {
		return 0, err
	}
	s.state.apply(&planned)
	return planned.Seq, nil
}

// write appends one line at the end of the accepted data. On failure it cuts the
// file back; when it cannot, or when a sync failed and the durable contents are
// unknown, the store refuses further writes.
func (s *FileProvenanceStore) write(line []byte) error {
	_, err := s.file.WriteAt(line, s.size)
	syncFailed := false
	if err == nil && !s.noSync {
		if err = s.file.Sync(); err != nil {
			syncFailed = true
		}
	}
	if err == nil {
		s.size += int64(len(line))
		return nil
	}
	if terr := s.file.Truncate(s.size); terr != nil {
		s.broken = errors.Join(err, terr)
	} else if syncFailed {
		s.broken = err
	}
	return fmt.Errorf("genome: append to %s: %w", s.path, err)
}

func (s *FileProvenanceStore) Read(ctx context.Context, after uint64, limit int) ([]ProvenanceEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrProvenanceClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.state.read(after, limit), nil
}

func (s *FileProvenanceStore) Get(ctx context.Context, seq uint64) (ProvenanceEntry, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ProvenanceEntry{}, false, ErrProvenanceClosed
	}
	if err := ctx.Err(); err != nil {
		return ProvenanceEntry{}, false, err
	}
	e, ok := s.state.get(seq)
	return e, ok, nil
}

func (s *FileProvenanceStore) Head(ctx context.Context) (uint64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, ErrProvenanceClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(s.state.entries)), nil
}

func (s *FileProvenanceStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrProvenanceClosed
	}
	s.closed = true
	if s.lockFile != nil {
		releaseProvenanceLock(s.lockFile)
	}
	return s.file.Close()
}

// syncProvenanceDir syncs a directory, ignoring the errors of platforms and file
// systems that cannot sync one.
func syncProvenanceDir(dir string) error {
	d, err := os.Open(dir)
	if err == nil {
		err = d.Sync()
		_ = d.Close()
	}
	if err == nil || runtime.GOOS == "windows" || errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}
