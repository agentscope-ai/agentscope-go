package mcp

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// ClientFactory constructs a connected MCP Client on demand. The pool calls it
// lazily on first use of a registered server and again after Reconnect. The
// factory owns construction (e.g. NewStdioClient/NewHttpClient); the pool owns
// the resulting Client's lifetime and closes it on Close/CloseAll/Reconnect.
type ClientFactory func(ctx context.Context) (Client, error)

// PoolOption configures a Pool.
type PoolOption func(*Pool)

// WithMaxClients bounds the number of simultaneously connected clients. Zero
// (the default) means unlimited. When the pool is at capacity, connecting a new
// server returns an error rather than evicting a client that may be in use;
// close a server first to free a slot.
func WithMaxClients(max int) PoolOption {
	return func(p *Pool) { p.maxClients = max }
}

// Pool is a bounded, lazy-start manager for named MCP clients. Servers are
// registered with a factory but not connected until first Get; connected
// clients are reused across calls. Pool is safe for concurrent use. It is
// additive: it wraps the existing Client interface and does not change it.
//
// Locking: mu guards the entries map, the connected count and each entry's
// client/lastUsed fields. A per-entry connectMu serializes the (potentially
// slow) factory call for one name so concurrent Get calls for the same server
// connect exactly once, without blocking other servers.
type Pool struct {
	mu         sync.Mutex
	entries    map[string]*poolEntry
	maxClients int // 0 = unlimited
	connected  int
	closed     bool
}

type poolEntry struct {
	name      string
	factory   ClientFactory
	connectMu sync.Mutex // serializes connect/reconnect/close for this entry
	client    Client     // guarded by Pool.mu
	lastUsed  time.Time  // guarded by Pool.mu
}

// NewPool creates an empty pool. Register servers, then Get them lazily.
func NewPool(opts ...PoolOption) *Pool {
	p := &Pool{entries: make(map[string]*poolEntry)}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Register associates a name with a factory. The name must be a valid MCP name
// (see ValidateMCPName). It does not connect. Registering an existing name or a
// nil factory is an error; registering after CloseAll is an error.
func (p *Pool) Register(name string, factory ClientFactory) error {
	if err := ValidateMCPName(name); err != nil {
		return err
	}
	if factory == nil {
		return fmt.Errorf("mcp pool: nil factory for %q", name)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return fmt.Errorf("mcp pool: pool is closed")
	}
	if _, exists := p.entries[name]; exists {
		return fmt.Errorf("mcp pool: server %q already registered", name)
	}
	p.entries[name] = &poolEntry{name: name, factory: factory}
	return nil
}

// Get returns the connected client for name, connecting it on first use and
// reusing it thereafter. Concurrent Get calls for the same name connect once.
// The returned client is owned by the pool; do not Close it directly (use
// Pool.Close/Reconnect/CloseAll).
func (p *Pool) Get(ctx context.Context, name string) (Client, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("mcp pool: pool is closed")
	}
	entry, ok := p.entries[name]
	if ok && entry.client != nil {
		entry.lastUsed = time.Now()
		client := entry.client
		p.mu.Unlock()
		return client, nil
	}
	p.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("mcp pool: unknown server %q", name)
	}

	entry.connectMu.Lock()
	defer entry.connectMu.Unlock()

	// Re-check after acquiring connectMu: another goroutine may have connected
	// this entry while we waited.
	p.mu.Lock()
	if entry.client != nil {
		entry.lastUsed = time.Now()
		client := entry.client
		p.mu.Unlock()
		return client, nil
	}
	p.mu.Unlock()

	return p.connectFresh(ctx, entry)
}

// connectFresh constructs and stores a new client for entry. The caller must
// hold entry.connectMu and entry.client must be nil. A slot is reserved under
// mu before the factory runs so the capacity bound holds across concurrent
// connects; the reservation is released if the factory fails.
func (p *Pool) connectFresh(ctx context.Context, entry *poolEntry) (Client, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("mcp pool: pool is closed")
	}
	if p.maxClients > 0 && p.connected >= p.maxClients {
		p.mu.Unlock()
		return nil, fmt.Errorf("mcp pool: at capacity (%d connected); close a server before connecting %q", p.maxClients, entry.name)
	}
	p.connected++
	p.mu.Unlock()

	client, err := entry.factory(ctx)
	if err != nil {
		p.mu.Lock()
		p.connected--
		p.mu.Unlock()
		return nil, fmt.Errorf("mcp pool: connect %q: %w", entry.name, err)
	}

	p.mu.Lock()
	entry.client = client
	entry.lastUsed = time.Now()
	p.mu.Unlock()
	return client, nil
}

// Reconnect closes the current client for name (if any) and connects a fresh
// one via the factory. The registration is preserved. It returns the new
// client.
func (p *Pool) Reconnect(ctx context.Context, name string) (Client, error) {
	entry, err := p.entry(name)
	if err != nil {
		return nil, err
	}
	entry.connectMu.Lock()
	defer entry.connectMu.Unlock()

	p.mu.Lock()
	old := entry.client
	entry.client = nil
	if old != nil {
		p.connected--
	}
	p.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}

	return p.connectFresh(ctx, entry)
}

// Close disconnects name and closes its client, keeping the registration so a
// later Get reconnects lazily. It is a no-op if name is not connected. Closing
// waits for an in-progress connect of the same name to finish.
func (p *Pool) Close(name string) error {
	entry, err := p.entry(name)
	if err != nil {
		return err
	}
	entry.connectMu.Lock()
	defer entry.connectMu.Unlock()

	p.mu.Lock()
	client := entry.client
	entry.client = nil
	if client != nil {
		p.connected--
	}
	p.mu.Unlock()
	if client != nil {
		return client.Close()
	}
	return nil
}

// CloseAll closes every connected client and marks the pool closed; subsequent
// Get/Register calls fail. It is idempotent and returns the first close error.
func (p *Pool) CloseAll() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	entries := make([]*poolEntry, 0, len(p.entries))
	for _, entry := range p.entries {
		entries = append(entries, entry)
	}
	p.connected = 0
	p.mu.Unlock()

	var firstErr error
	for _, entry := range entries {
		entry.connectMu.Lock()
		p.mu.Lock()
		client := entry.client
		entry.client = nil
		p.mu.Unlock()
		if client != nil {
			if err := client.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		entry.connectMu.Unlock()
	}
	return firstErr
}

// Registered returns the sorted names of all registered servers, whether or not
// they are connected.
func (p *Pool) Registered() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.entries))
	for name := range p.entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Connected returns the sorted names of servers with a live client.
func (p *Pool) Connected() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var names []string
	for name, entry := range p.entries {
		if entry.client != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// entry looks up a registered entry under mu.
func (p *Pool) entry(name string) (*poolEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, fmt.Errorf("mcp pool: pool is closed")
	}
	entry, ok := p.entries[name]
	if !ok {
		return nil, fmt.Errorf("mcp pool: unknown server %q", name)
	}
	return entry, nil
}
