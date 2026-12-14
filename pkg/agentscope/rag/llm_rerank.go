package rag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// LLMReranker scores query-document relevance with a ChatModel instead of a
// cross-encoder service (upstream #1975). The model is shown the query and a
// numbered candidate list and must return a structured 0..1 score per
// candidate; results are cached per (query, document) so repeated queries in
// one session do not re-burn tokens. Zero new dependencies: it rides the
// existing model.ChatModel + GenerateStructuredOutput machinery.
//
// Trade-offs versus a real cross-encoder: higher latency and token cost per
// uncached batch, and scores are only as calibrated as the judge model —
// fine for precision-oriented two-stage retrieval over small candidate sets
// (RerankedIndex's FetchMultiplier keeps those small by default).
type LLMReranker struct {
	model          model.ChatModel
	maxDocChars    int
	maxPromptRunes int
	cacheMax       int
	prompt         string

	mu    sync.Mutex
	cache map[string]float64
}

// LLMRerankerOption configures NewLLMReranker.
type LLMRerankerOption func(*LLMReranker)

// WithLLMRerankerDocChars caps how many characters of each document enter
// the judge prompt (default 512). Longer documents are truncated.
func WithLLMRerankerDocChars(n int) LLMRerankerOption {
	return func(r *LLMReranker) {
		if n > 0 {
			r.maxDocChars = n
		}
	}
}

// WithLLMRerankerPromptRunes caps the whole judge prompt in runes (default
// 24000, roughly 6k tokens). The per-document budget is reduced as needed so
// every candidate still enters the call — dropping candidates silently would
// leave them scored 0 and sink them in the ranking. If the instruction,
// query, labels and one rune per nonempty uncached document cannot fit,
// Rerank returns an error without calling the model.
func WithLLMRerankerPromptRunes(n int) LLMRerankerOption {
	return func(r *LLMReranker) {
		if n > 0 {
			r.maxPromptRunes = n
		}
	}
}

// WithLLMRerankerCacheMax sets the score-cache capacity (default 512
// entries). Overflow drops the whole cache — rerank scores are advisory and
// recomputing is always safe.
func WithLLMRerankerCacheMax(n int) LLMRerankerOption {
	return func(r *LLMReranker) {
		if n > 0 {
			r.cacheMax = n
		}
	}
}

// WithLLMRerankerPrompt overrides the judge instruction (default asks for
// 0..1 relevance scores).
func WithLLMRerankerPrompt(p string) LLMRerankerOption {
	return func(r *LLMReranker) {
		if strings.TrimSpace(p) != "" {
			r.prompt = p
		}
	}
}

const defaultLLMRerankPrompt = "You are a relevance judge for a retrieval pipeline. Score how relevant each candidate document is to the query, from 0 (irrelevant) to 1 (directly answers the query). Judge each candidate independently; do not compare candidates against each other."

// NewLLMReranker creates a Reranker backed by the given chat model.
func NewLLMReranker(m model.ChatModel, opts ...LLMRerankerOption) *LLMReranker {
	r := &LLMReranker{
		model:          m,
		maxDocChars:    512,
		maxPromptRunes: 24000,
		cacheMax:       512,
		prompt:         defaultLLMRerankPrompt,
		cache:          map[string]float64{},
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

var llmRerankSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"scores": {
			"type": "array",
			"items": {
				"type": "object",
				"properties": {
					"index": {"type": "integer", "description": "0-based candidate index"},
					"score": {"type": "number", "description": "relevance from 0 to 1"}
				},
				"required": ["index", "score"]
			}
		}
	},
	"required": ["scores"]
}`)

// Rerank implements Reranker. Cached documents are scored without a model
// call; the remaining candidates are judged in ONE batched call. Input is
// never mutated; output is sorted by descending score and capped at topN.
func (r *LLMReranker) Rerank(ctx context.Context, query string, docs []Document, topN int) ([]ScoredDocument, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	if topN <= 0 || topN > len(docs) {
		topN = len(docs)
	}

	scores := make([]float64, len(docs))
	needJudge := make([]int, 0, len(docs))
	for i, d := range docs {
		key := llmRerankCacheKey(query, d)
		r.mu.Lock()
		s, ok := r.cache[key]
		r.mu.Unlock()
		if ok {
			scores[i] = s
		} else {
			needJudge = append(needJudge, i)
		}
	}

	if len(needJudge) > 0 {
		judged, err := r.judge(ctx, query, docs, needJudge)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		if len(r.cache) >= r.cacheMax {
			r.cache = map[string]float64{}
		}
		for pos, idx := range needJudge {
			scores[idx] = judged[pos]
			if len(r.cache) < r.cacheMax {
				r.cache[llmRerankCacheKey(query, docs[idx])] = judged[pos]
			}
		}
		r.mu.Unlock()
	}

	out := make([]ScoredDocument, 0, len(docs))
	for i, d := range docs {
		out = append(out, ScoredDocument{Document: d, Score: scores[i]})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	if len(out) > topN {
		out = out[:topN]
	}
	return out, nil
}

// truncateRunes keeps at most n source runes. A positive share also
// bounds the result including the ellipsis. With only one rune to spare,
// keep the first source character instead of a bare ellipsis.
func truncateRunes(s string, n, share int) string {
	seen, previous := 0, 0
	for i := range s {
		if seen == share && share > 0 {
			if share == 1 {
				return s[:i]
			}
			return s[:previous] + "…"
		}
		if seen == n {
			return s[:i] + "…"
		}
		previous = i
		seen++
	}
	return s
}

// judge scores the candidates at the given doc indexes in one model call.
func (r *LLMReranker) judge(ctx context.Context, query string, docs []Document, idxs []int) ([]float64, error) {
	var sb strings.Builder
	sb.WriteString(r.prompt)
	sb.WriteString("\n\nQuery: ")
	sb.WriteString(query)
	sb.WriteString("\n\nCandidates:\n")
	// Reserve the exact header and row framing before sharing the rest.
	remaining := r.maxPromptRunes - utf8.RuneCountInString(sb.String())
	nonempty := 0
	for pos, di := range idxs {
		remaining -= len(strconv.Itoa(pos)) + len("[] \n")
		if docs[di].Content != "" {
			nonempty++
		}
		if remaining < nonempty {
			return nil, fmt.Errorf("llm rerank: prompt limit of %d runes too small for query and %d candidates", r.maxPromptRunes, len(idxs))
		}
	}

	// Count only up to the point where an excerpt would be cut. One
	// more rune accounts for the ellipsis, without copying large inputs.
	spare := remaining
	for _, di := range idxs {
		n := 0
		for range docs[di].Content {
			spare--
			n++
			if spare < 0 || n > r.maxDocChars {
				break
			}
		}
		if spare < 0 {
			break
		}
	}

	// Keep uneven excerpts intact whenever they fit together.
	share := 0
	if spare < 0 {
		share = remaining / nonempty
	}
	for pos, di := range idxs {
		content := truncateRunes(docs[di].Content, r.maxDocChars, share)
		sb.WriteString("[")
		sb.WriteString(strconv.Itoa(pos))
		sb.WriteString("] ")
		sb.WriteString(content)
		sb.WriteString("\n")
	}

	raw, err := model.GenerateStructuredOutput(ctx, r.model,
		[]*message.Msg{message.UserMsg("user", sb.String())}, llmRerankSchema)
	if err != nil {
		return nil, fmt.Errorf("llm rerank: %w", err)
	}

	var parsed struct {
		Scores []struct {
			Index int     `json:"index"`
			Score float64 `json:"score"`
		} `json:"scores"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("llm rerank: parse judge result: %w", err)
	}

	out := make([]float64, len(idxs))
	for _, s := range parsed.Scores {
		if s.Index < 0 || s.Index >= len(idxs) {
			continue
		}
		score := s.Score
		if score < 0 {
			score = 0
		} else if score > 1 {
			score = 1
		}
		out[s.Index] = score
	}
	return out, nil
}

func llmRerankCacheKey(query string, d Document) string {
	sum := sha256.Sum256([]byte(query + "\x00" + d.ID + "\x00" + d.Content))
	return hex.EncodeToString(sum[:16])
}
