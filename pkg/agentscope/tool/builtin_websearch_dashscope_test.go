package tool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func TestNewDashScopeSearchFuncValidation(t *testing.T) {
	if _, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{}); err == nil {
		t.Fatal("expected error for missing API key")
	}
	if _, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{APIKey: "k", SearchStrategy: "turbo"}); err == nil {
		t.Fatal("expected error for invalid search strategy")
	}
	if _, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{SecretAPIKey: model.NewSecretStr("k")}); err != nil {
		t.Fatalf("secret key should be accepted: %v", err)
	}
}

func TestDashScopeSearchRequestAndMapping(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody dashScopeSearchRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		payload, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(payload, &gotBody); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"output": {
				"choices": [{"message": {"role": "assistant", "content": "generated answer ignored"}}],
				"search_info": {"search_results": [
					{"title": "First", "url": "https://example.com/1", "snippet": "one", "index": 1},
					{"title": "Second", "url": "https://example.com/2", "snippet": "two", "index": 2},
					{"title": "Third", "url": "https://example.com/3", "index": 3}
				]}
			},
			"request_id": "req-1"
		}`))
	}))
	defer server.Close()

	search, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{
		APIKey:     "test-key",
		BaseURL:    server.URL + "/compatible-mode/v1",
		Model:      "qwen-plus",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	results, err := search(context.Background(), "go generics", 2)
	if err != nil {
		t.Fatalf("search: %v", err)
	}

	if gotPath != "/api/v1/services/aigc/text-generation/generation" {
		t.Errorf("path = %q (compatible-mode suffix should be normalized)", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotBody.Model != "qwen-plus" || len(gotBody.Input.Messages) != 1 || gotBody.Input.Messages[0].Content != "go generics" {
		t.Errorf("unexpected request body: %+v", gotBody)
	}
	if !gotBody.Parameters.EnableSearch || !gotBody.Parameters.SearchOptions.ForcedSearch ||
		!gotBody.Parameters.SearchOptions.EnableSource || gotBody.Parameters.SearchOptions.SearchStrategy != "standard" ||
		gotBody.Parameters.ResultFormat != "message" {
		t.Errorf("search parameters not set: %+v", gotBody.Parameters)
	}

	if len(results) != 2 {
		t.Fatalf("limit not honored: got %d results", len(results))
	}
	if results[0].Title != "First" || results[0].URL != "https://example.com/1" || results[0].Snippet != "one" {
		t.Errorf("result mapping wrong: %+v", results[0])
	}
}

func TestDashScopeSearchDefaultLimitAndEmptyResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"output": {"search_info": {"search_results": []}}}`))
	}))
	defer server.Close()

	search, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	results, err := search(context.Background(), "nothing", 0)
	if err != nil {
		t.Fatalf("empty result set should not error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected empty results, got %+v", results)
	}
}

func TestDashScopeSearchMissingSearchInfo(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"output": {"choices": [{"message": {"content": "no sources"}}]}}`))
	}))
	defer server.Close()

	search, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	_, err = search(context.Background(), "query", 5)
	if err == nil || !strings.Contains(err.Error(), "search_info") {
		t.Fatalf("expected missing-search_info error, got %v", err)
	}
}

func TestDashScopeSearchHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "InvalidApiKey", "message": "bad key"}`))
	}))
	defer server.Close()

	search, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	_, err = search(context.Background(), "query", 5)
	var statusErr *httpx.StatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 StatusError, got %v", err)
	}
}

func TestDashScopeSearchEmptyQueryAndCancel(t *testing.T) {
	search, err := NewDashScopeSearchFunc(&DashScopeSearchConfig{APIKey: "k", BaseURL: "http://127.0.0.1:0"})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if _, err := search(context.Background(), "  ", 5); err == nil {
		t.Fatal("expected error for empty query")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := search(ctx, "query", 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestNewDashScopeWebSearchToolEndToEnd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"output": {"search_info": {"search_results": [{"title": "T", "url": "https://example.com", "snippet": "s"}]}}}`))
	}))
	defer server.Close()

	tool, err := NewDashScopeWebSearchTool(&DashScopeSearchConfig{APIKey: "k", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	if tool.Name() != "web_search" || !tool.IsReadOnly() || !tool.IsConcurrencySafe() {
		t.Errorf("tool metadata wrong: %s readonly=%v concurrent=%v", tool.Name(), tool.IsReadOnly(), tool.IsConcurrencySafe())
	}
	resp, err := tool.Execute(context.Background(), map[string]any{"query": "hello"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("state = %v", resp.State)
	}
	tb, ok := resp.Content[0].(message.TextBlock)
	if !ok {
		t.Fatalf("unexpected content block: %T", resp.Content[0])
	}
	var payload struct {
		Results []SearchResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(tb.Text), &payload); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if len(payload.Results) != 1 || payload.Results[0].URL != "https://example.com" {
		t.Errorf("results lost: %s", tb.Text)
	}
}
