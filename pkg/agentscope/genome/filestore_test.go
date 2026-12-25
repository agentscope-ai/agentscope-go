package genome

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeProvLine(t *testing.T, path string, e *ProvenanceEntry) {
	t.Helper()
	e.Schema = ProvenanceSchemaVersion
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
}

func TestFileProvenancePersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	s, err := OpenFileProvenanceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g1", DedupKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "g2", Parent: "g1", ParentSeq: 1, ChangedKeys: []string{"p"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenFileProvenanceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if h, err := reopened.Head(ctx); err != nil || h != 2 {
		t.Fatalf("reopened head = %d (%v)", h, err)
	}
	e, ok, err := reopened.Get(ctx, 2)
	if err != nil || !ok || e.GenomeID != "g2" || e.Parent != "g1" {
		t.Fatalf("reopened get2 = %+v ok=%v (%v)", e, ok, err)
	}
	// Dedup survives reopen.
	seq, err := reopened.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g1", DedupKey: "k1"})
	if err != nil || seq != 1 {
		t.Fatalf("dedup after reopen = %d (%v)", seq, err)
	}
	// Lineage and Blame work over the reopened log.
	chain, err := Lineage(ctx, reopened, 2)
	if err != nil || len(chain) != 2 {
		t.Fatalf("reopened lineage = %+v (%v)", chain, err)
	}
	if b, ok, err := Blame(ctx, reopened, 2, "p"); err != nil || !ok || b.GenomeID != "g2" {
		t.Fatalf("reopened blame = %+v ok=%v (%v)", b, ok, err)
	}
}

func TestFileProvenanceTornWrite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	writeProvLine(t, path, &ProvenanceEntry{Seq: 1, Kind: EntryCapture, GenomeID: "g1"})
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":2,"kind":"derive","genome_id":`); err != nil { // torn
		t.Fatal(err)
	}
	_ = f.Close()
	s, err := OpenFileProvenanceStore(path)
	if err != nil {
		t.Fatalf("torn write not recovered: %v", err)
	}
	defer s.Close()
	if h, err := s.Head(ctx); err != nil || h != 1 {
		t.Fatalf("torn line not truncated: head = %d (%v)", h, err)
	}
	seq, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "g2", Parent: "g1", ParentSeq: 1})
	if err != nil || seq != 2 {
		t.Fatalf("append after torn recovery = %d (%v)", seq, err)
	}
}

func TestFileProvenanceCorrupt(t *testing.T) {
	dir := t.TempDir()
	// A bad non-last line is corruption, not a torn write.
	bad := filepath.Join(dir, "bad.jsonl")
	writeProvLine(t, bad, &ProvenanceEntry{Seq: 1, Kind: EntryCapture, GenomeID: "g1"})
	if err := os.WriteFile(bad, append(mustRead(t, bad), []byte("not json\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProvLine(t, bad, &ProvenanceEntry{Seq: 3, Kind: EntryDerive, GenomeID: "g3", ParentSeq: 1})
	if _, err := OpenFileProvenanceStore(bad); !errors.Is(err, ErrProvenanceCorrupt) {
		t.Fatalf("bad middle line: %v", err)
	}
	// Non-contiguous seq.
	seq := filepath.Join(dir, "seq.jsonl")
	writeProvLine(t, seq, &ProvenanceEntry{Seq: 1, Kind: EntryCapture, GenomeID: "g1"})
	writeProvLine(t, seq, &ProvenanceEntry{Seq: 5, Kind: EntryDerive, GenomeID: "g2", ParentSeq: 1})
	if _, err := OpenFileProvenanceStore(seq); !errors.Is(err, ErrProvenanceCorrupt) {
		t.Fatalf("non-contiguous seq: %v", err)
	}
	// Repeated dedup key.
	dup := filepath.Join(dir, "dup.jsonl")
	writeProvLine(t, dup, &ProvenanceEntry{Seq: 1, Kind: EntryCapture, GenomeID: "g1", DedupKey: "k"})
	writeProvLine(t, dup, &ProvenanceEntry{Seq: 2, Kind: EntryCapture, GenomeID: "g2", DedupKey: "k"})
	if _, err := OpenFileProvenanceStore(dup); !errors.Is(err, ErrProvenanceCorrupt) {
		t.Fatalf("repeated dedup key: %v", err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFileProvenanceMissingNewlineRepair(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	raw, err := json.Marshal(ProvenanceEntry{Seq: 1, Schema: ProvenanceSchemaVersion, Kind: EntryCapture, GenomeID: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil { // no trailing newline
		t.Fatal(err)
	}
	s, err := OpenFileProvenanceStore(path)
	if err != nil {
		t.Fatalf("missing newline not repaired: %v", err)
	}
	defer s.Close()
	if h, err := s.Head(ctx); err != nil || h != 1 {
		t.Fatalf("head = %d (%v)", h, err)
	}
	if seq, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "g2", Parent: "g1", ParentSeq: 1}); err != nil || seq != 2 {
		t.Fatalf("append after newline repair = %d (%v)", seq, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || data[len(data)-1] != '\n' {
		t.Fatalf("file does not end with a newline (%v)", err)
	}
}

// mockProvFile injects write/truncate/sync failures to exercise the durability
// branches of FileProvenanceStore.write.
type mockProvFile struct {
	writeErr, truncErr, syncErr error
	buf                         []byte
}

func (m *mockProvFile) WriteAt(p []byte, off int64) (int, error) {
	if m.writeErr != nil {
		return 0, m.writeErr
	}
	end := int(off) + len(p)
	if end > len(m.buf) {
		m.buf = append(m.buf, make([]byte, end-len(m.buf))...)
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

func (m *mockProvFile) Truncate(size int64) error {
	if m.truncErr != nil {
		return m.truncErr
	}
	if int(size) <= len(m.buf) {
		m.buf = m.buf[:size]
	}
	return nil
}

func (m *mockProvFile) Sync() error  { return m.syncErr }
func (m *mockProvFile) Close() error { return nil }

func TestFileProvenanceWriteFailure(t *testing.T) {
	ctx := context.Background()
	newStore := func(m *mockProvFile) *FileProvenanceStore {
		path := filepath.Join(t.TempDir(), "prov.jsonl")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return &FileProvenanceStore{path: path, file: m, state: newProvenanceState(time.Now)}
	}
	// WriteAt fails but truncate succeeds: error surfaced, store stays usable.
	m := &mockProvFile{writeErr: errors.New("disk full")}
	s := newStore(m)
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"}); err == nil {
		t.Fatal("write error not surfaced")
	}
	m.writeErr = nil
	if seq, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"}); err != nil || seq != 1 {
		t.Fatalf("store unusable after recoverable write error: %d (%v)", seq, err)
	}
	// Sync fails: store is broken and refuses further writes.
	s2 := newStore(&mockProvFile{syncErr: errors.New("sync failed")})
	if _, err := s2.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"}); err == nil {
		t.Fatal("sync error not surfaced")
	}
	if _, err := s2.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g2"}); err == nil {
		t.Fatal("append after broken sync succeeded")
	}
	// WriteAt and truncate both fail: store is broken.
	s3 := newStore(&mockProvFile{writeErr: errors.New("write"), truncErr: errors.New("truncate")})
	if _, err := s3.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"}); err == nil {
		t.Fatal("write+truncate error not surfaced")
	}
	if _, err := s3.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g2"}); err == nil {
		t.Fatal("append after broken truncate succeeded")
	}
}

func TestFileProvenanceStaleGuard(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	s1, err := OpenFileProvenanceStore(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	if _, err := s1.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g1"}); err != nil {
		t.Fatal(err)
	}
	// An external writer that ignores the advisory lock appends to the file.
	ext, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(ProvenanceEntry{Seq: 2, Schema: ProvenanceSchemaVersion, Kind: EntryDerive, GenomeID: "g2", Parent: "g1", ParentSeq: 1})
	if _, err := ext.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	_ = ext.Close()
	// s1's offset is stale: the append is refused, not silently lost.
	if _, err := s1.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "g3", Parent: "g1", ParentSeq: 1}); !errors.Is(err, ErrProvenanceStale) {
		t.Fatalf("stale append = %v, want ErrProvenanceStale", err)
	}
}

func TestFileProvenanceSchemaReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	raw, err := json.Marshal(ProvenanceEntry{Seq: 1, Schema: ProvenanceSchemaVersion + 1, Kind: EntryCapture, GenomeID: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileProvenanceStore(path); !errors.Is(err, ErrProvenanceCorrupt) {
		t.Fatalf("unknown schema = %v, want ErrProvenanceCorrupt", err)
	}
}

func TestFileProvenanceReplayParentSeq(t *testing.T) {
	for _, ps := range []uint64{2, 3, 99} {
		path := filepath.Join(t.TempDir(), "prov.jsonl")
		writeProvLine(t, path, &ProvenanceEntry{Seq: 1, Kind: EntryCapture, GenomeID: "A"})
		writeProvLine(t, path, &ProvenanceEntry{Seq: 2, Kind: EntryDerive, GenomeID: "B", ParentSeq: ps})
		if _, err := OpenFileProvenanceStore(path); !errors.Is(err, ErrProvenanceCorrupt) {
			t.Fatalf("parent_seq %d not below seq 2 = %v, want ErrProvenanceCorrupt", ps, err)
		}
	}
}

func TestFileProvenanceDeletedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows blocks deleting an open file, so the external-deletion scenario cannot occur")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	s, err := OpenFileProvenanceStore(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "B", ParentSeq: 1}); !errors.Is(err, ErrProvenanceStale) {
		t.Fatalf("append after file deletion = %v, want ErrProvenanceStale", err)
	}
}

func TestFileProvenanceLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	s1, err := OpenFileProvenanceStore(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileProvenanceStore(path, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceLocked) {
		t.Fatalf("second writer open = %v, want ErrProvenanceLocked", err)
	}
	// A read-only open is allowed while the writer holds the lock.
	ro, err := OpenFileProvenanceStoreReadOnly(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatalf("read-only open while locked: %v", err)
	}
	_ = ro.Close()
	_ = s1.Close()
	// After Close the lock is released.
	s2, err := OpenFileProvenanceStore(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	_ = s2.Close()
}

func TestFileProvenanceReadOnly(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prov.jsonl")
	w, err := OpenFileProvenanceStore(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "A"}); err != nil {
		t.Fatal(err)
	}
	// Simulate a torn final line (an append in progress).
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"seq":2,"kind":"derive","genome_id":`)
	_ = f.Close()
	ro, err := OpenFileProvenanceStoreReadOnly(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatalf("read-only open with torn line: %v", err)
	}
	defer ro.Close()
	if h, _ := ro.Head(ctx); h != 1 {
		t.Fatalf("read-only head = %d, want 1 (torn line skipped)", h)
	}
	if _, err := ro.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "B"}); !errors.Is(err, ErrProvenanceReadOnly) {
		t.Fatalf("read-only append = %v, want ErrProvenanceReadOnly", err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"genome_id":`) {
		t.Fatal("read-only open truncated the torn line")
	}
}

func TestFileProvenanceSameFileReplace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows blocks renaming over an open file, so the external-replacement scenario cannot occur")
	}
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "prov.jsonl")
	s, err := OpenFileProvenanceStore(path, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "A"}); err != nil {
		t.Fatal(err)
	}
	// Replace the log with a different file of the same size.
	data, _ := os.ReadFile(path)
	repl := filepath.Join(dir, "repl.jsonl")
	if err := os.WriteFile(repl, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repl, path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "B", ParentSeq: 1}); !errors.Is(err, ErrProvenanceStale) {
		t.Fatalf("append after same-size replacement = %v, want ErrProvenanceStale", err)
	}
}

func TestFileProvenanceSymlinkLock(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	s1, err := OpenFileProvenanceStore(log, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(log, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileProvenanceStore(alias, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceLocked) {
		t.Fatalf("symlink alias second writer = %v, want ErrProvenanceLocked", err)
	}
}

func TestFileProvenanceHardLinkLock(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	s1, err := OpenFileProvenanceStore(log, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	alias := filepath.Join(dir, "hard")
	if err := os.Link(log, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileProvenanceStore(alias, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceLocked) {
		t.Fatalf("hard-link alias second writer = %v, want ErrProvenanceLocked", err)
	}
}

func TestFileProvenanceReplayUnicode(t *testing.T) {
	for _, line := range []string{
		"{\"v\":1,\"seq\":1,\"kind\":\"capture\",\"genome_id\":\"\\ud800\"}\n",
		"{\"v\":1,\"seq\":1,\"kind\":\"capture\",\"genome_id\":\"\xff\"}\n",
	} {
		path := filepath.Join(t.TempDir(), "prov.jsonl")
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFileProvenanceStore(path, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceCorrupt) {
			t.Fatalf("invalid-Unicode complete line = %v, want ErrProvenanceCorrupt", err)
		}
		if _, err := OpenFileProvenanceStoreReadOnly(path, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceCorrupt) {
			t.Fatalf("read-only invalid-Unicode line = %v, want ErrProvenanceCorrupt", err)
		}
	}
}

func TestFileProvenanceCrossDirAliasLock(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dirA, "log")
	s1, err := OpenFileProvenanceStore(log, WithoutProvenanceSync())
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	alias := filepath.Join(dirB, "alias")
	if err := os.Link(log, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileProvenanceStore(alias, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceLocked) {
		t.Fatalf("cross-dir hard-link alias second writer = %v, want ErrProvenanceLocked", err)
	}
}

func TestFileProvenanceUnterminatedUnicode(t *testing.T) {
	for _, rec := range []string{
		"{\"v\":1,\"seq\":1,\"kind\":\"capture\",\"genome_id\":\"\\ud800\"}",
		"{\"v\":1,\"seq\":1,\"kind\":\"capture\",\"genome_id\":\"\xff\"}",
	} {
		path := filepath.Join(t.TempDir(), "prov.jsonl")
		if err := os.WriteFile(path, []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFileProvenanceStore(path, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceCorrupt) {
			t.Fatalf("unterminated invalid-Unicode record (write open) = %v, want ErrProvenanceCorrupt", err)
		}
		if _, err := OpenFileProvenanceStoreReadOnly(path, WithoutProvenanceSync()); !errors.Is(err, ErrProvenanceCorrupt) {
			t.Fatalf("unterminated invalid-Unicode record (read-only) = %v, want ErrProvenanceCorrupt", err)
		}
	}
}
