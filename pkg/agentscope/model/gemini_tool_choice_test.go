package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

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

	cases := []struct {
		name      string
		tools     []ToolSchema
		choice    *ToolChoice
		wantNil   bool
		wantMode  string
		wantNames []string
	}{
		{"none disables function calling while keeping declarations", tools, &ToolChoice{Mode: "none"}, false, "NONE", nil},
		{"auto maps to AUTO", tools, &ToolChoice{Mode: "auto"}, false, "AUTO", nil},
		{"required maps to ANY with whitelist", tools, &ToolChoice{Mode: "required", Tools: []string{"read_file"}}, false, "ANY", []string{"read_file"}},
		{"empty mode with whitelist maps to ANY", tools, &ToolChoice{Tools: []string{"write_file"}}, false, "ANY", []string{"write_file"}},
		{"named tool maps to ANY with single allowed name", tools, &ToolChoice{Mode: "read_file"}, false, "ANY", []string{"read_file"}},
		{"nil tool choice omits tool_config", tools, nil, true, "", nil},
		{"empty tool choice omits tool_config", tools, &ToolChoice{}, true, "", nil},
		{"no tools omits tool_config even with choice", nil, &ToolChoice{Mode: "none"}, true, "", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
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
			if _, err := m.Chat(context.Background(), []*message.Msg{message.UserMsg("u", "hi")}, opts...); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if tc.wantNil {
				if gotReq.ToolConfig != nil {
					t.Fatalf("tool_config = %+v, want nil", gotReq.ToolConfig)
				}
				if _, ok := rawWire["tool_config"]; ok {
					t.Fatalf("raw wire unexpectedly contains tool_config: %v", rawWire["tool_config"])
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
			if len(gotReq.Tools) != 1 || len(gotReq.Tools[0].FunctionDeclarations) != len(tc.tools) {
				t.Errorf("tools declarations = %d, want %d", len(gotReq.Tools), len(tc.tools))
			}
		})
	}
}
