package credential

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// SecureStore is the bounded interface for secret persistence (OS keychain or
// a fallback). Implementations must be safe for concurrent use. Get returns
// ErrSecretNotFound when the secret does not exist.
type SecureStore interface {
	Set(ctx context.Context, service, account string, secret []byte) error
	Get(ctx context.Context, service, account string) ([]byte, error)
	Delete(ctx context.Context, service, account string) error
}

// ErrSecretNotFound is returned by SecureStore.Get/Delete for absent secrets.
var ErrSecretNotFound = errors.New("credential: secret not found")

// FileStore is a file-based SecureStore fallback for tests and headless
// environments. Secrets are stored as plaintext files with 0600 permissions
// inside a 0700 directory; this is NOT equivalent to OS-keychain protection.
// Use OSKeychain where a platform keychain is available.
type FileStore struct {
	dir string
	mu  sync.Mutex
}

// NewFileStore creates (if needed) the store directory with 0700 permissions.
func NewFileStore(dir string) (*FileStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("credential: file store directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("credential: create file store dir: %w", err)
	}
	return &FileStore{dir: dir}, nil
}

func (s *FileStore) path(service, account string) string {
	digest := sha256.Sum256([]byte(service + "\x00" + account))
	return filepath.Join(s.dir, hex.EncodeToString(digest[:])+".secret")
}

// Set writes the secret atomically with 0600 permissions.
func (s *FileStore) Set(ctx context.Context, service, account string, secret []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("credential: create temp secret: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("credential: chmod secret: %w", err)
	}
	if _, err := tmp.Write(secret); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("credential: write secret: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("credential: close secret: %w", err)
	}
	if err := os.Rename(tmpName, s.path(service, account)); err != nil {
		return fmt.Errorf("credential: store secret: %w", err)
	}
	return nil
}

// Get reads a secret, returning ErrSecretNotFound when absent.
func (s *FileStore) Get(ctx context.Context, service, account string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.path(service, account))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrSecretNotFound
		}
		return nil, fmt.Errorf("credential: read secret: %w", err)
	}
	return data, nil
}

// Delete removes a secret, returning ErrSecretNotFound when absent.
func (s *FileStore) Delete(ctx context.Context, service, account string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(s.path(service, account)); err != nil {
		if os.IsNotExist(err) {
			return ErrSecretNotFound
		}
		return fmt.Errorf("credential: delete secret: %w", err)
	}
	return nil
}

// SaveOAuthToken persists a token as JSON in a SecureStore.
func SaveOAuthToken(ctx context.Context, store SecureStore, service, account string, token *OAuthToken) error {
	data, err := json.Marshal(token)
	if err != nil {
		return fmt.Errorf("credential: marshal token: %w", err)
	}
	return store.Set(ctx, service, account, data)
}

// LoadOAuthToken restores a token from a SecureStore.
func LoadOAuthToken(ctx context.Context, store SecureStore, service, account string) (OAuthToken, error) {
	data, err := store.Get(ctx, service, account)
	if err != nil {
		return OAuthToken{}, err
	}
	var token OAuthToken
	if err := json.Unmarshal(data, &token); err != nil {
		return OAuthToken{}, fmt.Errorf("credential: decode stored token: %w", err)
	}
	if token.AccessToken == "" {
		return OAuthToken{}, fmt.Errorf("credential: stored token missing access_token")
	}
	return token, nil
}

// DeleteOAuthToken removes a stored token.
func DeleteOAuthToken(ctx context.Context, store SecureStore, service, account string) error {
	return store.Delete(ctx, service, account)
}
