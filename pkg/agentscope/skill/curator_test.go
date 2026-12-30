package skill

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func writeSkillDir(t *testing.T, partition, dirName, name, body string) string {
	t.Helper()
	dir := filepath.Join(partition, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: " + name + "\ndescription: test skill\n---\n\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func equippedPartition(t *testing.T, store *Store, agentID string) string {
	t.Helper()
	if _, err := store.List(agentID); err != nil {
		t.Fatal(err)
	}
	return store.PartitionPath(agentID)
}

func TestCurator_Audit(t *testing.T) {
	store := NewStore(t.TempDir())
	partition := equippedPartition(t, store, "agent-1")
	writeSkillDir(t, partition, "alpha", "dup-name", "first")
	writeSkillDir(t, partition, "beta", "dup-name", "second")
	writeSkillDir(t, partition, "solo", "unique", "body")
	if err := os.MkdirAll(filepath.Join(partition, "broken"), 0o755); err != nil {
		t.Fatal(err)
	}

	curator, err := NewCurator(store)
	if err != nil {
		t.Fatal(err)
	}
	report, err := curator.Audit("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Skills) != 3 {
		t.Fatalf("want 3 parseable skills, got %d", len(report.Skills))
	}
	if len(report.Duplicates) != 1 || report.Duplicates[0].Name != "dup-name" || len(report.Duplicates[0].Dirs) != 2 {
		t.Fatalf("unexpected duplicates: %+v", report.Duplicates)
	}
	if len(report.Invalid) != 1 || report.Invalid[0].Dir != "broken" {
		t.Fatalf("unexpected invalid entries: %+v", report.Invalid)
	}
}

func TestCurator_DedupeKeepsNewest(t *testing.T) {
	store := NewStore(t.TempDir())
	partition := equippedPartition(t, store, "agent-1")
	oldDir := writeSkillDir(t, partition, "older", "dup", "old body")
	newDir := writeSkillDir(t, partition, "newer", "dup", "new body")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(oldDir, "SKILL.md"), past, past); err != nil {
		t.Fatal(err)
	}

	curator, err := NewCurator(store)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := curator.Dedupe("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "older" {
		t.Fatalf("want [older], got %v", removed)
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatal("newest directory should survive")
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Markdown != "new body" {
		t.Fatalf("unexpected survivors: %+v", skills)
	}
}

func TestCurator_DedupeEqualMtimeTieBreak(t *testing.T) {
	store := NewStore(t.TempDir())
	partition := equippedPartition(t, store, "agent-1")
	dirA := writeSkillDir(t, partition, "aaa", "dup", "a")
	dirB := writeSkillDir(t, partition, "bbb", "dup", "b")
	fixed := time.Now().Add(-time.Hour)
	for _, dir := range []string{dirA, dirB} {
		if err := os.Chtimes(filepath.Join(dir, "SKILL.md"), fixed, fixed); err != nil {
			t.Fatal(err)
		}
	}
	curator, err := NewCurator(store)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := curator.Dedupe("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "bbb" {
		t.Fatalf("equal mtimes should keep lexicographically smaller dir, removed %v", removed)
	}
}

func TestCurator_Prune(t *testing.T) {
	store := NewStore(t.TempDir())
	partition := equippedPartition(t, store, "agent-1")
	oldDir := writeSkillDir(t, partition, "stale", "stale-skill", "old")
	freshDir := writeSkillDir(t, partition, "fresh", "fresh-skill", "new")
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(oldDir, "SKILL.md"), past, past); err != nil {
		t.Fatal(err)
	}

	curator, err := NewCurator(store)
	if err != nil {
		t.Fatal(err)
	}
	frozen := time.Now()
	curator.Now = func() time.Time { return frozen }

	if _, err := curator.Prune("agent-1", 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("zero maxAge: want ErrInvalidInput, got %v", err)
	}
	if _, err := curator.Prune("agent-1", -time.Hour); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("negative maxAge: want ErrInvalidInput, got %v", err)
	}

	removed, err := curator.Prune("agent-1", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "stale" {
		t.Fatalf("want [stale], got %v", removed)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatal("fresh skill should survive")
	}
	if _, err := os.Stat(partition); err != nil {
		t.Fatal("partition directory must be kept as the equipped marker")
	}
	if _, err := os.Stat(filepath.Join(store.skillsDir(), SeedPartitionName)); err == nil {
		t.Fatal("seed should not be created or touched by prune")
	}
}

func TestCurator_ConcurrentWithStoreAdd(t *testing.T) {
	store := NewStore(t.TempDir())
	curator, err := NewCurator(store)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for index := 0; index < 30; index++ {
				_, _ = store.Add("agent-1", "skill-"+time.Now().Format("150405.000000000"), "d", "", "body")
			}
		}()
		go func() {
			defer wg.Done()
			for index := 0; index < 30; index++ {
				if _, err := curator.Audit("agent-1"); err != nil {
					t.Errorf("audit: %v", err)
					return
				}
				if _, err := curator.Dedupe("agent-1"); err != nil {
					t.Errorf("dedupe: %v", err)
					return
				}
			}
		}()
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("curator deadlocked against Store writes")
	}
}

func TestNewCurator_NilStore(t *testing.T) {
	if _, err := NewCurator(nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("want ErrInvalidInput, got %v", err)
	}
}
