package skill

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func sampleTranscript() DistillRequest {
	return DistillRequest{
		SessionID: "session-1",
		Focus:     "deployment",
		Turns: []Turn{
			{Role: "user", Name: "alice", Text: "Deploy the service to staging"},
			{Role: "assistant", Name: "bot", Text: "Run the build, then apply the manifest."},
			{Role: "user", Name: "alice", Text: "   "},
		},
	}
}

func TestDistill_MockSummarizerGeneratesInstallableSkill(t *testing.T) {
	store := NewStore(t.TempDir())
	summarizer := SummarizerFunc(func(_ context.Context, prompt string) (string, error) {
		if !strings.Contains(prompt, "Deploy the service to staging") {
			t.Errorf("prompt missing transcript: %s", prompt)
		}
		if !strings.Contains(prompt, "deployment") {
			t.Errorf("prompt missing focus: %s", prompt)
		}
		return `{"name":"staging-deploy","description":"Deploy to staging","category":"ops","instructions":"# Steps\n\n1. Build.\n2. Apply."}`, nil
	})
	distiller, err := NewDistiller(summarizer)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := distiller.Distill(context.Background(), sampleTranscript())
	if err != nil {
		t.Fatal(err)
	}
	if draft.Name != "staging-deploy" || draft.Category != "ops" {
		t.Fatalf("unexpected draft: %+v", draft)
	}
	dirName, err := draft.Install(store, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if dirName != "staging-deploy" {
		t.Fatalf("unexpected dir name %q", dirName)
	}

	manager := NewSkillManager()
	if err := manager.LoadAgentFromStore(store, "agent-1"); err != nil {
		t.Fatal(err)
	}
	loaded, ok := manager.GetForAgent("agent-1", "staging-deploy")
	if !ok || !strings.Contains(loaded.Markdown, "1. Build.") {
		t.Fatalf("generated skill did not load: %+v", loaded)
	}
}

func TestDistill_FencedJSONAccepted(t *testing.T) {
	summarizer := SummarizerFunc(func(_ context.Context, _ string) (string, error) {
		return "```json\n{\"name\":\"x\",\"description\":\"d\",\"instructions\":\"do it\"}\n```", nil
	})
	distiller, err := NewDistiller(summarizer)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := distiller.Distill(context.Background(), sampleTranscript())
	if err != nil {
		t.Fatal(err)
	}
	if draft.Name != "x" || draft.Markdown != "do it" {
		t.Fatalf("unexpected draft: %+v", draft)
	}
}

func TestDistill_InvalidDrafts(t *testing.T) {
	cases := map[string]string{
		"not json":          "here is your skill",
		"missing name":      `{"description":"d","instructions":"i"}`,
		"missing body":      `{"name":"n","description":"d"}`,
		"blank description": `{"name":"n","description":"  ","instructions":"i"}`,
	}
	for label, response := range cases {
		t.Run(label, func(t *testing.T) {
			distiller, err := NewDistiller(SummarizerFunc(func(_ context.Context, _ string) (string, error) {
				return response, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := distiller.Distill(context.Background(), sampleTranscript()); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("want ErrInvalidInput, got %v", err)
			}
		})
	}
}

func TestDistill_EmptyTranscript(t *testing.T) {
	distiller, err := NewDistiller(HeuristicSummarizer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := distiller.Distill(context.Background(), DistillRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("want ErrInvalidInput, got %v", err)
	}
	if _, err := distiller.Distill(context.Background(), DistillRequest{Turns: []Turn{{Role: "user", Text: "  "}}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("whitespace-only transcript should fail, got %v", err)
	}
}

func TestDistill_SummarizerErrorPropagates(t *testing.T) {
	boom := errors.New("model unavailable")
	distiller, err := NewDistiller(SummarizerFunc(func(_ context.Context, _ string) (string, error) {
		return "", boom
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := distiller.Distill(context.Background(), sampleTranscript()); !errors.Is(err, boom) {
		t.Fatalf("want wrapped summarizer error, got %v", err)
	}
}

func TestNewDistiller_NilSummarizer(t *testing.T) {
	if _, err := NewDistiller(nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("want ErrInvalidInput, got %v", err)
	}
}

func TestDistill_PromptBudgetKeepsNewestTurns(t *testing.T) {
	var captured string
	distiller, err := NewDistiller(SummarizerFunc(func(_ context.Context, prompt string) (string, error) {
		captured = prompt
		return `{"name":"n","description":"d","instructions":"i"}`, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	req := DistillRequest{}
	for index := 0; index < 40; index++ {
		req.Turns = append(req.Turns, Turn{
			Role: "user",
			Name: "alice",
			Text: strings.Repeat("x", 2500) + " marker-" + strings.Repeat("y", 10),
		})
	}
	req.Turns = append(req.Turns, Turn{Role: "user", Name: "alice", Text: "newest turn"})
	if _, err := distiller.Distill(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(captured, "newest turn") {
		t.Fatal("newest turn must be kept")
	}
	if !strings.Contains(captured, "Older turns were omitted") {
		t.Fatal("truncation should be noted")
	}
	if !strings.Contains(captured, "...[truncated]") {
		t.Fatal("oversized turns should be truncated")
	}
	_, transcript, _ := strings.Cut(captured, "Transcript:\n")
	if len(transcript) > distillTotalCharLimit+200 {
		t.Fatalf("transcript section exceeds budget: %d chars", len(transcript))
	}
}

func TestHeuristicSummarizer_OfflineDistillInstalls(t *testing.T) {
	store := NewStore(t.TempDir())
	distiller, err := NewDistiller(HeuristicSummarizer)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := distiller.Distill(context.Background(), sampleTranscript())
	if err != nil {
		t.Fatal(err)
	}
	if draft.Name != "deploy-the-service-to" {
		t.Fatalf("unexpected heuristic name %q", draft.Name)
	}
	if !strings.Contains(draft.Markdown, "1. Run the build") {
		t.Fatalf("assistant steps missing: %s", draft.Markdown)
	}
	if _, err := draft.Install(store, ""); err != nil {
		t.Fatal(err)
	}
	skills, err := store.List("")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != draft.Name {
		t.Fatalf("heuristic skill not installed: %+v", skills)
	}
}

type fakeChatModel struct {
	reply string
	err   error
}

func (f *fakeChatModel) Chat(_ context.Context, _ []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: f.reply}},
		IsLast:  true,
	}, nil
}

func (f *fakeChatModel) ChatStream(_ context.Context, _ []*message.Msg, _ ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (f *fakeChatModel) CountTokens(_ []*message.Msg, _ []model.ToolSchema) int { return 0 }

func TestModelSummarizer(t *testing.T) {
	reply := `{"name":"n","description":"d","instructions":"i"}`
	distiller, err := NewDistiller(ModelSummarizer(&fakeChatModel{reply: reply}))
	if err != nil {
		t.Fatal(err)
	}
	draft, err := distiller.Distill(context.Background(), sampleTranscript())
	if err != nil {
		t.Fatal(err)
	}
	if draft.Name != "n" {
		t.Fatalf("unexpected draft: %+v", draft)
	}

	boom := errors.New("chat failed")
	distiller, err = NewDistiller(ModelSummarizer(&fakeChatModel{err: boom}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := distiller.Distill(context.Background(), sampleTranscript()); !errors.Is(err, boom) {
		t.Fatalf("want chat error, got %v", err)
	}
}

func TestDraft_InstallNilChecks(t *testing.T) {
	var nilDraft *Draft
	if _, err := nilDraft.Install(NewStore(t.TempDir()), ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil draft: want ErrInvalidInput, got %v", err)
	}
	draft := &Draft{Name: "n", Description: "d", Markdown: "i"}
	if _, err := draft.Install(nil, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil store: want ErrInvalidInput, got %v", err)
	}
}

func TestModelSummarizer_NilModel(t *testing.T) {
	distiller, err := NewDistiller(ModelSummarizer(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := distiller.Distill(context.Background(), sampleTranscript()); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil model: want ErrInvalidInput, got %v", err)
	}
}

func TestDistill_TruncationKeepsUTF8Valid(t *testing.T) {
	var captured string
	distiller, err := NewDistiller(SummarizerFunc(func(_ context.Context, prompt string) (string, error) {
		captured = prompt
		return `{"name":"n","description":"d","instructions":"i"}`, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	req := DistillRequest{Turns: []Turn{
		{Role: "user", Name: "alice", Text: strings.Repeat("非", 1500)},
	}}
	if _, err := distiller.Distill(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(captured) {
		t.Fatal("prompt truncation split a UTF-8 rune")
	}
	if !strings.Contains(captured, "...[truncated]") {
		t.Fatal("oversized multibyte turn should be truncated")
	}
}

func TestHeuristicSummarizer_DescriptionTruncationKeepsUTF8Valid(t *testing.T) {
	distiller, err := NewDistiller(HeuristicSummarizer)
	if err != nil {
		t.Fatal(err)
	}
	goal := strings.Repeat("测", 100) // 300 bytes: a 200-byte cut splits a rune.
	draft, err := distiller.Distill(context.Background(), DistillRequest{Turns: []Turn{
		{Role: "user", Name: "alice", Text: goal},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(draft.Description) {
		t.Fatal("description contains invalid UTF-8")
	}
	if strings.ContainsRune(draft.Description, utf8.RuneError) {
		t.Fatal("description truncation produced a replacement rune")
	}
	if want := strings.Repeat("测", 66); draft.Description != want {
		t.Fatalf("description should be cut at the last whole rune (198 bytes), got %d bytes", len(draft.Description))
	}
}
