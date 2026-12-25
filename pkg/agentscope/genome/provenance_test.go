package genome

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

type provenanceFactory struct {
	name string
	open func(t *testing.T) ProvenanceStore
}

func provenanceFactories() []provenanceFactory {
	return []provenanceFactory{
		{"memory", func(t *testing.T) ProvenanceStore { return NewMemoryProvenanceStore() }},
		{"file", func(t *testing.T) ProvenanceStore {
			s, err := OpenFileProvenanceStore(t.TempDir()+"/prov.jsonl", WithoutProvenanceSync())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
	}
}

func TestProvenanceAppendReadGetHead(t *testing.T) {
	for _, f := range provenanceFactories() {
		t.Run(f.name, func(t *testing.T) {
			ctx := context.Background()
			s := f.open(t)
			if h, err := s.Head(ctx); err != nil || h != 0 {
				t.Fatalf("empty head = %d (%v)", h, err)
			}
			seq1, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g1", Actor: "a"})
			if err != nil || seq1 != 1 {
				t.Fatalf("append1 = %d (%v)", seq1, err)
			}
			seq2, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "g2", Parent: "g1", ParentSeq: 1, DiffHash: "dh"})
			if err != nil || seq2 != 2 {
				t.Fatalf("append2 = %d (%v)", seq2, err)
			}
			all, err := s.Read(ctx, 0, 0)
			if err != nil || len(all) != 2 || all[0].Seq != 1 || all[1].Seq != 2 {
				t.Fatalf("read = %+v (%v)", all, err)
			}
			tail, err := s.Read(ctx, 1, 0)
			if err != nil || len(tail) != 1 || tail[0].Seq != 2 {
				t.Fatalf("read after 1 = %+v (%v)", tail, err)
			}
			limited, err := s.Read(ctx, 0, 1)
			if err != nil || len(limited) != 1 {
				t.Fatalf("limited read = %+v (%v)", limited, err)
			}
			e, ok, err := s.Get(ctx, 2)
			if err != nil || !ok || e.GenomeID != "g2" {
				t.Fatalf("get2 = %+v ok=%v (%v)", e, ok, err)
			}
			if _, ok, err := s.Get(ctx, 9); err != nil || ok {
				t.Fatalf("get9 ok=%v (%v)", ok, err)
			}
			if h, err := s.Head(ctx); err != nil || h != 2 {
				t.Fatalf("head = %d (%v)", h, err)
			}
		})
	}
}

func TestProvenanceDedupRetry(t *testing.T) {
	for _, f := range provenanceFactories() {
		t.Run(f.name, func(t *testing.T) {
			ctx := context.Background()
			s := f.open(t)
			seq1, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g", DedupKey: "k"})
			if err != nil {
				t.Fatal(err)
			}
			seq2, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g", DedupKey: "k"})
			if err != nil || seq2 != seq1 {
				t.Fatalf("retry seq = %d, want %d (%v)", seq2, seq1, err)
			}
			if h, _ := s.Head(ctx); h != 1 {
				t.Fatalf("retry appended a new entry: head = %d", h)
			}
		})
	}
}

func TestProvenanceValidation(t *testing.T) {
	for _, f := range provenanceFactories() {
		t.Run(f.name, func(t *testing.T) {
			ctx := context.Background()
			s := f.open(t)
			if _, err := s.Append(ctx, &ProvenanceEntry{Kind: "bogus", GenomeID: "g"}); !errors.Is(err, ErrInvalidProvenance) {
				t.Fatalf("unknown kind: %v", err)
			}
			if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: " "}); !errors.Is(err, ErrInvalidProvenance) {
				t.Fatalf("empty genome ID: %v", err)
			}
		})
	}
}

func TestProvenanceDetachedAndNormalized(t *testing.T) {
	for _, f := range provenanceFactories() {
		t.Run(f.name, func(t *testing.T) {
			ctx := context.Background()
			s := f.open(t)
			if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "root"}); err != nil {
				t.Fatal(err)
			}
			in := ProvenanceEntry{Kind: EntryDerive, GenomeID: "g", ParentSeq: 1, ChangedKeys: []string{"b", "a", "a"}, Sig: []byte("sig")}
			if _, err := s.Append(ctx, &in); err != nil {
				t.Fatal(err)
			}
			in.ChangedKeys[0] = "mutated"
			e, _, err := s.Get(ctx, 2)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(e.ChangedKeys, []string{"a", "b"}) {
				t.Fatalf("ChangedKeys not sorted/deduped: %+v", e.ChangedKeys)
			}
			e.ChangedKeys[0] = "reader-mutation"
			e.Sig[0] = 'X'
			again, _, _ := s.Get(ctx, 2)
			if again.ChangedKeys[0] != "a" || again.Sig[0] != 's' {
				t.Fatal("returned entry aliases the log")
			}
		})
	}
}

func TestProvenanceClockAndClose(t *testing.T) {
	ctx := context.Background()
	fixed := time.Unix(1700000000, 0).UTC()
	s := NewMemoryProvenanceStore(WithProvenanceClock(func() time.Time { return fixed }))
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"}); err != nil {
		t.Fatal(err)
	}
	e, _, _ := s.Get(ctx, 1)
	if !e.Time.Equal(fixed) {
		t.Fatalf("clock not applied: %v", e.Time)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g2"}); !errors.Is(err, ErrProvenanceClosed) {
		t.Fatalf("append after close: %v", err)
	}
	if _, err := s.Read(ctx, 0, 0); !errors.Is(err, ErrProvenanceClosed) {
		t.Fatalf("read after close: %v", err)
	}
}

func TestProvenanceCanceledContext(t *testing.T) {
	for _, f := range provenanceFactories() {
		t.Run(f.name, func(t *testing.T) {
			s := f.open(t)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"}); err == nil {
				t.Fatal("canceled append succeeded")
			}
			if _, err := s.Read(ctx, 0, 0); err == nil {
				t.Fatal("canceled read succeeded")
			}
		})
	}
}

func TestProvenanceLineage(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	app := func(e ProvenanceEntry) uint64 {
		seq, err := s.Append(ctx, &e)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	root := app(ProvenanceEntry{Kind: EntryCapture, GenomeID: "root"})
	child := app(ProvenanceEntry{Kind: EntryDerive, GenomeID: "child", Parent: "root", ParentSeq: root})
	app(ProvenanceEntry{Kind: EntryExpress, GenomeID: "child", ParentSeq: child}) // not on the derive chain
	grand := app(ProvenanceEntry{Kind: EntryDerive, GenomeID: "grand", Parent: "child", ParentSeq: child})
	chain, err := Lineage(ctx, s, grand)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(chain))
	for i, e := range chain {
		got[i] = e.GenomeID
	}
	if !slices.Equal(got, []string{"grand", "child", "root"}) {
		t.Fatalf("lineage = %v", got)
	}
}

func TestParentSeqValidation(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	// A parent must be recorded before its child (this also makes cycles impossible).
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "a", ParentSeq: 1}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("unrecorded parent seq = %v, want ErrInvalidProvenance", err)
	}
	root, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "root"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "child", ParentSeq: root}); err != nil {
		t.Fatalf("valid parent seq rejected: %v", err)
	}
}

func TestProvenanceBlame(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	root, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"})
	g2, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "g2", ParentSeq: root, ChangedKeys: []string{"p", "q"}})
	g3, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "g3", ParentSeq: g2, ChangedKeys: []string{"p"}})
	e, ok, err := Blame(ctx, s, g3, "p")
	if err != nil || !ok || e.GenomeID != "g3" {
		t.Fatalf("blame p = %+v ok=%v (%v)", e, ok, err)
	}
	e, ok, err = Blame(ctx, s, g3, "q")
	if err != nil || !ok || e.GenomeID != "g2" {
		t.Fatalf("blame q = %+v ok=%v (%v)", e, ok, err)
	}
	if _, ok, err := Blame(ctx, s, g3, "z"); err != nil || ok {
		t.Fatalf("blame z ok=%v (%v)", ok, err)
	}
}

// TestLineageAfterRevert is thomeal's probe: a derive that reverts to earlier
// content reproduces the ancestor ID, but the exact ParentSeq chain keeps every
// history point instead of collapsing onto the ancestor's first capture.
func TestLineageAfterRevert(t *testing.T) {
	ctx := context.Background()
	seal := func(parent string, frags ...Fragment) *Genome {
		g, err := Seal(&Genome{SchemaVersion: SchemaVersion, Parent: parent, Fragments: frags})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	prompt := func(v string) Fragment {
		return Fragment{Key: "system_prompt", Kind: KindPrompt, Spec: json.RawMessage(`{"text":"` + v + `"}`)}
	}
	a := seal("", prompt("v1"))
	b := seal(a.ID, prompt("v2"))
	a2 := seal(b.ID, prompt("v1")) // a2.ID == a.ID
	c := seal(a2.ID, prompt("v1"), Fragment{Key: "tool.x", Kind: KindTool, Spec: json.RawMessage(`{}`)})
	if a2.ID != a.ID {
		t.Fatal("revert did not reproduce the ancestor ID")
	}
	s := NewMemoryProvenanceStore()
	s1, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: a.ID})
	s2, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: b.ID, Parent: a.ID, ParentSeq: s1, ChangedKeys: []string{"system_prompt"}})
	s3, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: a2.ID, Parent: b.ID, ParentSeq: s2, ChangedKeys: []string{"system_prompt"}})
	s4, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: c.ID, Parent: a2.ID, ParentSeq: s3, ChangedKeys: []string{"tool.x"}})
	chain, err := Lineage(ctx, s, s4)
	if err != nil {
		t.Fatal(err)
	}
	want := []uint64{s4, s3, s2, s1}
	if len(chain) != len(want) {
		t.Fatalf("Lineage after revert = %d entries, want %d", len(chain), len(want))
	}
	for i, e := range chain {
		if e.Seq != want[i] {
			t.Fatalf("chain[%d].Seq = %d, want %d", i, e.Seq, want[i])
		}
	}
}

// TestBlameScopedToRevision: two branches change the same key; Blame answers for
// the revision the agent is running, not a sibling branch.
func TestBlameScopedToRevision(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	a, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "A"})
	b, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "B", Parent: "A", ParentSeq: a, ChangedKeys: []string{"system_prompt"}})
	c, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "C", Parent: "A", ParentSeq: a, ChangedKeys: []string{"system_prompt"}})
	e, ok, err := Blame(ctx, s, b, "system_prompt")
	if err != nil || !ok || e.GenomeID != "B" {
		t.Fatalf("blame for B = %+v ok=%v (%v), want B", e, ok, err)
	}
	e, ok, err = Blame(ctx, s, c, "system_prompt")
	if err != nil || !ok || e.GenomeID != "C" {
		t.Fatalf("blame for C = %+v ok=%v (%v), want C", e, ok, err)
	}
}

func TestProvenanceConcurrentAppend(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if h, _ := s.Head(ctx); h != 16 {
		t.Fatalf("concurrent head = %d, want 16", h)
	}
}

func TestProvenanceDedupConflict(t *testing.T) {
	for _, f := range provenanceFactories() {
		t.Run(f.name, func(t *testing.T) {
			ctx := context.Background()
			s := f.open(t)
			seq1, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g1", DedupKey: "k"})
			if err != nil {
				t.Fatal(err)
			}
			// Same event retried: idempotent.
			seq2, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "g1", DedupKey: "k"})
			if err != nil || seq2 != seq1 {
				t.Fatalf("retry = %d (%v), want %d", seq2, err, seq1)
			}
			// Different event under the same key: conflict, nothing dropped silently.
			if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "OTHER", ParentSeq: 1, DedupKey: "k"}); !errors.Is(err, ErrProvenanceConflict) {
				t.Fatalf("reused key for a different event = %v, want ErrProvenanceConflict", err)
			}
			if h, _ := s.Head(ctx); h != 1 {
				t.Fatalf("head = %d, want 1", h)
			}
		})
	}
}

func TestProvenanceChangedKeysKind(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	for _, kind := range []string{EntryCapture, EntryExpress, EntryDiff} {
		if _, err := s.Append(ctx, &ProvenanceEntry{Kind: kind, GenomeID: "g", ChangedKeys: []string{"p"}}); !errors.Is(err, ErrInvalidProvenance) {
			t.Fatalf("ChangedKeys on %s = %v, want ErrInvalidProvenance", kind, err)
		}
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "root"}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{EntryDerive, EntryRollback} {
		if _, err := s.Append(ctx, &ProvenanceEntry{Kind: kind, GenomeID: "g", ParentSeq: 1, ChangedKeys: []string{"p"}}); err != nil {
			t.Fatalf("ChangedKeys on %s rejected: %v", kind, err)
		}
	}
}

// TestLineageCrossRoot is thomeal's second probe: a derive from an unrelated
// root Y lands on A's content, and D derives from that. The chain runs through
// Y, not A's first capture, even though seq3 shares A's content ID.
func TestLineageCrossRoot(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	a, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "A"})
	y, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "Y"})
	ya, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "A", Parent: "Y", ParentSeq: y})
	d, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "D", Parent: "A", ParentSeq: ya})
	chain, err := Lineage(ctx, s, d)
	if err != nil {
		t.Fatal(err)
	}
	want := []uint64{d, ya, y}
	if len(chain) != len(want) {
		t.Fatalf("cross-root lineage = %d entries, want %d", len(chain), len(want))
	}
	for i, e := range chain {
		if e.Seq != want[i] {
			t.Fatalf("chain[%d].Seq = %d, want %d", i, e.Seq, want[i])
		}
		if e.Seq == a {
			t.Fatal("cross-root lineage wrongly included A's first capture")
		}
	}
}

func TestParentSeqRequired(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "A"}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{EntryDerive, EntryRollback} {
		if _, err := s.Append(ctx, &ProvenanceEntry{Kind: kind, GenomeID: "B", Parent: "A"}); !errors.Is(err, ErrInvalidProvenance) {
			t.Fatalf("%s without ParentSeq = %v, want ErrInvalidProvenance", kind, err)
		}
	}
}

func TestParentSeqMismatch(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	a, _ := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "A"})
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "B"}); err != nil {
		t.Fatal(err)
	}
	// Parent names B but ParentSeq points at A.
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "C", Parent: "B", ParentSeq: a}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("parent/ParentSeq mismatch = %v, want ErrInvalidProvenance", err)
	}
}

func TestLineageUnknownSeq(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	if _, err := Lineage(ctx, s, 42); !errors.Is(err, ErrProvenanceNotFound) {
		t.Fatalf("Lineage(42) on empty store = %v, want ErrProvenanceNotFound", err)
	}
	if _, _, err := Blame(ctx, s, 42, "p"); !errors.Is(err, ErrProvenanceNotFound) {
		t.Fatalf("Blame(42) on empty store = %v, want ErrProvenanceNotFound", err)
	}
}

func TestProvenanceRejectsInvalidUTF8(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryProvenanceStore()
	bad := string([]byte{0xff})
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "a", DedupKey: bad}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("invalid-UTF8 DedupKey accepted: %v", err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: bad}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("invalid-UTF8 GenomeID accepted: %v", err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryCapture, GenomeID: "root"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, &ProvenanceEntry{Kind: EntryDerive, GenomeID: "b", ParentSeq: 1, ChangedKeys: []string{bad}}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("invalid-UTF8 ChangedKey accepted: %v", err)
	}
}
