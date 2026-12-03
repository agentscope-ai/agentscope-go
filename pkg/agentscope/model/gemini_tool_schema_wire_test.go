package model_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func TestGeminiToolSchemaWire(t *testing.T) {
	const inputSchema = `{
		"$schema":"https://json-schema.org/draft/2020-12/schema",
		"type":"object",
		"required":["quantity","pair","pet"],
		"additionalProperties":false,
		"properties":{
			"quantity":{"type":"integer","minimum":1,"exclusiveMinimum":0,"exclusiveMaximum":50,"multipleOf":2,"examples":[2],"deprecated":false},
			"pair":{"type":"array","minItems":2,"maxItems":2,"uniqueItems":true,
				"prefixItems":[{"type":"integer","exclusiveMinimum":0},{"type":"string","examples":["north"]}]},
			"pet":{"anyOf":[{"discriminator":{"propertyName":"kind"},"oneOf":[
				{"type":"object","properties":{"kind":{"type":"string","const":"cat"}},"required":["kind"],"patternProperties":{"^x":{"type":"string"}}},
				{"type":"object","properties":{"kind":{"type":"string","const":"dog"}},"required":["kind"]}
			]},{"type":"null"}]},
			"examples":{"type":"string"}
		}
	}`
	const expectedParameters = `{
		"type":"object",
		"required":["quantity","pair","pet"],
		"properties":{
			"quantity":{"type":"integer","minimum":1},
			"pair":{"type":"array","minItems":2,"maxItems":2,"items":{"anyOf":[{"type":"integer"},{"type":"string"}]}},
			"pet":{"anyOf":[
				{"type":"object","properties":{"kind":{"type":"string","enum":["cat"]}},"required":["kind"]},
				{"type":"object","properties":{"kind":{"type":"string","enum":["dog"]}},"required":["kind"]}
			]},
			"examples":{"type":"string"}
		}
	}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			type functionDeclaration struct {
				Name       string          `json:"name"`
				Parameters json.RawMessage `json:"parameters"`
			}
			type requestBody struct {
				Tools []struct {
					Functions []functionDeclaration `json:"function_declarations"`
				} `json:"tools"`
			}
			requests := make(chan requestBody, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request requestBody
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				requests <- request
				const response = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: %s\n\n", response)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, response)
				}
			}))
			defer server.Close()

			const toolName = "register_pet"
			fixture := tool.NewFunctionTool(toolName, "Register a pet", json.RawMessage(inputSchema), nil)
			toolkit := tool.NewToolkit(fixture)
			tools := toolkit.GetToolSchemas()
			chat, err := model.NewGeminiChatModel(model.GeminiConfig{
				APIKey: "test-only", Model: "test-model", BaseURL: server.URL, HTTPClient: server.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			msgs := []*message.Msg{message.NewMsg("user", message.RoleUser, "register a pet")}
			if stream {
				chunks, err := chat.ChatStream(ctx, msgs, model.WithTools(tools))
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range chunks {
					if chunk.Error != nil {
						t.Fatal(chunk.Error)
					}
				}
			} else if _, err := chat.Chat(ctx, msgs, model.WithTools(tools)); err != nil {
				t.Fatal(err)
			}
			select {
			case request := <-requests:
				if len(request.Tools) != 1 || len(request.Tools[0].Functions) != 1 {
					t.Fatalf("want one function declaration, got %+v", request.Tools)
				}
				declaration := request.Tools[0].Functions[0]
				if declaration.Name != toolName {
					t.Fatalf("function name = %q, want %q", declaration.Name, toolName)
				}
				assertGeminiSchemaJSON(t, declaration.Parameters, expectedParameters)
			case <-ctx.Done():
				t.Fatal("no Gemini request captured")
			}
			if !bytes.Equal(fixture.InputSchema(), []byte(inputSchema)) ||
				!bytes.Equal(tools[0].Function.Parameters, []byte(inputSchema)) {
				t.Fatal("original tool schema changed during request construction")
			}
		})
	}
}

func TestGeminiSanitizeTupleAndUnionEdges(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "closed tuple",
			raw:  `{"type":"array","prefixItems":[{"type":"string"}],"items":false,"maxItems":8}`,
			want: `{"type":"array","items":{"type":"string"},"maxItems":1}`,
		},
		{
			name: "stricter maximum survives",
			raw:  `{"type":"array","prefixItems":[{"type":"string"}],"items":false,"maxItems":0}`,
			want: `{"type":"array","items":{},"maxItems":0}`,
		},
		{
			name: "typed tail",
			raw:  `{"type":"array","prefixItems":[{"type":"string"}],"items":{"type":"integer","multipleOf":2}}`,
			want: `{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"integer"}]}}`,
		},
		{
			name: "unrestricted tail",
			raw:  `{"type":"array","prefixItems":[{"type":"string"}]}`,
			want: `{"type":"array","items":{}}`,
		},
		{
			name: "unrestricted positional item",
			raw:  `{"type":"array","prefixItems":[{"type":"string"},true],"items":false}`,
			want: `{"type":"array","items":{},"maxItems":2}`,
		},
		{
			name: "impossible positional item limits length",
			raw:  `{"type":"array","prefixItems":[{"type":"string"},false,true],"items":{"type":"integer"}}`,
			want: `{"type":"array","items":{"type":"string"},"maxItems":1}`,
		},
		{
			name: "keep mixed boolean union",
			raw:  `{"oneOf":[false,{"type":"string"},true]}`,
			want: `{"oneOf":[false,{"type":"string"},true]}`,
		},
		{
			name: "conflicting unions remain separate",
			raw:  `{"oneOf":[{"type":"integer","exclusiveMinimum":0}],"anyOf":[{"type":"string"}]}`,
			want: `{"oneOf":[{"type":"integer"}],"anyOf":[{"type":"string"}]}`,
		},
		{
			name: "multiple types create a conflicting union",
			raw:  `{"type":["integer","string"],"oneOf":[{"minimum":1}]}`,
			want: `{"anyOf":[{"type":"integer"},{"type":"string"}],"oneOf":[{"minimum":1}]}`,
		},
		{
			name: "single branch does not replace parent constraints",
			raw:  `{"type":"object","required":["id"],"oneOf":[{"required":["name"]}]}`,
			want: `{"type":"object","required":["id"],"anyOf":[{"required":["name"]}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertGeminiSchemaJSON(t, model.SanitizeSchemaForGemini(json.RawMessage(tc.raw)), tc.want)
		})
	}
}

func assertGeminiSchemaJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var gotSchema, wantSchema map[string]any
	if err := json.Unmarshal(got, &gotSchema); err != nil {
		t.Fatalf("decode actual schema: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &wantSchema); err != nil {
		t.Fatalf("decode expected schema: %v", err)
	}
	if !reflect.DeepEqual(gotSchema, wantSchema) {
		t.Errorf("schema = %s\nwant %s", got, want)
	}
}
