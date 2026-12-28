package mcp

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func countingFactory(count *atomic.Int32, tools []model.ToolSchema) ClientFactory {
	return func(_ context.Context) (Client, error) {
		count.Add(1)
		return &gapfillFakeClient{tools: tools}, nil
	}
}

func TestPool_LazyConnectAndReuse(t *testing.T) {
	var count atomic.Int32
	pool := NewPool()
	defer pool.CloseAll()
	if err := pool.Register("srv", countingFactory(&count, []model.ToolSchema{gapfillSchema("alpha")})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if count.Load() != 0 {
		t.Fatalf("Register must not connect, count = %d", count.Load())
	}
	if got := pool.Connected(); len(got) != 0 {
		t.Fatalf("Connected before Get = %v, want empty", got)
	}

	ctx := context.Background()
	first, err := pool.Get(ctx, "srv")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	second, err := pool.Get(ctx, "srv")
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if first != second {
		t.Fatal("Get must reuse the connected client")
	}
	if count.Load() != 1 {
		t.Fatalf("factory called %d times, want 1", count.Load())
	}
	if got := pool.Connected(); len(got) != 1 || got[0] != "srv" {
		t.Fatalf("Connected = %v, want [srv]", got)
	}
}

func TestPool_BoundedCapacity(t *testing.T) {
	var count atomic.Int32
	pool := NewPool(WithMaxClients(1))
	defer pool.CloseAll()
	_ = pool.Register("a", countingFactory(&count, nil))
	_ = pool.Register("b", countingFactory(&count, nil))
	ctx := context.Background()

	if _, err := pool.Get(ctx, "a"); err != nil {
		t.Fatalf("Get a: %v", err)
	}
	if _, err := pool.Get(ctx, "b"); err == nil {
		t.Fatal("expected capacity error connecting b")
	}
	if err := pool.Close("a"); err != nil {
		t.Fatalf("Close a: %v", err)
	}
	if _, err := pool.Get(ctx, "b"); err != nil {
		t.Fatalf("Get b after freeing a slot: %v", err)
	}
}

func TestPool_FailedConnectReleasesSlot(t *testing.T) {
	pool := NewPool(WithMaxClients(1))
	defer pool.CloseAll()
	_ = pool.Register("bad", func(_ context.Context) (Client, error) { return nil, errors.New("dial failed") })
	var count atomic.Int32
	_ = pool.Register("good", countingFactory(&count, nil))
	ctx := context.Background()

	if _, err := pool.Get(ctx, "bad"); err == nil {
		t.Fatal("expected connect error")
	}
	if _, err := pool.Get(ctx, "good"); err != nil {
		t.Fatalf("failed connect must release its slot: %v", err)
	}
}

func TestPool_Reconnect(t *testing.T) {
	var count atomic.Int32
	pool := NewPool()
	defer pool.CloseAll()
	_ = pool.Register("srv", countingFactory(&count, nil))
	ctx := context.Background()

	first, err := pool.Get(ctx, "srv")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	second, err := pool.Reconnect(ctx, "srv")
	if err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if first == second {
		t.Fatal("Reconnect must create a fresh client")
	}
	if !first.(*gapfillFakeClient).isClosed() {
		t.Fatal("Reconnect must close the previous client")
	}
	if count.Load() != 2 {
		t.Fatalf("factory called %d times, want 2", count.Load())
	}
}

func TestPool_CloseKeepsRegistration(t *testing.T) {
	var count atomic.Int32
	pool := NewPool()
	defer pool.CloseAll()
	_ = pool.Register("srv", countingFactory(&count, nil))
	ctx := context.Background()

	client, _ := pool.Get(ctx, "srv")
	if err := pool.Close("srv"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !client.(*gapfillFakeClient).isClosed() {
		t.Fatal("Close must close the client")
	}
	if got := pool.Registered(); len(got) != 1 || got[0] != "srv" {
		t.Fatalf("Close must keep registration, Registered = %v", got)
	}
	if got := pool.Connected(); len(got) != 0 {
		t.Fatalf("Connected after Close = %v, want empty", got)
	}
	if _, err := pool.Get(ctx, "srv"); err != nil {
		t.Fatalf("Get after Close must reconnect: %v", err)
	}
	if count.Load() != 2 {
		t.Fatalf("factory called %d times, want 2", count.Load())
	}
}

func TestPool_CloseAll(t *testing.T) {
	var count atomic.Int32
	pool := NewPool()
	_ = pool.Register("a", countingFactory(&count, nil))
	_ = pool.Register("b", countingFactory(&count, nil))
	ctx := context.Background()
	clientA, _ := pool.Get(ctx, "a")
	clientB, _ := pool.Get(ctx, "b")

	if err := pool.CloseAll(); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	if !clientA.(*gapfillFakeClient).isClosed() || !clientB.(*gapfillFakeClient).isClosed() {
		t.Fatal("CloseAll must close every client")
	}
	if err := pool.CloseAll(); err != nil {
		t.Fatalf("CloseAll must be idempotent: %v", err)
	}
	if _, err := pool.Get(ctx, "a"); err == nil {
		t.Fatal("Get after CloseAll must fail")
	}
	if err := pool.Register("c", countingFactory(&count, nil)); err == nil {
		t.Fatal("Register after CloseAll must fail")
	}
}

func TestPool_ConcurrentGetSingleConnect(t *testing.T) {
	var count atomic.Int32
	pool := NewPool()
	defer pool.CloseAll()
	_ = pool.Register("srv", func(_ context.Context) (Client, error) {
		count.Add(1)
		time.Sleep(20 * time.Millisecond) // widen the connect race window
		return &gapfillFakeClient{}, nil
	})

	const goroutines = 50
	clients := make(chan Client, goroutines)
	var wait sync.WaitGroup
	for range goroutines {
		wait.Add(1)
		go func() {
			defer wait.Done()
			client, err := pool.Get(context.Background(), "srv")
			if err != nil {
				t.Errorf("Get: %v", err)
				return
			}
			clients <- client
		}()
	}
	wait.Wait()
	close(clients)

	if count.Load() != 1 {
		t.Fatalf("concurrent Get connected %d times, want 1", count.Load())
	}
	var first Client
	for client := range clients {
		if first == nil {
			first = client
		} else if client != first {
			t.Fatal("concurrent Get returned different clients")
		}
	}
}

func TestPool_UnknownServer(t *testing.T) {
	pool := NewPool()
	defer pool.CloseAll()
	ctx := context.Background()
	if _, err := pool.Get(ctx, "nope"); err == nil {
		t.Fatal("Get unknown must error")
	}
	if err := pool.Close("nope"); err == nil {
		t.Fatal("Close unknown must error")
	}
	if _, err := pool.Reconnect(ctx, "nope"); err == nil {
		t.Fatal("Reconnect unknown must error")
	}
}

func TestPool_RegisterValidation(t *testing.T) {
	pool := NewPool()
	defer pool.CloseAll()
	if err := pool.Register("bad name!", countingFactory(new(atomic.Int32), nil)); err == nil {
		t.Fatal("invalid name must error")
	}
	if err := pool.Register("srv", nil); err == nil {
		t.Fatal("nil factory must error")
	}
	if err := pool.Register("srv", countingFactory(new(atomic.Int32), nil)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := pool.Register("srv", countingFactory(new(atomic.Int32), nil)); err == nil {
		t.Fatal("duplicate registration must error")
	}
}

func TestPool_Management(t *testing.T) {
	fake := &gapfillFakeClient{
		tools:     []model.ToolSchema{gapfillSchema("alpha")},
		resources: []Resource{{URI: "file:///x", Name: "x"}},
		prompts:   []Prompt{{Name: "review"}},
	}
	pool := NewPool()
	defer pool.CloseAll()
	_ = pool.Register("srv", func(_ context.Context) (Client, error) { return fake, nil })
	ctx := context.Background()

	statuses := pool.Servers()
	if len(statuses) != 1 || statuses[0].Name != "srv" || statuses[0].Connected {
		t.Fatalf("Servers before connect = %+v, want one disconnected srv", statuses)
	}

	tools, err := pool.Tools(ctx, "srv")
	if err != nil || strings.Join(toolSchemaNames(tools), ",") != "alpha" {
		t.Fatalf("Tools = %v, err = %v", toolSchemaNames(tools), err)
	}
	resources, err := pool.Resources(ctx, "srv")
	if err != nil || len(resources) != 1 || resources[0].URI != "file:///x" {
		t.Fatalf("Resources = %v, err = %v", resources, err)
	}
	prompts, err := pool.Prompts(ctx, "srv")
	if err != nil || len(prompts) != 1 || prompts[0].Name != "review" {
		t.Fatalf("Prompts = %v, err = %v", prompts, err)
	}

	statuses = pool.Servers()
	if !statuses[0].Connected {
		t.Fatalf("Servers after connect = %+v, want connected", statuses)
	}
}

func TestPool_ManagementUnsupported(t *testing.T) {
	pool := NewPool()
	defer pool.CloseAll()
	// mockMCPClient implements only Client, not ResourceLister/PromptLister.
	_ = pool.Register("bare", func(_ context.Context) (Client, error) { return &mockMCPClient{}, nil })
	ctx := context.Background()
	if _, err := pool.Resources(ctx, "bare"); err == nil {
		t.Fatal("Resources on a client without ResourceLister must error")
	}
	if _, err := pool.Prompts(ctx, "bare"); err == nil {
		t.Fatal("Prompts on a client without PromptLister must error")
	}
}

// TestPool_StdioIntegration proves the pool drives a real stdio transport and
// the management surface reads its tools/resources via the optional interfaces.
func TestPool_StdioIntegration(t *testing.T) {
	pool := NewPool()
	defer pool.CloseAll()
	_ = pool.Register("stdio", func(ctx context.Context) (Client, error) {
		return NewStdioClient(ctx, fakeMCPServerConfig())
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tools, err := pool.Tools(ctx, "stdio")
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if strings.Join(toolSchemaNames(tools), ",") != "echo" {
		t.Fatalf("stdio tools = %v, want [echo]", toolSchemaNames(tools))
	}
	resources, err := pool.Resources(ctx, "stdio")
	if err != nil || len(resources) != 1 || resources[0].URI != "file:///a.go" {
		t.Fatalf("stdio resources = %v, err = %v", resources, err)
	}
	if got := pool.Connected(); len(got) != 1 || got[0] != "stdio" {
		t.Fatalf("Connected = %v, want [stdio]", got)
	}
}
