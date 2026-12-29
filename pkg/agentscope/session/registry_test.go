package session_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/session"
)

func newRegistry(t *testing.T, opts ...session.RegistryOption) *session.Registry {
	t.Helper()
	return session.NewRegistry(session.NewMemorySession(), opts...)
}

func mustRegister(t *testing.T, r *session.Registry, id string, meta *session.Metadata) *session.Metadata {
	t.Helper()
	got, err := r.Register(t.Context(), id, meta)
	if err != nil {
		t.Fatalf("Register(%q): %v", id, err)
	}
	return got
}

func TestRegistryRegisterGet(t *testing.T) {
	r := newRegistry(t)
	meta := mustRegister(t, r, "s1", &session.Metadata{Name: "first", Tags: []string{"a", "b"}})
	if meta.ID != "s1" || meta.CreatedAt.IsZero() || meta.UpdatedAt.IsZero() {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	got, err := r.Get(t.Context(), "s1")
	if err != nil || got.Name != "first" || !slices.Equal(got.Tags, []string{"a", "b"}) {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	// Mutating the returned copy must not affect the registry.
	got.Tags[0] = "mutated"
	again, _ := r.Get(t.Context(), "s1")
	if again.Tags[0] != "a" {
		t.Fatalf("registry metadata aliased returned copy: %+v", again)
	}
}

func TestRegistryRegisterErrors(t *testing.T) {
	r := newRegistry(t)
	if _, err := r.Register(t.Context(), "", &session.Metadata{}); !errors.Is(err, session.ErrInvalidID) {
		t.Fatalf("empty id err = %v, want ErrInvalidID", err)
	}
	mustRegister(t, r, "dup", &session.Metadata{})
	if _, err := r.Register(t.Context(), "dup", &session.Metadata{}); !errors.Is(err, session.ErrExists) {
		t.Fatalf("duplicate err = %v, want ErrExists", err)
	}
	if _, err := r.Get(t.Context(), "missing"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("missing err = %v, want ErrNotFound", err)
	}
}

func TestRegistryRenameArchive(t *testing.T) {
	r := newRegistry(t)
	mustRegister(t, r, "s1", &session.Metadata{Name: "old"})
	if _, err := r.Rename(t.Context(), "s1", "new"); err != nil {
		t.Fatal(err)
	}
	got, _ := r.Get(t.Context(), "s1")
	if got.Name != "new" {
		t.Fatalf("name = %q, want new", got.Name)
	}
	if _, err := r.Archive(t.Context(), "s1"); err != nil {
		t.Fatal(err)
	}
	// Archived sessions are hidden by default.
	list, err := r.List(t.Context(), false)
	if err != nil || len(list) != 0 {
		t.Fatalf("List(false) = %d entries, %v; want 0", len(list), err)
	}
	list, err = r.List(t.Context(), true)
	if err != nil || len(list) != 1 || !list[0].Archived {
		t.Fatalf("List(true) = %+v, %v", list, err)
	}
	if _, err := r.Unarchive(t.Context(), "s1"); err != nil {
		t.Fatal(err)
	}
	list, _ = r.List(t.Context(), false)
	if len(list) != 1 {
		t.Fatalf("after unarchive List = %d, want 1", len(list))
	}
	if _, err := r.Rename(t.Context(), "missing", "x"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("rename missing err = %v", err)
	}
}

func TestRegistrySearchByMetadata(t *testing.T) {
	r := newRegistry(t)
	mustRegister(t, r, "s1", &session.Metadata{Name: "alpha", Tags: []string{"go", "dev"}, Labels: map[string]string{"team": "core"}})
	mustRegister(t, r, "s2", &session.Metadata{Name: "beta", Tags: []string{"go"}, Labels: map[string]string{"team": "infra"}})
	mustRegister(t, r, "s3", &session.Metadata{Name: "gamma", Tags: []string{"rust"}, Archived: true})

	cases := []struct {
		name string
		q    session.Query
		want []string
	}{
		{"name", session.Query{NameContains: "alp"}, []string{"s1"}},
		{"tags-and", session.Query{Tags: []string{"go", "dev"}}, []string{"s1"}},
		{"tag-single", session.Query{Tags: []string{"go"}}, []string{"s1", "s2"}},
		{"label", session.Query{Labels: map[string]string{"team": "infra"}}, []string{"s2"}},
		{"archived-hidden", session.Query{Tags: []string{"rust"}}, nil},
		{"archived-shown", session.Query{Tags: []string{"rust"}, IncludeArchived: true}, []string{"s3"}},
		{"limit", session.Query{Limit: 1}, []string{"s1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Search(t.Context(), tc.q)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, m := range got {
				ids = append(ids, m.ID)
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("Search ids = %v, want %v", ids, tc.want)
			}
		})
	}
}

func TestRegistrySetLabelRemove(t *testing.T) {
	r := newRegistry(t)
	mustRegister(t, r, "s1", &session.Metadata{})
	if _, err := r.SetLabel(t.Context(), "s1", "env", "prod"); err != nil {
		t.Fatal(err)
	}
	got, _ := r.Get(t.Context(), "s1")
	if got.Labels["env"] != "prod" {
		t.Fatalf("label = %q, want prod", got.Labels["env"])
	}
	if _, err := r.SetLabel(t.Context(), "s1", "env", ""); err != nil {
		t.Fatal(err)
	}
	got, _ = r.Get(t.Context(), "s1")
	if _, ok := got.Labels["env"]; ok {
		t.Fatalf("label not removed: %+v", got.Labels)
	}
}

func TestRegistryCapacityBound(t *testing.T) {
	r := newRegistry(t, session.WithRegistryCapacity(2))
	mustRegister(t, r, "s1", &session.Metadata{})
	mustRegister(t, r, "s2", &session.Metadata{})
	if _, err := r.Register(t.Context(), "s3", &session.Metadata{}); !errors.Is(err, session.ErrRegistryFull) {
		t.Fatalf("over-capacity err = %v, want ErrRegistryFull", err)
	}
	// Deleting frees a slot.
	if err := r.Delete(t.Context(), "s1"); err != nil {
		t.Fatal(err)
	}
	mustRegister(t, r, "s3", &session.Metadata{})
}

func TestRegistryExportImportRoundTrip(t *testing.T) {
	src := newRegistry(t)
	mustRegister(t, src, "s1", &session.Metadata{Name: "exported", Tags: []string{"x"}, Labels: map[string]string{"k": "v"}})
	if err := src.Save(t.Context(), "s1", map[string]any{"answer": float64(42)}); err != nil {
		t.Fatal(err)
	}
	exp, err := src.Export(t.Context(), "s1")
	if err != nil || exp.Version != 1 || len(exp.Payload) == 0 {
		t.Fatalf("Export = %+v, %v", exp, err)
	}

	dst := newRegistry(t)
	if _, err := dst.Import(t.Context(), exp, false); err != nil {
		t.Fatal(err)
	}
	got, _ := dst.Get(t.Context(), "s1")
	if got.Name != "exported" || got.Labels["k"] != "v" {
		t.Fatalf("imported metadata = %+v", got)
	}
	payload, err := dst.Load(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	m, ok := payload.(map[string]any)
	if !ok || m["answer"] != float64(42) {
		t.Fatalf("imported payload = %#v", payload)
	}
	// Re-import without overwrite fails.
	if _, err := dst.Import(t.Context(), exp, false); !errors.Is(err, session.ErrExists) {
		t.Fatalf("re-import err = %v, want ErrExists", err)
	}
	// Overwrite succeeds.
	if _, err := dst.Import(t.Context(), exp, true); err != nil {
		t.Fatalf("overwrite import: %v", err)
	}
}

func TestRegistryImportValidation(t *testing.T) {
	r := newRegistry(t)
	if _, err := r.Import(t.Context(), nil, false); err == nil {
		t.Fatal("nil import should fail")
	}
	if _, err := r.Import(t.Context(), &session.Export{Version: 99}, false); err == nil {
		t.Fatal("bad version should fail")
	}
	if _, err := r.Import(t.Context(), &session.Export{Version: 1}, false); !errors.Is(err, session.ErrInvalidID) {
		t.Fatalf("empty id import err = %v", err)
	}
}

func TestRegistryPersistenceRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	store, err := session.NewJSONSession(path)
	if err != nil {
		t.Fatal(err)
	}
	r := session.NewRegistry(store)
	mustRegister(t, r, "s1", &session.Metadata{Name: "persisted", Tags: []string{"keep"}})
	if err := r.Save(t.Context(), "s1", "payload-value"); err != nil {
		t.Fatal(err)
	}

	// Reopen the store and a fresh registry: metadata and payload survive.
	store2, err := session.NewJSONSession(path)
	if err != nil {
		t.Fatal(err)
	}
	r2 := session.NewRegistry(store2)
	got, err := r2.Get(t.Context(), "s1")
	if err != nil || got.Name != "persisted" || !slices.Equal(got.Tags, []string{"keep"}) {
		t.Fatalf("after restart Get = %+v, %v", got, err)
	}
	payload, err := r2.Load(t.Context(), "s1")
	if err != nil || payload != "payload-value" {
		t.Fatalf("after restart Load = %#v, %v", payload, err)
	}
}

func TestRegistryHydrationCapacityExceeded(t *testing.T) {
	store := session.NewMemorySession()
	big := session.NewRegistry(store)
	mustRegister(t, big, "s1", &session.Metadata{})
	mustRegister(t, big, "s2", &session.Metadata{})
	// A new registry over the same store with a smaller capacity must fail.
	small := session.NewRegistry(store, session.WithRegistryCapacity(1))
	if _, err := small.List(t.Context(), true); !errors.Is(err, session.ErrRegistryFull) {
		t.Fatalf("hydration err = %v, want ErrRegistryFull", err)
	}
}

func TestRegistryDelete(t *testing.T) {
	r := newRegistry(t)
	mustRegister(t, r, "s1", &session.Metadata{})
	if err := r.Save(t.Context(), "s1", "data"); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(t.Context(), "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(t.Context(), "s1"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("after delete err = %v", err)
	}
	if err := r.Delete(t.Context(), "s1"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("double delete err = %v", err)
	}
}

func TestRegistryConcurrent(t *testing.T) {
	r := newRegistry(t, session.WithRegistryCapacity(200))
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id := string(rune('a'+n%26)) + string(rune('a'+n/26))
			ctx := context.Background()
			if _, err := r.Register(ctx, id, &session.Metadata{Name: id}); err != nil && !errors.Is(err, session.ErrExists) {
				t.Errorf("Register(%q): %v", id, err)
			}
			_, _ = r.Rename(ctx, id, id+"-renamed")
			_, _ = r.Search(ctx, session.Query{NameContains: id})
		}(i)
	}
	wg.Wait()
	list, err := r.List(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 50 {
		t.Fatalf("concurrent registrations = %d, want 50", len(list))
	}
}
