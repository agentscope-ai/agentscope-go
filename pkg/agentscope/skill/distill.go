package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// Turn is one message in a session transcript.
type Turn struct {
	Role string
	Name string
	Text string
}

// DistillRequest describes the session to distill into a skill.
type DistillRequest struct {
	SessionID string
	Focus     string
	Turns     []Turn
}

// Summarizer condenses a distillation prompt into a skill draft JSON document
// with name, description, category and instructions fields.
type Summarizer interface {
	Summarize(ctx context.Context, prompt string) (string, error)
}

// SummarizerFunc adapts a function to the Summarizer interface.
type SummarizerFunc func(ctx context.Context, prompt string) (string, error)

// Summarize calls the wrapped function.
func (f SummarizerFunc) Summarize(ctx context.Context, prompt string) (string, error) {
	return f(ctx, prompt)
}

// Draft is a generated skill ready for review and installation.
type Draft struct {
	Name        string
	Description string
	Category    string
	Markdown    string
}

// Install writes the draft into the agent's store partition via Add and
// returns the directory name used.
func (d *Draft) Install(store *Store, agentID string) (string, error) {
	if d == nil {
		return "", fmt.Errorf("%w: draft is nil", ErrInvalidInput)
	}
	if store == nil {
		return "", fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	return store.Add(agentID, d.Name, d.Description, d.Category, d.Markdown)
}

// Distiller generates skill drafts from session transcripts using an injectable
// Summarizer, so generation is testable without a live model.
type Distiller struct {
	summarizer Summarizer
}

const (
	distillTurnCharLimit  = 2000
	distillTotalCharLimit = 12000
)

// NewDistiller creates a distiller. A nil summarizer is rejected; use
// HeuristicSummarizer for an offline, deterministic summarizer.
func NewDistiller(summarizer Summarizer) (*Distiller, error) {
	if summarizer == nil {
		return nil, fmt.Errorf("%w: summarizer is required", ErrInvalidInput)
	}
	return &Distiller{summarizer: summarizer}, nil
}

// Distill turns a session transcript into a skill draft. Empty turns are
// dropped; the prompt keeps the newest turns within per-turn and total character
// budgets. The summarizer must answer with a JSON draft object.
func (d *Distiller) Distill(ctx context.Context, req DistillRequest) (*Draft, error) {
	turns := make([]Turn, 0, len(req.Turns))
	for _, turn := range req.Turns {
		if strings.TrimSpace(turn.Text) != "" {
			turns = append(turns, turn)
		}
	}
	if len(turns) == 0 {
		return nil, fmt.Errorf("%w: transcript has no non-empty turns", ErrInvalidInput)
	}
	raw, err := d.summarizer.Summarize(ctx, buildDistillPrompt(req, turns))
	if err != nil {
		return nil, fmt.Errorf("skill: summarize session: %w", err)
	}
	return parseDraft(raw)
}

func buildDistillPrompt(req DistillRequest, turns []Turn) string {
	lines := make([]string, 0, len(turns))
	for _, turn := range turns {
		text := turn.Text
		if len(text) > distillTurnCharLimit {
			text = truncateUTF8(text, distillTurnCharLimit) + "...[truncated]"
		}
		role := truncateUTF8(turn.Role, 64)
		name := truncateUTF8(turn.Name, 64)
		lines = append(lines, fmt.Sprintf("%s (%s): %s", role, name, text))
	}
	start := len(lines)
	total := 0
	for index := len(lines) - 1; index >= 0; index-- {
		if total+len(lines[index]) > distillTotalCharLimit {
			break
		}
		total += len(lines[index])
		start = index
	}

	var sb strings.Builder
	sb.WriteString("Distill the following session transcript into a reusable skill. ")
	sb.WriteString("Respond with ONLY a JSON object with string fields: ")
	sb.WriteString(`{"name": "...", "description": "...", "category": "...", "instructions": "..."}. `)
	sb.WriteString("The instructions must be markdown steps another agent can follow.")
	if req.SessionID != "" {
		sb.WriteString("\nSession: " + req.SessionID)
	}
	if req.Focus != "" {
		sb.WriteString("\nFocus: " + req.Focus)
	}
	if start > 0 {
		sb.WriteString("\nOlder turns were omitted to fit the prompt budget.")
	}
	sb.WriteString("\nTranscript:\n")
	sb.WriteString(strings.Join(lines[start:], "\n"))
	return sb.String()
}

// truncateUTF8 cuts s to at most limit bytes without splitting a UTF-8 rune.
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut]
}

func parseDraft(raw string) (*Draft, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "```") {
		if index := strings.Index(text, "\n"); index >= 0 {
			text = text[index+1:]
		}
		text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "```"))
	}
	var payload struct {
		Name         string `json:"name"`
		Description  string `json:"description"`
		Category     string `json:"category"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return nil, fmt.Errorf("%w: summarizer returned invalid draft JSON: %v", ErrInvalidInput, err)
	}
	if strings.TrimSpace(payload.Name) == "" ||
		strings.TrimSpace(payload.Description) == "" ||
		strings.TrimSpace(payload.Instructions) == "" {
		return nil, fmt.Errorf("%w: draft needs name, description and instructions", ErrInvalidInput)
	}
	return &Draft{
		Name:        payload.Name,
		Description: payload.Description,
		Category:    payload.Category,
		Markdown:    payload.Instructions,
	}, nil
}

// ModelSummarizer adapts a ChatModel to the Summarizer interface. The model is
// caller-owned; no provider is contacted until Summarize is called.
func ModelSummarizer(chatModel model.ChatModel) Summarizer {
	return SummarizerFunc(func(ctx context.Context, prompt string) (string, error) {
		if chatModel == nil {
			return "", fmt.Errorf("%w: chat model is required", ErrInvalidInput)
		}
		resp, err := chatModel.Chat(ctx, []*message.Msg{message.NewMsg("user", message.RoleUser, prompt)})
		if err != nil {
			return "", err
		}
		if resp == nil {
			return "", fmt.Errorf("skill: model returned no response")
		}
		var sb strings.Builder
		for _, block := range resp.Content {
			if text, ok := block.(message.TextBlock); ok {
				sb.WriteString(text.Text)
			}
		}
		return sb.String(), nil
	})
}

// HeuristicSummarizer is an offline, deterministic Summarizer. It derives the
// skill name from the first user turn, the description from that turn's text,
// and numbered instructions from the assistant turns. It makes no model calls.
var HeuristicSummarizer = SummarizerFunc(func(_ context.Context, prompt string) (string, error) {
	marker := "Transcript:\n"
	index := strings.Index(prompt, marker)
	if index < 0 {
		return "", fmt.Errorf("skill: heuristic summarizer found no transcript section")
	}
	var goal string
	var steps []string
	for _, line := range strings.Split(prompt[index+len(marker):], "\n") {
		role, text, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		if strings.HasPrefix(role, "user") && goal == "" {
			goal = text
		}
		if strings.HasPrefix(role, "assistant") {
			steps = append(steps, text)
		}
	}
	if goal == "" {
		return "", fmt.Errorf("skill: heuristic summarizer found no user turn")
	}
	description := goal
	if len(description) > 200 {
		description = description[:200]
	}
	var sb strings.Builder
	sb.WriteString("# Steps\n\n")
	if len(steps) == 0 {
		sb.WriteString("1. Review the session goal and act on it.\n")
	}
	for stepIndex, step := range steps {
		fmt.Fprintf(&sb, "%d. %s\n", stepIndex+1, step)
	}
	payload := map[string]string{
		"name":         heuristicName(goal),
		"description":  description,
		"category":     "distilled",
		"instructions": sb.String(),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(data), nil
})

func heuristicName(goal string) string {
	words := strings.Fields(goal)
	if len(words) > 4 {
		words = words[:4]
	}
	name := SkillDirName(strings.Join(words, " "))
	if name == "skill" {
		name = "distilled-session"
	}
	return name
}
