package credential

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestFileStoreRoundTripAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ctx := context.Background()

	if _, err := store.Get(ctx, "svc", "acct"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Get absent = %v, want ErrSecretNotFound", err)
	}
	if err := store.Delete(ctx, "svc", "acct"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Delete absent = %v, want ErrSecretNotFound", err)
	}

	secret := []byte("refresh-token-value")
	if err := store.Set(ctx, "svc", "acct", secret); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := store.Get(ctx, "svc", "acct")
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("Get = %q, %v", got, err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("read dir: %v (%d entries)", err, len(entries))
	}
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Errorf("dir perms = %o, want 700", dirInfo.Mode().Perm())
		}
		fileInfo, err := entries[0].Info()
		if err != nil {
			t.Fatalf("file info: %v", err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Errorf("file perms = %o, want 600", fileInfo.Mode().Perm())
		}
	}

	if err := store.Set(ctx, "svc", "acct", []byte("rotated")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	got, _ = store.Get(ctx, "svc", "acct")
	if string(got) != "rotated" {
		t.Errorf("overwrite lost: %q", got)
	}
	if err := store.Delete(ctx, "svc", "acct"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, "svc", "acct"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Get after delete = %v", err)
	}
}

func TestFileStoreValidationAndCancel(t *testing.T) {
	if _, err := NewFileStore(""); err == nil {
		t.Fatal("expected error for empty dir")
	}
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.Set(ctx, "s", "a", []byte("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("Set canceled = %v", err)
	}
	if _, err := store.Get(ctx, "s", "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Get canceled = %v", err)
	}
	if err := store.Delete(ctx, "s", "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete canceled = %v", err)
	}
}

func TestFileStoreConcurrent(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iteration := 0; iteration < 20; iteration++ {
				if err := store.Set(ctx, "svc", "acct", []byte("value")); err != nil {
					t.Errorf("Set: %v", err)
					return
				}
				if _, err := store.Get(ctx, "svc", "acct"); err != nil {
					t.Errorf("Get: %v", err)
					return
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestSaveLoadOAuthToken(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ctx := context.Background()
	token := OAuthToken{
		AccessToken:  "at",
		RefreshToken: "rt",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour).UTC().Truncate(time.Second),
	}
	if err := SaveOAuthToken(ctx, store, "agentscope", "openai", &token); err != nil {
		t.Fatalf("SaveOAuthToken: %v", err)
	}
	restored, err := LoadOAuthToken(ctx, store, "agentscope", "openai")
	if err != nil {
		t.Fatalf("LoadOAuthToken: %v", err)
	}
	if restored.AccessToken != token.AccessToken || restored.RefreshToken != token.RefreshToken ||
		!restored.Expiry.Equal(token.Expiry) {
		t.Errorf("restored = %+v, want %+v", restored, token)
	}
	if err := DeleteOAuthToken(ctx, store, "agentscope", "openai"); err != nil {
		t.Fatalf("DeleteOAuthToken: %v", err)
	}
	if _, err := LoadOAuthToken(ctx, store, "agentscope", "openai"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Load after delete = %v", err)
	}
}
