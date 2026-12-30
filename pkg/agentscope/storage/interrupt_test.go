package storage

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
)

func TestInterruptFileVersion(t *testing.T) {
	s, err := NewInterruptFileSaver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err = s.LoadState(ctx, "a"); err == nil {
		t.Fatal("legacy load")
	}
	if s.SaveState(ctx, "a", &agent.AgentState{}) == nil || s.DeleteSession(ctx, "a") == nil {
		t.Fatal("legacy write")
	}
	var escaped agent.LockedSession
	var created agent.StateVersion
	fault := errors.New("after commit")
	err = s.WithSessionLock(ctx, "a", func(l agent.LockedSession) error {
		escaped = l
		v, p, e := l.Load()
		if e != nil || p != nil || v != (agent.StateVersion{}) {
			t.Fatal(v, p, e)
		}
		if e = s.WithSessionLock(ctx, "a", func(agent.LockedSession) error { return nil }); !errors.Is(e, agent.ErrInterruptConflict) {
			t.Fatal("reentry", e)
		}
		created, e = l.Save(v, []byte("first"))
		if e != nil || created.Lifetime == "" || created.Generation != 1 {
			t.Fatal(created, e)
		}
		return fault
	})
	if !errors.Is(err, fault) {
		t.Fatal(err)
	}
	if _, _, err = escaped.Load(); err == nil {
		t.Fatal("handle escaped")
	}
	err = s.WithSessionLock(ctx, "a", func(l agent.LockedSession) error {
		v, p, e := l.Load()
		if e != nil || v != created || string(p) != "first" {
			t.Fatal(v, p, e)
		}
		if _, e = l.Save(agent.StateVersion{}, p); !errors.Is(e, agent.ErrInterruptConflict) {
			t.Fatal("stale write", e)
		}
		tomb, e := l.Delete(v)
		if e != nil || tomb.Generation != v.Generation+1 {
			t.Fatal(tomb, e)
		}
		if got, data, e := l.Load(); e != nil || got != tomb || data != nil {
			t.Fatal(got, data, e)
		}
		next, e := l.Save(tomb, []byte("new"))
		if e != nil || next.Lifetime == created.Lifetime || next.Generation <= tomb.Generation {
			t.Fatal(next, e)
		}
		if _, e = l.Delete(created); !errors.Is(e, agent.ErrInterruptConflict) {
			t.Fatal(e)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestInterruptFileErrors(t *testing.T) {
	if _, err := NewInterruptFileSaver(""); err == nil {
		t.Fatal("empty directory")
	}
	s, err := NewInterruptFileSaver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListSessions(t.Context()); err == nil {
		t.Fatal("legacy list")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.WithSessionLock(ctx, "a", func(agent.LockedSession) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	err = s.WithSessionLock(t.Context(), "a", func(l agent.LockedSession) error {
		if _, e := l.Save(agent.StateVersion{}, nil); e == nil {
			t.Fatal("nil payload")
		}
		v, e := l.Save(agent.StateVersion{}, []byte("content"))
		if e != nil {
			return e
		}
		v.Generation = math.MaxUint64
		data, e := json.Marshal(fileRecord{Version: v, Payload: []byte("content")})
		if e != nil {
			return e
		}
		files, e := filepath.Glob(filepath.Join(s.dir, "*.state"))
		if e != nil || len(files) != 1 {
			t.Fatal(files, e)
		}
		if e := os.WriteFile(files[0], data, 0600); e != nil {
			return e
		}
		if _, e := l.Delete(v); e == nil {
			t.Fatal("generation wrapped")
		}
		for _, b := range []string{"{}", "!"} {
			if e := os.WriteFile(files[0], []byte(b), 0600); e != nil {
				return e
			}
			if _, _, e := l.Load(); e == nil {
				t.Fatal("corrupt record")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
