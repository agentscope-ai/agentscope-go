package memory

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Successful appends must remain readable after loading either a valid
// unterminated final record or a torn final record from an interrupted write.
func TestFileStore_AppendPreservesLastRecordBoundary(t *testing.T) {
	const valid = `{"id":"mem_1","text":"before restart","user_id":"u1","agent_id":"a"}`
	const torn = `{"id":"mem_2","text":"interrupted`
	cases := []struct {
		name string
		raw  string
	}{
		{"valid_with_lf_control", valid + "\n"},
		{"valid_without_lf", valid},
		{"torn_tail_without_lf", valid + "\n" + torn},
		{"torn_tail_with_lf_control", valid + "\n" + torn + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, FileStoreFilename), []byte(tc.raw), 0o644); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			store, err := NewFileStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			before, err := store.List(ctx, "u1")
			if err != nil {
				t.Fatal(err)
			}
			if len(before) != 1 || before[0].Text != "before restart" {
				t.Fatalf("accepted seed must load one intact record: %+v", before)
			}
			readBack, err := os.ReadFile(filepath.Join(dir, FileStoreFilename))
			if err != nil || string(readBack) != tc.raw {
				t.Fatalf("loading changed the backing file: %q err=%v", readBack, err)
			}
			if err := store.Add(ctx, "after recovery", "u1", "a"); err != nil {
				t.Fatal(err)
			}
			want := []string{"before restart", "after recovery"}
			live, err := store.List(ctx, "u1")
			if err != nil {
				t.Fatal(err)
			}
			if got := fileStoreBoundaryTexts(live); !reflect.DeepEqual(got, want) {
				t.Fatalf("successful Add not visible immediately: got=%q want=%q", got, want)
			}
			reopened, err := NewFileStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			persisted, err := reopened.List(ctx, "u1")
			if err != nil {
				t.Fatal(err)
			}
			if got := fileStoreBoundaryTexts(persisted); !reflect.DeepEqual(got, want) {
				t.Fatalf("successful Add lost after reopen: got=%q want=%q", got, want)
			}
		})
	}
}

func fileStoreBoundaryTexts(memories []Memory) []string {
	texts := make([]string, 0, len(memories))
	for _, memory := range memories {
		texts = append(texts, memory.Text)
	}
	return texts
}

func TestFileStore_DeleteRewriteClearsPendingAppendBoundary(t *testing.T) {
	for _, keepSecond := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty_after_delete", true: "one_survivor"}[keepSecond], func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, FileStoreFilename)
			raw := `{"id":"mem_1","text":"first","user_id":"u1"}`
			if keepSecond {
				raw += "\n" + `{"id":"mem_2","text":"second","user_id":"u1"}`
			}
			if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
				t.Fatal(err)
			}
			store, err := NewFileStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := store.Delete(ctx, "mem_1"); err != nil {
				t.Fatal(err)
			}
			if err := store.Add(ctx, "new", "u1", ""); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewFileStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			persisted, err := reopened.List(ctx, "u1")
			want := []string{"new"}
			wantID := "mem_2"
			if keepSecond {
				want = []string{"second", "new"}
				wantID = "mem_3"
			}
			if err != nil || !reflect.DeepEqual(fileStoreBoundaryTexts(persisted), want) {
				t.Fatalf("delete then append did not persist: %+v err=%v", persisted, err)
			}
			if persisted[len(persisted)-1].ID != wantID {
				t.Fatalf("ID did not continue after deletion: %+v", persisted)
			}
			data, err := os.ReadFile(path)
			if err != nil || bytes.Count(data, []byte{'\n'}) != len(want) || strings.Contains(string(data), "\n\n") {
				t.Fatalf("append added an empty JSONL row: %q err=%v", data, err)
			}
		})
	}
}
