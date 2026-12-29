package arena

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// arenaMockModel returns a canned final answer (no tool calls), driving a real
// UnifiedAgent reply to completion.
type arenaMockModel struct {
	answer string
	err    error
	delay  time.Duration
	calls  atomic.Int64
}

func (m *arenaMockModel) Chat(ctx context.Context, _ []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	m.calls.Add(1)
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if m.err != nil {
		return nil, m.err
	}
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: m.answer}},
		IsLast:  true,
	}, nil
}

func (m *arenaMockModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *arenaMockModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 0 }

// longestJudge scores each successful solution by output length.
func longestJudge() Judge {
	return JudgeFunc(func(_ context.Context, _ string, solutions []Solution) (Verdict, error) {
		scores := make(map[string]float64)
		winner := ""
		best := -1
		for _, s := range solutions {
			score := float64(len(s.Output))
			scores[s.Candidate] = score
			if s.Err == nil && int(score) > best {
				best = int(score)
				winner = s.Candidate
			}
		}
		if winner == "" {
			return Verdict{}, errors.New("no successful solution")
		}
		return Verdict{Winner: winner, Scores: scores, Reason: "longest answer"}, nil
	})
}

func TestArenaSelectsWinnerViaJudge(t *testing.T) {
	candidates := []Candidate{
		{Name: "short", Model: &arenaMockModel{answer: "ok"}},
		{Name: "long", Model: &arenaMockModel{answer: "a much longer and better answer"}},
		{Name: "mid", Model: &arenaMockModel{answer: "medium answer"}},
	}
	result, err := New(WithJudge(longestJudge())).Run(context.Background(), "solve it", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Winner != "long" {
		t.Fatalf("winner = %q, want long", result.Winner)
	}
	if len(result.Solutions) != 3 {
		t.Fatalf("solutions = %d, want 3", len(result.Solutions))
	}
	if result.Verdict.Scores["long"] <= result.Verdict.Scores["short"] {
		t.Fatalf("scores not ordered: %v", result.Verdict.Scores)
	}
	if result.Merged {
		t.Fatal("no merger configured; Merged must be false")
	}
	// Solutions are returned in candidate order.
	if result.Solutions[0].Candidate != "short" || result.Solutions[2].Candidate != "mid" {
		t.Fatalf("solutions not in candidate order: %+v", result.Solutions)
	}
}

func TestArenaDefaultJudgeFirstSuccess(t *testing.T) {
	candidates := []Candidate{
		{Name: "first", Model: &arenaMockModel{answer: "one"}},
		{Name: "second", Model: &arenaMockModel{answer: "two"}},
	}
	result, err := New().Run(context.Background(), "task", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Winner != "first" {
		t.Fatalf("default judge winner = %q, want first", result.Winner)
	}
}

func TestArenaRecordsCandidateError(t *testing.T) {
	boom := errors.New("model exploded")
	candidates := []Candidate{
		{Name: "bad", Model: &arenaMockModel{err: boom}},
		{Name: "good", Model: &arenaMockModel{answer: "works"}},
	}
	result, err := New(WithJudge(longestJudge())).Run(context.Background(), "task", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Winner != "good" {
		t.Fatalf("winner = %q, want good", result.Winner)
	}
	var bad *Solution
	for i := range result.Solutions {
		if result.Solutions[i].Candidate == "bad" {
			bad = &result.Solutions[i]
		}
	}
	if bad == nil || bad.Err == nil {
		t.Fatalf("failed candidate must be recorded with its error: %+v", bad)
	}
}

type recordingMerger struct {
	mu     sync.Mutex
	winner string
	task   string
	err    error
}

func (m *recordingMerger) MergeWinner(_ context.Context, task string, winner Solution) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.task = task
	m.winner = winner.Candidate
	return m.err
}

func TestArenaMergesWinner(t *testing.T) {
	merger := &recordingMerger{}
	candidates := []Candidate{
		{Name: "a", Model: &arenaMockModel{answer: "short"}},
		{Name: "b", Model: &arenaMockModel{answer: "the longer winning answer"}},
	}
	result, err := New(WithJudge(longestJudge()), WithWorktreeMerger(merger)).Run(context.Background(), "task", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !result.Merged {
		t.Fatal("expected Merged=true with a merger configured")
	}
	if merger.winner != "b" || merger.task != "task" {
		t.Fatalf("merger got winner=%q task=%q", merger.winner, merger.task)
	}
}

func TestArenaMergeErrorPropagates(t *testing.T) {
	merger := &recordingMerger{err: errors.New("merge conflict")}
	candidates := []Candidate{{Name: "a", Model: &arenaMockModel{answer: "x"}}}
	result, err := New(WithWorktreeMerger(merger)).Run(context.Background(), "task", candidates)
	if err == nil || !strings.Contains(err.Error(), "merge conflict") {
		t.Fatalf("expected merge error, got %v", err)
	}
	if result == nil || result.Merged {
		t.Fatalf("result should be present and unmerged on merge failure: %+v", result)
	}
}

func TestArenaValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := New().Run(ctx, "t", nil); err == nil {
		t.Fatal("expected error for no candidates")
	}
	dup := []Candidate{
		{Name: "a", Model: &arenaMockModel{}},
		{Name: "a", Model: &arenaMockModel{}},
	}
	if _, err := New().Run(ctx, "t", dup); err == nil {
		t.Fatal("expected error for duplicate names")
	}
	noModel := []Candidate{{Name: "a"}}
	if _, err := New().Run(ctx, "t", noModel); err == nil {
		t.Fatal("expected error for nil model")
	}
	noName := []Candidate{{Model: &arenaMockModel{}}}
	if _, err := New().Run(ctx, "t", noName); err == nil {
		t.Fatal("expected error for empty name")
	}
}

func TestArenaJudgeUnknownWinner(t *testing.T) {
	judge := JudgeFunc(func(context.Context, string, []Solution) (Verdict, error) {
		return Verdict{Winner: "ghost"}, nil
	})
	candidates := []Candidate{{Name: "a", Model: &arenaMockModel{answer: "x"}}}
	if _, err := New(WithJudge(judge)).Run(context.Background(), "t", candidates); err == nil {
		t.Fatal("expected error for unknown winner")
	}
}

func TestArenaRunsCandidatesConcurrently(t *testing.T) {
	// Each model waits until all candidates have started, proving parallelism.
	const count = 3
	var started atomic.Int64
	gate := make(chan struct{})
	var once sync.Once
	candidates := make([]Candidate, count)
	for i := range candidates {
		gm := &gatingModel{started: &started, gate: gate, once: &once, total: count}
		candidates[i] = Candidate{Name: string(rune('a' + i)), Model: gm}
	}
	result, err := New(WithTimeout(5*time.Second)).Run(context.Background(), "t", candidates)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Solutions) != count {
		t.Fatalf("solutions = %d, want %d", len(result.Solutions), count)
	}
}

// gatingModel blocks every Chat until all candidates have entered Chat.
type gatingModel struct {
	started *atomic.Int64
	gate    chan struct{}
	once    *sync.Once
	total   int64
}

func (m *gatingModel) Chat(ctx context.Context, _ []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	if m.started.Add(1) == m.total {
		m.once.Do(func() { close(m.gate) })
	}
	select {
	case <-m.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}},
		IsLast:  true,
	}, nil
}

func (m *gatingModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (m *gatingModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 0 }
