package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	redisIndexTestPrefix  = "item14"
	redisIndexTestSession = "shared-session"
	redisIndexTestKey     = redisIndexTestPrefix + ":msgidx:" + redisIndexTestSession
)

type mockAtomicRedisClient struct {
	*mockRedisClient
}

func (c *mockAtomicRedisClient) UpdateKey(ctx context.Context, key string, _ time.Duration, update func([]byte) ([]byte, error)) (bool, error) {
	c.mu.Lock()
	current, exists := c.data[key]
	c.mu.Unlock()
	if exists {
		current = append([]byte{}, current...)
	}
	next, err := update(current)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	latest, stillExists := c.data[key]
	if stillExists != exists || !bytes.Equal(latest, current) {
		return false, nil
	}
	c.data[key] = bytes.Clone(next)
	return true, nil
}

type testRedisAtomicClient struct {
	RedisClient
	updateKey func(context.Context, string, time.Duration, func([]byte) ([]byte, error)) (bool, error)
}

func (c *testRedisAtomicClient) UpdateKey(ctx context.Context, key string, ttl time.Duration, update func([]byte) ([]byte, error)) (bool, error) {
	return c.updateKey(ctx, key, ttl, update)
}

func newTestRedisIndexStorage(t *testing.T, client RedisClient, ttl time.Duration) *RedisFullStorage {
	t.Helper()
	writer, err := NewRedisFullStorage(RedisConfig{
		KeyPrefix: redisIndexTestPrefix,
		TTL:       ttl,
		Dial: func(RedisConfig) (RedisClient, error) {
			return client, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return writer
}

func TestRedisFullStorage_RequiresDial(t *testing.T) {
	store, err := NewRedisFullStorage(RedisConfig{Addr: "127.0.0.1:0"})
	if store != nil || err == nil || err.Error() != "redis full storage: Dial function is required" {
		t.Fatalf("NewRedisFullStorage without Dial = %v, %v, want a missing Dial error", store, err)
	}
}

func TestRedisFullStorage_ConcurrentAppendAcrossInstances(t *testing.T) {
	server := &mockAtomicRedisClient{newMockRedisClient()}
	testRedisFullStorageConcurrentAppendAcrossInstances(t, server, server)
}

func testRedisFullStorageConcurrentAppendAcrossInstances(t *testing.T, first, second RedisClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const ttl = time.Minute
	messageKey := func(id string) string {
		return redisIndexTestPrefix + ":msg:" + redisIndexTestSession + ":" + id
	}

	// Seed the persisted format directly so the test also exercises old data.
	for _, id := range []string{"old-b", "old-a"} {
		data, err := json.Marshal(&MessageRecord{ID: id, SessionID: redisIndexTestSession, Content: id})
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Set(ctx, messageKey(id), data, ttl); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.Set(ctx, redisIndexTestKey, []byte("[\"old-b\",\"old-a\"]"), ttl); err != nil {
		t.Fatal(err)
	}

	var readers, attempts, conflicts atomic.Int32
	release := make(chan struct{})
	newWriter := func(client RedisClient) *RedisFullStorage {
		t.Helper()
		updater, ok := client.(RedisAtomicUpdater)
		if !ok {
			t.Fatal("test client does not support atomic updates")
		}
		var firstRead sync.Once
		wrapped := &testRedisAtomicClient{
			RedisClient: client,
			updateKey: func(ctx context.Context, key string, ttl time.Duration, update func([]byte) ([]byte, error)) (bool, error) {
				attempts.Add(1)
				applied, err := updater.UpdateKey(ctx, key, ttl, func(current []byte) ([]byte, error) {
					// Hold each writer's first snapshot until both have read the same index.
					firstRead.Do(func() {
						if readers.Add(1) == 2 {
							close(release)
						}
						select {
						case <-release:
						case <-ctx.Done():
						}
					})
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					return update(current)
				})
				if !applied && err == nil {
					conflicts.Add(1)
				}
				return applied, err
			},
		}
		return newTestRedisIndexStorage(t, wrapped, ttl)
	}

	writers := []*RedisFullStorage{newWriter(first), newWriter(second)}
	ids := []string{"new-1", "new-2"}
	results := make(chan error, len(writers))
	for i, writer := range writers {
		id := ids[i]
		go func() {
			results <- writer.AppendMessage(ctx, &MessageRecord{ID: id, SessionID: redisIndexTestSession, Content: id})
		}()
	}
	for range writers {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("AppendMessage: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if gotAttempts, gotConflicts := attempts.Load(), conflicts.Load(); gotAttempts != 3 || gotConflicts != 1 {
		t.Errorf("index attempts = %d, conflicts = %d; want 3 attempts with one conflict", gotAttempts, gotConflicts)
	}

	for _, id := range ids {
		reverse, err := first.Get(ctx, redisIndexTestPrefix+":msgrev:"+id)
		if err != nil || string(reverse) != messageKey(id) {
			t.Errorf("reverse key for %q = %q, %v; want %q", id, reverse, err, messageKey(id))
		}
		msg, err := writers[1].LoadMessage(ctx, id)
		if err != nil || msg == nil || msg.ID != id || msg.Content != id {
			t.Errorf("LoadMessage(%q) = %+v, %v", id, msg, err)
		}
	}
	history, err := writers[0].ListMessages(ctx, redisIndexTestSession)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(history))
	for _, msg := range history {
		got = append(got, msg.ID)
	}
	if len(got) != 4 || !slices.Equal(got[:2], []string{"old-b", "old-a"}) ||
		!slices.Contains(got[2:], ids[0]) || !slices.Contains(got[2:], ids[1]) {
		t.Errorf("history = %v; want [old-b old-a] followed by new-1 and new-2 in either order", got)
	}
}

func TestRedisFullStorage_AtomicIndexCreatesMissingKeyWithTTL(t *testing.T) {
	for name, ttl := range map[string]time.Duration{"expires": time.Minute, "persistent": 0} {
		t.Run(name, func(t *testing.T) {
			server := &mockAtomicRedisClient{newMockRedisClient()}
			attempts := 0
			client := &testRedisAtomicClient{
				RedisClient: server,
				updateKey: func(ctx context.Context, key string, expiration time.Duration, update func([]byte) ([]byte, error)) (bool, error) {
					attempts++
					if key != redisIndexTestKey || expiration != ttl {
						t.Errorf("UpdateKey(%q, %v); want key %q with TTL %v", key, expiration, redisIndexTestKey, ttl)
					}
					return server.UpdateKey(ctx, key, expiration, update)
				},
			}
			ctx := context.Background()
			writer := newTestRedisIndexStorage(t, client, ttl)
			if err := writer.AppendMessage(ctx, &MessageRecord{ID: "first", SessionID: redisIndexTestSession}); err != nil {
				t.Fatal(err)
			}
			index, err := server.Get(ctx, redisIndexTestKey)
			if err != nil || string(index) != "[\"first\"]" || attempts != 1 {
				t.Errorf("created index %s, error = %v, attempts = %d; want [\"first\"] in one attempt", index, err, attempts)
			}
		})
	}
}

func TestRedisFullStorage_AtomicIndexPreservesMalformedData(t *testing.T) {
	ctx := context.Background()
	server := &mockAtomicRedisClient{newMockRedisClient()}
	malformed := []byte("[\"older\"")
	if err := server.Set(ctx, redisIndexTestKey, malformed, time.Minute); err != nil {
		t.Fatal(err)
	}
	writer := newTestRedisIndexStorage(t, server, time.Minute)
	if err := writer.AppendMessage(ctx, &MessageRecord{ID: "new", SessionID: redisIndexTestSession}); err == nil {
		t.Error("AppendMessage succeeded on malformed index")
	}
	got, err := server.Get(ctx, redisIndexTestKey)
	if err != nil || !bytes.Equal(got, malformed) {
		t.Errorf("index = %q, %v; want unchanged %q", got, err, malformed)
	}
}

func TestRedisFullStorage_AtomicIndexRetryPolicy(t *testing.T) {
	backendError := errors.New("connection lost during update")
	for _, tt := range []struct {
		name     string
		attempt  func(context.CancelFunc) error
		wantErr  error
		attempts int
	}{
		{"ambiguous failure", func(context.CancelFunc) error { return backendError }, backendError, 1},
		{"contention limit", func(context.CancelFunc) error { return nil }, nil, 8},
		{"canceled", func(cancel context.CancelFunc) error { cancel(); return nil }, context.Canceled, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server := newMockRedisClient()
			initial := []byte("[\"older\"]")
			if err := server.Set(ctx, redisIndexTestKey, initial, time.Minute); err != nil {
				t.Fatal(err)
			}
			attempts := 0
			client := &testRedisAtomicClient{
				RedisClient: server,
				updateKey: func(context.Context, string, time.Duration, func([]byte) ([]byte, error)) (bool, error) {
					attempts++
					if attempts > tt.attempts {
						return false, errors.New("unexpected extra attempt")
					}
					return false, tt.attempt(cancel)
				},
			}
			writer := newTestRedisIndexStorage(t, client, time.Minute)
			err := writer.AppendMessage(ctx, &MessageRecord{ID: "new", SessionID: redisIndexTestSession})
			if err == nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) {
				t.Errorf("AppendMessage error = %v; want failure with cause %v", err, tt.wantErr)
			}
			if attempts != tt.attempts {
				t.Errorf("update attempts = %d; want %d", attempts, tt.attempts)
			}
			got, err := server.Get(context.Background(), redisIndexTestKey)
			if err != nil || !bytes.Equal(got, initial) {
				t.Errorf("index = %q, %v; want unchanged %q", got, err, initial)
			}
		})
	}
}
