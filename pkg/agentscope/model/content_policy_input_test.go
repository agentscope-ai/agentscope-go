package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestInputPolicyHTTPProviders(t *testing.T) {
	cases := []struct {
		name, body string
		build      func(string, bool) ChatModel
	}{
		{"deepseek", `{"error":{"code":"content_filter"}}`, func(url string, on bool) ChatModel {
			m, _ := NewDeepSeekChatModel(DeepSeekConfig{APIKey: "test", Model: "test", BaseURL: url, RaiseOnContentPolicy: on})
			return m
		}},
		{"moonshot", `{"error":{"code":"content_filter"}}`, func(url string, on bool) ChatModel {
			m, _ := NewMoonshotChatModel(MoonshotConfig{APIKey: "test", Model: "test", BaseURL: url, RaiseOnContentPolicy: on})
			return m
		}},
		{"dashscope", `{"code":"data_inspection_failed","request_id":"request"}`, func(url string, on bool) ChatModel {
			m, _ := NewDashScopeChatModel(DashScopeConfig{APIKey: "test", Model: "test", BaseURL: url, RaiseOnContentPolicy: on})
			return m
		}},
		{"minimax", `{"error":{"type":"content_filter"}}`, func(url string, on bool) ChatModel {
			m, _ := NewMiniMaxChatModel(&MiniMaxConfig{APIKey: "test", Model: "test", BaseURL: url, RaiseOnContentPolicy: on})
			return m
		}},
		{"openai", `{"error":{"code":"image_content_policy_violation"}}`, func(url string, on bool) ChatModel {
			m, _ := NewOpenAIResponseModel(&OpenAIResponseConfig{APIKey: "test", Model: "test", BaseURL: url, RaiseOnContentPolicy: on})
			return m
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400); _, _ = fmt.Fprint(w, tc.body) }))
			defer srv.Close()
			for _, on := range []bool{false, true} {
				for _, stream := range []bool{false, true} {
					m := tc.build(srv.URL, on)
					msgs := []*message.Msg{message.UserMsg("u", "hello")}
					var err error
					if stream {
						_, err = m.ChatStream(context.Background(), msgs)
					} else {
						_, err = m.Chat(context.Background(), msgs)
					}
					var policy *ContentPolicyError
					if errors.As(err, &policy) != on {
						t.Fatalf("enabled=%v stream=%v error=%v", on, stream, err)
					}
					if on {
						var status *httpx.StatusError
						if !errors.As(err, &status) || status.StatusCode != 400 || string(status.Body) != tc.body {
							t.Fatalf("lost cause: %v", err)
						}
					}
					if on && ((tc.name != "openai" && policy.Phase != PolicyPhaseInput) || (tc.name == "openai" && policy.Phase != PolicyPhaseUnknown) || policy.Provider != tc.name || policy.PartialOutput || policy.RetrySamePayload() || IsRetryableError(err)) {
						t.Fatalf("policy=%+v", policy)
					}
				}
			}
		})
	}
}

func TestNormalizeInputPolicyBoundaries(t *testing.T) {
	for _, tc := range []struct {
		provider, body string
		status         int
	}{
		{"deepseek", `{"error":{"message":"content_filter 500"}}`, 400},
		{"deepseek", `{"error":{"code":"other"}}`, 400},
		{"deepseek", `{"error":{"code":"content_filter"}}`, 403},
		{"deepseek", `invalid`, 400},
		{"other", `{"error":{"code":"content_filter"}}`, 400},
	} {
		cause := &httpx.StatusError{StatusCode: tc.status, Body: []byte(tc.body)}
		if got := normalizeContentPolicy(cause, tc.provider, true); got != cause {
			t.Fatalf("unexpected classification: %v", got)
		}
	}
}

func TestGeminiInputPolicy(t *testing.T) {
	for _, reason := range []string{"SAFETY", "BLOCKLIST", "PROHIBITED_CONTENT", "IMAGE_SAFETY", "MODEL_ARMOR", "OTHER"} {
		t.Run(reason, func(t *testing.T) {
			body := fmt.Sprintf(`{"promptFeedback":{"blockReason":%q},"usageMetadata":{"promptTokenCount":7}}`, reason)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("alt") == "sse" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: %s\n\n", body)
				} else {
					_, _ = fmt.Fprint(w, body)
				}
			}))
			defer srv.Close()
			for _, on := range []bool{false, true} {
				for _, stream := range []bool{false, true} {
					m, _ := NewGeminiChatModel(GeminiConfig{APIKey: "test", Model: "test", BaseURL: srv.URL, RaiseOnContentPolicy: on})
					msgs := []*message.Msg{message.UserMsg("u", "hi")}
					var resp *ChatResponse
					var err error
					if stream {
						var ch <-chan ChatResponse
						ch, err = m.ChatStream(context.Background(), msgs)
						if err == nil {
							for r := range ch {
								copy := r
								resp = &copy
							}
						}
					} else {
						resp, err = m.Chat(context.Background(), msgs)
					}
					if resp != nil {
						err = resp.Error
					}
					var p *ContentPolicyError
					expected := on && reason != "OTHER"
					if errors.As(err, &p) != expected {
						t.Fatalf("on=%v stream=%v err=%v", on, stream, err)
					}
					if expected && (p.Phase != PolicyPhaseInput || p.OriginalCode != reason || p.PartialOutput || resp.Usage.InputTokens != 7) {
						t.Fatalf("policy=%+v response=%+v", p, resp)
					}
				}
			}
		})
	}
}

func TestOpenAIInputPolicyReview(t *testing.T) {
	for _, code := range []string{"bio_policy", "MISALIGNMENT_POLICY_VIOLATION"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("x-request-id", "req")
			w.WriteHeader(400)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%q}}`, code)
		}))
		m, _ := NewOpenAIResponseModel(&OpenAIResponseConfig{APIKey: "test", BaseURL: srv.URL, RaiseOnContentPolicy: true})
		_, err := m.Chat(context.Background(), []*message.Msg{message.UserMsg("u", "hi")})
		srv.Close()
		var policy *ContentPolicyError
		if !errors.As(err, &policy) || !policy.RequiresReview || policy.AllowFailover() || policy.Phase != PolicyPhaseUnknown || policy.OriginalCode != code || policy.RequestID != "req" {
			t.Fatalf("policy=%+v err=%v", policy, err)
		}
	}
}

func TestGeminiInputPolicyAfterOutput(t *testing.T) {
	input := make(chan httpx.SSEEvent, 2)
	input <- httpx.SSEEvent{Data: `{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`}
	input <- httpx.SSEEvent{Data: `{"promptFeedback":{"blockReason":"SAFETY"}}`}
	close(input)
	out := make(chan ChatResponse, 3)
	processGeminiStreamWithPolicy(context.Background(), input, out, true)
	var last ChatResponse
	for resp := range out {
		last = resp
	}
	var policy *ContentPolicyError
	if !errors.As(last.Error, &policy) || !policy.PartialOutput || policy.AllowFailover() {
		t.Fatalf("policy=%+v last=%+v", policy, last)
	}
}
