package tool

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// DashScope search backend endpoint contract (documented, not live-verified):
//
//	POST {BaseURL}/api/v1/services/aigc/text-generation/generation
//	Authorization: Bearer <API key>
//	{
//	  "model": "<qwen model>",
//	  "input": {"messages": [{"role": "user", "content": "<query>"}]},
//	  "parameters": {
//	    "result_format": "message",
//	    "enable_search": true,
//	    "search_options": {
//	      "forced_search": true,
//	      "enable_source": true,
//	      "search_strategy": "standard" | "pro"
//	    }
//	  }
//	}
//
// The response carries output.search_info.search_results, a ranked list of
// {title, url, snippet, site_name, index}. The generated answer text is
// ignored; only the search sources are returned. A response without
// search_info is treated as an error because the model or endpoint did not
// honor enable_search.
//
// Live-provider testing has NOT been performed for this backend; the unit
// tests exercise an httptest-mocked HTTP boundary only.

const defaultDashScopeSearchBaseURL = "https://dashscope.aliyuncs.com"

// DashScopeSearchConfig configures the built-in DashScope web search backend.
type DashScopeSearchConfig struct {
	APIKey       string
	SecretAPIKey model.SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL      string          // default: https://dashscope.aliyuncs.com (native API root)
	Model        string          // default: "qwen-flash"; must support enable_search

	// SearchStrategy is "standard" (default) or "pro".
	SearchStrategy string

	HTTPClient *http.Client
}

// NewDashScopeSearchFunc builds a SearchFunc backed by DashScope's
// search-augmented generation API. The returned func is safe for concurrent
// use. It keeps the same ranking/limit semantics as NewWebSearchTool expects:
// results are truncated to limit (values <= 0 use the default limit).
func NewDashScopeSearchFunc(cfg *DashScopeSearchConfig) (SearchFunc, error) {
	apiKey := model.ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("tool: dashscope search requires an API key")
	}
	if cfg.Model == "" {
		cfg.Model = "qwen-flash"
	}
	switch cfg.SearchStrategy {
	case "":
		cfg.SearchStrategy = "standard"
	case "standard", "pro":
	default:
		return nil, fmt.Errorf("tool: dashscope search strategy must be \"standard\" or \"pro\", got %q", cfg.SearchStrategy)
	}
	baseURL := normalizeDashScopeNativeBaseURL(cfg.BaseURL)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	url := baseURL + "/api/v1/services/aigc/text-generation/generation"
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + apiKey,
	}

	return func(ctx context.Context, query string, limit int) ([]SearchResult, error) {
		if strings.TrimSpace(query) == "" {
			return nil, fmt.Errorf("dashscope search: query is required")
		}
		if limit <= 0 {
			limit = defaultSearchLimit
		}
		reqBody := dashScopeSearchRequest{
			Model: cfg.Model,
			Input: dashScopeSearchInput{
				Messages: []dashScopeSearchMessage{{Role: "user", Content: query}},
			},
			Parameters: dashScopeSearchParameters{
				ResultFormat: "message",
				EnableSearch: true,
				SearchOptions: dashScopeSearchOptions{
					ForcedSearch:   true,
					EnableSource:   true,
					SearchStrategy: cfg.SearchStrategy,
				},
			},
		}
		var resp dashScopeSearchResponse
		if err := httpx.DoJSONRequest(ctx, client, http.MethodPost, url, reqBody, &resp, headers); err != nil {
			return nil, fmt.Errorf("dashscope search: %w", err)
		}
		if resp.Output.SearchInfo == nil {
			return nil, fmt.Errorf("dashscope search: response missing search_info (model %q may not support enable_search)", cfg.Model)
		}
		results := make([]SearchResult, 0, len(resp.Output.SearchInfo.SearchResults))
		for _, hit := range resp.Output.SearchInfo.SearchResults {
			if len(results) >= limit {
				break
			}
			results = append(results, SearchResult{
				Title:   hit.Title,
				URL:     hit.URL,
				Snippet: hit.Snippet,
			})
		}
		return results, nil
	}, nil
}

// NewDashScopeWebSearchTool is a convenience wrapper that builds the
// web_search tool with the built-in DashScope backend.
func NewDashScopeWebSearchTool(cfg *DashScopeSearchConfig) (Tool, error) {
	search, err := NewDashScopeSearchFunc(cfg)
	if err != nil {
		return nil, err
	}
	return NewWebSearchTool(search), nil
}

// normalizeDashScopeNativeBaseURL converts a compatible-mode endpoint into
// the native API root, mirroring the Python ASR adapter's base resolution.
func normalizeDashScopeNativeBaseURL(baseURL string) string {
	normalized := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if normalized == "" {
		return defaultDashScopeSearchBaseURL
	}
	const compatibleSuffix = "/compatible-mode/v1"
	return strings.TrimSuffix(normalized, compatibleSuffix)
}

// --- wire types ---

type dashScopeSearchRequest struct {
	Model      string                    `json:"model"`
	Input      dashScopeSearchInput      `json:"input"`
	Parameters dashScopeSearchParameters `json:"parameters"`
}

type dashScopeSearchInput struct {
	Messages []dashScopeSearchMessage `json:"messages"`
}

type dashScopeSearchMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type dashScopeSearchParameters struct {
	ResultFormat  string                 `json:"result_format"`
	EnableSearch  bool                   `json:"enable_search"`
	SearchOptions dashScopeSearchOptions `json:"search_options"`
}

type dashScopeSearchOptions struct {
	ForcedSearch   bool   `json:"forced_search"`
	EnableSource   bool   `json:"enable_source"`
	SearchStrategy string `json:"search_strategy"`
}

type dashScopeSearchResponse struct {
	Output struct {
		SearchInfo *struct {
			SearchResults []struct {
				Title   string `json:"title"`
				URL     string `json:"url"`
				Snippet string `json:"snippet"`
			} `json:"search_results"`
		} `json:"search_info"`
	} `json:"output"`
}
