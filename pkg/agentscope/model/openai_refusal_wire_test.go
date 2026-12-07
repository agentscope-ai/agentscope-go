package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestOpenAIChatRefusalWire(t *testing.T) {
	cases := []struct {
		name    string
		wire    string
		want    string
		refused bool
	}{
		{"refusal only", `{"role":"assistant","content":null,"refusal":"I cannot help."}`, "I cannot help.", true},
		{"content and refusal", `{"role":"assistant","content":"Note: ","refusal":"I cannot help."}`, "Note: I cannot help.", true},
		{"audio transcript and refusal", `{"role":"assistant","content":null,"refusal":"Denied","audio":{"data":"AA==","transcript":"spoken"}}`, "spokenDenied", true},
		{"ordinary reply", `{"role":"assistant","content":"Hello","refusal":null}`, "Hello", false},
		{"missing refusal", `{"role":"assistant","content":"Hello"}`, "Hello", false},
		{"empty refusal", `{"role":"assistant","content":"Hello","refusal":""}`, "Hello", false},
		{"non-string refusal", `{"role":"assistant","content":"Hello","refusal":{"code":1}}`, "Hello", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"r1","model":"test","choices":[{"index":0,"finish_reason":"stop","message":%s}]}`, tc.wire)
			}))
			defer srv.Close()
			m, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "test", Model: "test", BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			response, err := m.Chat(context.Background(), []*message.Msg{message.UserMsg("u", "hi")})
			if err != nil {
				t.Fatal(err)
			}
			if got := response.GetTextContent(); got != tc.want {
				t.Errorf("text = %q, want %q", got, tc.want)
			}
			if response.StopReason != StopReasonStop {
				t.Errorf("stop reason = %q, want %q", response.StopReason, StopReasonStop)
			}
			if got, ok := response.Metadata["openai.refusal"]; ok != tc.refused || (ok && got != true) {
				t.Errorf("refusal metadata = %v (present %v), want marked %v", got, ok, tc.refused)
			}
			if tc.name == "content and refusal" {
				if len(response.Content) != 2 {
					t.Fatalf("content blocks = %v", response.Content)
				}
				content, contentOK := response.Content[0].(message.TextBlock)
				refusal, refusalOK := response.Content[1].(message.TextBlock)
				if !contentOK || !refusalOK || content.ID == refusal.ID {
					t.Errorf("content and refusal blocks need distinct IDs: %v", response.Content)
				}
			}
		})
	}
}

func TestOpenAIChatRefusalFreeInvalidAudioKeepsStreamBehavior(t *testing.T) {
	stream := make(chan httpx.SSEEvent, 2)
	stream <- httpx.SSEEvent{Data: `{"choices":[{"delta":{"content":"A","audio":{"data":"!"}}}]}`}
	stream <- httpx.SSEEvent{Data: `[DONE]`}
	close(stream)
	responses := make(chan ChatResponse, 2)
	go processOpenAIStream(context.Background(), stream, responses)
	first := <-responses
	if !first.IsLast || first.GetTextContent() != "A" {
		t.Fatalf("expected only the accumulated final response, got %+v", first)
	}
	if _, ok := <-responses; ok {
		t.Fatal("unexpected streamed delta for invalid audio without refusal")
	}
}

func TestOpenAIChatRefusalStreamWire(t *testing.T) {
	cases := []struct {
		name    string
		deltas  []string
		want    string
		refused bool
		marks   []bool
	}{
		{"fragmented refusal", []string{`{"refusal":"I cannot "}`, `{"refusal":"help."}`}, "I cannot help.", true, []bool{true, true}},
		{"interleaved content and refusal", []string{`{"content":"A","refusal":"B"}`, `{"content":"C"}`, `{"refusal":"D"}`}, "ABCD", true, []bool{true, false, true}},
		{"invalid audio alongside refusal", []string{`{"content":"A","refusal":"B","audio":{"data":"!"}}`}, "AB", true, []bool{true}},
		{"ordinary reply", []string{`{"content":"Hello","refusal":null}`}, "Hello", false, []bool{false}},
		{"non-string refusal", []string{`{"content":"Hello","refusal":42}`}, "Hello", false, []bool{false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, delta := range tc.deltas {
					fmt.Fprintf(w, "data: {\"id\":\"r1\",\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":%s}]}\n\n", delta)
				}
				fmt.Fprint(w, "data: {\"id\":\"r1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			m, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "test", Model: "test", BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			stream, err := m.ChatStream(context.Background(), []*message.Msg{message.UserMsg("u", "hi")})
			if err != nil {
				t.Fatal(err)
			}
			var deltas strings.Builder
			var final *ChatResponse
			var marks []bool
			for response := range stream {
				if response.Error != nil {
					t.Fatal(response.Error)
				}
				if response.IsLast {
					copy := response
					final = &copy
				} else {
					deltas.WriteString(response.GetTextContent())
					if value, ok := response.Metadata["openai.refusal"]; ok && value != true {
						t.Errorf("unexpected delta refusal metadata: %v", value)
					}
					marks = append(marks, response.Metadata["openai.refusal"] == true)
				}
			}
			if got := deltas.String(); got != tc.want {
				t.Errorf("stream deltas = %q, want %q", got, tc.want)
			}
			if !slices.Equal(marks, tc.marks) {
				t.Errorf("delta refusal marks = %v, want %v", marks, tc.marks)
			}
			if final == nil {
				t.Fatal("missing final response")
			}
			if got := final.GetTextContent(); got != tc.want {
				t.Errorf("final text = %q, want %q", got, tc.want)
			}
			if final.StopReason != StopReasonStop {
				t.Errorf("stop reason = %q, want %q", final.StopReason, StopReasonStop)
			}
			if got, ok := final.Metadata["openai.refusal"]; ok != tc.refused || (ok && got != true) {
				t.Errorf("refusal metadata = %v (present %v), want marked %v", got, ok, tc.refused)
			}
		})
	}
}

func TestOpenAIChatRefusalKeepsContentFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if request.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"refusal\":\"Denied\"},\"finish_reason\":\"content_filter\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","refusal":"Denied"},"finish_reason":"content_filter"}]}`)
	}))
	defer srv.Close()
	m, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "test", Model: "test", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	msgs := []*message.Msg{message.UserMsg("u", "hi")}
	response, err := m.Chat(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	if response.GetTextContent() != "Denied" || response.StopReason != StopReasonContentFilter {
		t.Errorf("buffered response = %+v", response)
	}
	stream, err := m.ChatStream(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	var final *ChatResponse
	for item := range stream {
		if item.IsLast {
			copy := item
			final = &copy
		}
	}
	if final == nil || final.Error != nil || final.GetTextContent() != "Denied" || final.StopReason != StopReasonContentFilter {
		t.Errorf("stream final = %+v", final)
	}
}

func TestOpenAIChatRefusalBeforeStreamError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		next      []httpx.SSEEvent
		wantError string
	}{
		{"transport", []httpx.SSEEvent{{Err: errors.New("connection interrupted")}}, "connection interrupted"},
		{"invalid JSON", []httpx.SSEEvent{{Data: `{"broken"`}}, "invalid stream chunk"},
		{"missing completion", nil, "stream closed without"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := make(chan httpx.SSEEvent, 2)
			stream <- httpx.SSEEvent{Data: `{"id":"r1","choices":[{"delta":{"refusal":"Denied"}}]}`}
			for _, event := range tc.next {
				stream <- event
			}
			close(stream)
			responses := make(chan ChatResponse, 2)
			go processOpenAIStream(context.Background(), stream, responses)
			first := <-responses
			if first.GetTextContent() != "Denied" || first.Metadata["openai.refusal"] != true || first.IsLast {
				t.Fatalf("refusal delta = %+v", first)
			}
			first.Metadata["openai.refusal"] = false
			final := <-responses
			if !final.IsLast || final.Error == nil || !strings.Contains(final.Error.Error(), tc.wantError) || final.GetTextContent() != "Denied" || final.Metadata["openai.refusal"] != true {
				t.Fatalf("terminal response = %+v", final)
			}
		})
	}
}
