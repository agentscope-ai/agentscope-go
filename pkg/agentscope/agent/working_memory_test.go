package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func seedWorkingContext(a *UnifiedAgent, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := 0; i < n; i++ {
		a.state.Context = append(a.state.Context, message.UserMsg("u", "message body"))
	}
}

func hasFact(facts []WorkingFact, key, value string) bool {
	for _, f := range facts {
		if f.Key == key && f.Value == value {
			return true
		}
	}
	return false
}

func TestWorkingMemoryRetainedAcrossCompaction(t *testing.T) {
	var calls int32
	extractor := func(_ context.Context, msgs []*message.Msg) ([]WorkingFact, error) {
		atomic.AddInt32(&calls, 1)
		if len(msgs) == 0 {
			t.Error("extractor saw no discarded messages")
		}
		return []WorkingFact{{Key: "target", Value: "/tmp/a.go"}}, nil
	}
	mock := &compressionMockModel{tokenCount: 30000, contextSize: 32000}
	a := NewUnifiedAgent("wm", "sys", mock,
		WithContextConfig(&ContextConfig{TriggerRatio: 0.8, ReserveRatio: 0.1}),
		WithWorkingMemory(WorkingMemoryConfig{Extractor: extractor}),
	)
	seedWorkingContext(a, 4)
	if err := a.compressContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&calls) == 0 {
		t.Fatal("extractor never ran during compaction")
	}
	if !hasFact(a.WorkingFacts(), "target", "/tmp/a.go") {
		t.Fatalf("fact not retained: %+v", a.WorkingFacts())
	}
	var found bool
	for _, msg := range a.prepareModelInput(context.Background()) {
		if strings.Contains(msgText(msg), "[Working memory]") {
			found = true
		}
	}
	if !found {
		t.Fatal("retained facts not injected into model input after compaction")
	}
}

func TestWorkingMemoryFallbackRetention(t *testing.T) {
	var calls int32
	extractor := func(context.Context, []*message.Msg) ([]WorkingFact, error) {
		atomic.AddInt32(&calls, 1)
		return []WorkingFact{{Key: "k", Value: "v"}}, nil
	}
	mock := &compressionMockModel{tokenCount: 30000, contextSize: 32000, chatErr: errors.New("summary failed")}
	a := NewUnifiedAgent("wm", "sys", mock,
		WithContextConfig(&ContextConfig{TriggerRatio: 0.8, ReserveRatio: 0.1}),
		WithWorkingMemory(WorkingMemoryConfig{Extractor: extractor}),
	)
	seedWorkingContext(a, 4)
	if err := a.compressContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&calls) == 0 {
		t.Fatal("extractor never ran on the truncation fallback")
	}
	if !hasFact(a.WorkingFacts(), "k", "v") {
		t.Fatalf("fact not retained on fallback: %+v", a.WorkingFacts())
	}
}

func TestWorkingMemoryExtractorErrorDoesNotBlock(t *testing.T) {
	extractor := func(context.Context, []*message.Msg) ([]WorkingFact, error) {
		return nil, errors.New("extractor down")
	}
	mock := &compressionMockModel{tokenCount: 30000, contextSize: 32000}
	a := NewUnifiedAgent("wm", "sys", mock,
		WithContextConfig(&ContextConfig{TriggerRatio: 0.8, ReserveRatio: 0.1}),
		WithWorkingMemory(WorkingMemoryConfig{Extractor: extractor}),
	)
	seedWorkingContext(a, 4)
	if err := a.compressContext(context.Background()); err != nil {
		t.Fatalf("extractor error blocked compaction: %v", err)
	}
	if len(a.WorkingFacts()) != 0 {
		t.Fatal("failed extraction produced facts")
	}
	a.mu.Lock()
	summary := a.state.Summary
	a.mu.Unlock()
	if summary == "" {
		t.Fatal("compaction did not complete despite extractor error")
	}
}

func TestWorkingMemoryStrictCompactionRetention(t *testing.T) {
	var calls int32
	extractor := func(context.Context, []*message.Msg) ([]WorkingFact, error) {
		atomic.AddInt32(&calls, 1)
		return []WorkingFact{{Key: "strict", Value: "kept"}}, nil
	}
	mock := &compressionMockModel{tokenCount: 30000, contextSize: 32000}
	a := NewUnifiedAgent("wm", "sys", mock,
		WithContextConfig(&ContextConfig{ContextSize: 32000, TriggerRatio: 0.8, ReserveRatio: 0.1}),
		WithWorkingMemory(WorkingMemoryConfig{Extractor: extractor}),
	)
	seedWorkingContext(a, 4)
	changed, err := a.CompactStrict(context.Background(), CompactStrictOptions{})
	if err != nil || !changed {
		t.Fatalf("CompactStrict = (%v, %v)", changed, err)
	}
	if atomic.LoadInt32(&calls) == 0 || !hasFact(a.WorkingFacts(), "strict", "kept") {
		t.Fatalf("strict compaction did not retain facts: %+v", a.WorkingFacts())
	}
}

func TestWorkingMemoryPrecompressRetention(t *testing.T) {
	var calls int32
	var seenLen int32
	extractor := func(_ context.Context, msgs []*message.Msg) ([]WorkingFact, error) {
		atomic.AddInt32(&calls, 1)
		atomic.StoreInt32(&seenLen, int32(len(msgs)))
		return []WorkingFact{{Key: "pre", Value: "kept"}}, nil
	}
	mock := &compressionMockModel{tokenCount: 100, contextSize: 32000}
	a := NewUnifiedAgent("wm", "sys", mock,
		WithContextConfig(&ContextConfig{TriggerRatio: 0.8, ReserveRatio: 0.1}),
		WithWorkingMemory(WorkingMemoryConfig{Extractor: extractor}),
	)
	seedWorkingContext(a, 3)
	a.mu.Lock()
	last := a.state.Context[2]
	a.pendingPrecompress = &precompressResult{
		summary: "covers everything", snapshotLen: 3, reservedLen: 0,
		lastMsg: last, lastMsgID: last.ID, prefix: contextDigest(a.state.Context[:3]),
	}
	a.mu.Unlock()
	if !a.applyReadyPrecompress(context.Background()) {
		t.Fatal("ready precompress not applied")
	}
	if atomic.LoadInt32(&calls) == 0 || atomic.LoadInt32(&seenLen) != 3 {
		t.Fatalf("precompress discard not extracted: calls=%d seen=%d", calls, seenLen)
	}
	if !hasFact(a.WorkingFacts(), "pre", "kept") {
		t.Fatalf("precompress fact not retained: %+v", a.WorkingFacts())
	}
}

func TestWorkingMemoryBoundsAndDedup(t *testing.T) {
	a := NewUnifiedAgent("wm", "sys", &compressionMockModel{},
		WithWorkingMemory(WorkingMemoryConfig{
			Extractor:     func(context.Context, []*message.Msg) ([]WorkingFact, error) { return nil, nil },
			MaxFacts:      2,
			MaxValueRunes: 10,
		}),
	)
	a.mergeWorkingFacts([]WorkingFact{
		{Key: "a", Value: strings.Repeat("x", 50)},
		{Key: " ", Value: "skipped"},
		{Key: "b", Value: "  "},
		{Key: "b", Value: "second"},
		{Key: "c", Value: "third"},
	})
	facts := a.WorkingFacts()
	if len(facts) != 2 {
		t.Fatalf("fact count = %d, want 2 (eviction)", len(facts))
	}
	if facts[0].Key != "b" || facts[1].Key != "c" {
		t.Fatalf("eviction order wrong: %+v", facts)
	}
	if facts[0].Value != "second" {
		t.Fatalf("dedup did not replace value: %+v", facts[0])
	}
	a.mergeWorkingFacts([]WorkingFact{{Key: "d", Value: "fourth"}})
	facts = a.WorkingFacts()
	if len(facts) != 2 || facts[0].Key != "c" || facts[1].Key != "d" {
		t.Fatalf("FIFO eviction wrong: %+v", facts)
	}
	a.mergeWorkingFacts([]WorkingFact{{Key: "long", Value: strings.Repeat("y", 100)}})
	for _, f := range a.WorkingFacts() {
		if len([]rune(f.Value)) > 10 {
			t.Fatalf("value not bounded: %q", f.Value)
		}
	}
}

func TestWorkingMemoryCheckpointRoundTrip(t *testing.T) {
	state := &AgentState{
		SchemaVersion: 1,
		SessionID:     "s",
		WorkingFacts:  []WorkingFact{{Key: "k", Value: "v"}},
	}
	if v := state.checkpointSchemaVersion(); v != 1 {
		t.Fatalf("working facts raised schema version to %d, want 1", v)
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var back AgentState
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if !hasFact(back.WorkingFacts, "k", "v") {
		t.Fatalf("facts lost in checkpoint round trip: %+v", back.WorkingFacts)
	}
}

func TestWorkingMemoryInjectionOrder(t *testing.T) {
	a := NewUnifiedAgent("wm", "sys", &compressionMockModel{},
		WithWorkingMemory(WorkingMemoryConfig{Extractor: func(context.Context, []*message.Msg) ([]WorkingFact, error) { return nil, nil }}),
		WithPlanTool(),
	)
	a.mu.Lock()
	a.state.Summary = "sum"
	a.state.WorkingFacts = []WorkingFact{{Key: "k", Value: "v"}}
	a.state.Plan = []tool.PlanItem{{Step: "s", Status: tool.PlanStatusPending}}
	a.mu.Unlock()
	msgs := a.prepareModelInput(context.Background())
	summaryIdx, factsIdx, planIdx := -1, -1, -1
	for i, msg := range msgs {
		text := msgText(msg)
		switch {
		case strings.Contains(text, "[Previous context summary]"):
			summaryIdx = i
		case strings.Contains(text, "[Working memory]"):
			factsIdx = i
		case strings.Contains(text, "[Current plan]"):
			planIdx = i
		}
	}
	if summaryIdx < 0 || factsIdx < 0 || planIdx < 0 {
		t.Fatalf("missing injected messages: summary=%d facts=%d plan=%d", summaryIdx, factsIdx, planIdx)
	}
	if !(summaryIdx < factsIdx && factsIdx < planIdx) {
		t.Fatalf("injection order wrong: summary=%d facts=%d plan=%d", summaryIdx, factsIdx, planIdx)
	}
}

func TestWorkingMemoryConcurrentMerge(t *testing.T) {
	a := NewUnifiedAgent("wm", "sys", &compressionMockModel{},
		WithWorkingMemory(WorkingMemoryConfig{
			Extractor: func(context.Context, []*message.Msg) ([]WorkingFact, error) { return nil, nil },
			MaxFacts:  8,
		}),
	)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				a.mergeWorkingFacts([]WorkingFact{{Key: "k", Value: "v"}})
				_ = a.WorkingFacts()
			}
		}(i)
	}
	wg.Wait()
	if got := len(a.WorkingFacts()); got > 8 {
		t.Fatalf("concurrent merge exceeded bound: %d", got)
	}
}

func TestWorkingFactsAccessorSnapshot(t *testing.T) {
	a := NewUnifiedAgent("wm", "sys", &compressionMockModel{},
		WithWorkingMemory(WorkingMemoryConfig{Extractor: func(context.Context, []*message.Msg) ([]WorkingFact, error) { return nil, nil }}),
	)
	a.mergeWorkingFacts([]WorkingFact{{Key: "k", Value: "v"}})
	snapshot := a.WorkingFacts()
	snapshot[0].Value = "mutated"
	if a.WorkingFacts()[0].Value != "v" {
		t.Fatal("accessor returned an alias of the state")
	}
}

func TestWithWorkingMemoryNilExtractorPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on nil extractor")
		}
	}()
	WithWorkingMemory(WorkingMemoryConfig{})
}
