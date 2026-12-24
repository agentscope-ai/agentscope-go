package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestGeminiWireFormatToolChoice(t *testing.T) {
	tools := []ToolSchema{
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "read_file",
				Description: "Read a file",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			},
		},
		{
			Type: "function",
			Function: ToolFunction{
				Name:        "write_file",
				Description: "Write a file",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			},
		},
	}

	both := []string{"read_file", "write_file"}
	cases := []struct {
		name      string
		tools     []ToolSchema
		choice    *ToolChoice
		wantDecls []string // declared functions; nil means no tools field
		wantMode  string   // "" means no tool_config
		wantNames []string
	}{
		{"none disables function calling while keeping declarations", tools, &ToolChoice{Mode: "none"}, both, "NONE", nil},
		{"auto maps to AUTO", tools, &ToolChoice{Mode: "auto"}, both, "AUTO", nil},
		{"auto with whitelist declares only its tools", tools, &ToolChoice{Mode: "auto", Tools: []string{"write_file"}}, []string{"write_file"}, "AUTO", nil},
		{"required maps to ANY with whitelist", tools, &ToolChoice{Mode: "required", Tools: []string{"read_file"}}, both, "ANY", []string{"read_file"}},
		{"empty mode with whitelist declares only its tools and forces no call", tools, &ToolChoice{Tools: []string{"write_file"}}, []string{"write_file"}, "", nil},
		{"whitelist without a declared tool omits tools", tools, &ToolChoice{Mode: "auto", Tools: []string{"unknown"}}, nil, "", nil},
		{"named tool maps to ANY with single allowed name", tools, &ToolChoice{Mode: "read_file"}, both, "ANY", []string{"read_file"}},
		{"nil tool choice omits tool_config", tools, nil, both, "", nil},
		{"empty tool choice omits tool_config", tools, &ToolChoice{}, both, "", nil},
		{"no tools omits tool_config even with choice", nil, &ToolChoice{Mode: "none"}, nil, "", nil},
	}

	for i := range 2 * len(cases) {
		tc, stream := cases[i/2], i%2 == 1
		name := tc.name + "/chat"
		if stream {
			name = tc.name + "/stream"
		}
		t.Run(name, func(t *testing.T) {
			var gotReq geminiRequest
			var rawWire map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode raw: %v", err)
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				_ = json.Unmarshal(body, &gotReq)
				_ = json.Unmarshal(body, &rawWire)
				const resp = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " + resp + "\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(resp))
			}))
			t.Cleanup(srv.Close)

			m, err := NewGeminiChatModel(GeminiConfig{APIKey: "test-key", BaseURL: srv.URL, Model: "gemini-2.5-flash"})
			if err != nil {
				t.Fatal(err)
			}
			var opts []CallOption
			if len(tc.tools) > 0 {
				opts = append(opts, WithTools(tc.tools))
			}
			if tc.choice != nil {
				opts = append(opts, WithToolChoice(tc.choice))
			}
			msgs := []*message.Msg{message.UserMsg("u", "hi")}
			if stream {
				ch, err := m.ChatStream(context.Background(), msgs, opts...)
				if err != nil {
					t.Fatalf("ChatStream: %v", err)
				}
				for r := range ch {
					if r.Error != nil {
						t.Fatalf("ChatStream response: %v", r.Error)
					}
				}
			} else if _, err := m.Chat(context.Background(), msgs, opts...); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			var decls []string
			for _, group := range gotReq.Tools {
				for _, d := range group.FunctionDeclarations {
					decls = append(decls, d.Name)
				}
			}
			if _, sent := rawWire["tools"]; !slices.Equal(decls, tc.wantDecls) || sent != (tc.wantDecls != nil) {
				t.Errorf("declared functions = %v (tools sent: %v), want %v", decls, sent, tc.wantDecls)
			}
			if tc.wantMode == "" {
				if cfg, ok := rawWire["tool_config"]; ok {
					t.Fatalf("raw wire unexpectedly contains tool_config: %v", cfg)
				}
				return
			}
			if gotReq.ToolConfig == nil || gotReq.ToolConfig.FunctionCallingConfig == nil {
				t.Fatalf("tool_config missing in wire body: %v", rawWire)
			}
			fc := gotReq.ToolConfig.FunctionCallingConfig
			if fc.Mode != tc.wantMode || !slices.Equal(fc.AllowedFunctionNames, tc.wantNames) {
				t.Errorf("function_calling_config = {Mode:%q Allowed:%v}, want {Mode:%q Allowed:%v}",
					fc.Mode, fc.AllowedFunctionNames, tc.wantMode, tc.wantNames)
			}
		})
	}
}

// TestGeminiStructuredOutputAfterRejectedForcedCall: GenerateStructuredOutput
// starts with a forced call, which Gemini may reject for a schema it accepts
// in AUTO mode. Only such a rejection moves on to the next strategy.
func TestGeminiStructuredOutputAfterRejectedForcedCall(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		message   string
		wantModes []string
		wantErr   bool
	}{
		{"schema rejected in mode ANY", http.StatusBadRequest, "Request contains an invalid argument.", []string{"ANY", "AUTO"}, false},
		{"context limit", http.StatusBadRequest, "The input token count exceeds the maximum number of tokens allowed.", []string{"ANY"}, true},
		{"permission denied", http.StatusForbidden, "denied", []string{"ANY"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var modes []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req geminiRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ToolConfig == nil {
					t.Errorf("request without tool_config: %v", err)
					http.Error(w, "bad request", http.StatusForbidden)
					return
				}
				mode := req.ToolConfig.FunctionCallingConfig.Mode
				modes = append(modes, mode)
				w.Header().Set("Content-Type", "application/json")
				if mode == "ANY" {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":{"status":"ERROR","message":"` + tc.message + `"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"generate_structured_output","args":{"x":1}}}]},"finishReason":"STOP"}]}`))
			}))
			t.Cleanup(srv.Close)
			m, err := NewGeminiChatModel(GeminiConfig{APIKey: "test-key", BaseURL: srv.URL, Model: "gemini-2.5-flash"})
			if err != nil {
				t.Fatal(err)
			}
			out, err := GenerateStructuredOutput(context.Background(), m, []*message.Msg{message.UserMsg("u", "hi")},
				json.RawMessage(`{"type":"object","properties":{"x":{"type":"integer"}}}`))
			if !slices.Equal(modes, tc.wantModes) {
				t.Errorf("modes = %v, want %v", modes, tc.wantModes)
			}
			if tc.wantErr {
				var status *httpx.StatusError
				if !errors.As(err, &status) || status.StatusCode != tc.status {
					t.Fatalf("err = %v, want status %d", err, tc.status)
				}
				return
			}
			if err != nil || string(out) != `{"x":1}` {
				t.Fatalf("output = %s, err = %v", out, err)
			}
		})
	}
}
