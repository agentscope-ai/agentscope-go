package model

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/openturn"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestIsOpenTurnEligibleBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		want    bool
	}{
		// Verified local and private hosts (eligible).
		{"localhost", "http://localhost:8000", true},
		{"localhost https", "https://localhost:8443/v1", true},
		{"localhost trailing dot", "http://localhost.:8000", true},
		{"localhost subdomain", "http://vllm.localhost:8000", true},
		{"localhost uppercase", "HTTP://LOCALHOST:8000", true},
		{"loopback 127.0.0.1", "http://127.0.0.1:8000", true},
		{"loopback 127.0.1.5", "http://127.0.1.5:30000", true},
		{"loopback ipv6", "http://[::1]:8000", true},
		{"loopback ipv4-mapped ipv6", "http://[::ffff:127.0.0.1]:8000", true},
		{"unspecified ipv4", "http://0.0.0.0:8000", true},
		{"unspecified ipv6", "http://[::]:8000", true},
		{"host.docker.internal", "http://host.docker.internal:8000", true},
		{"rfc1918 10/8", "http://10.0.0.5:8000", true},
		{"rfc1918 172.16/12 low", "http://172.16.0.1:8000", true},
		{"rfc1918 172.16/12 high", "http://172.31.255.254:8000", true},
		{"rfc1918 192.168/16", "http://192.168.1.50:8000", true},
		{"ipv6 ula", "http://[fd12:3456::1]:8000", true},
		{"ipv4-mapped private", "http://[::ffff:10.0.0.5]:8000", true},
		{"mdns .local", "http://mac-studio.local:8000", true},
		{"cluster .local", "http://vllm.default.svc.cluster.local:8000", true},
		{"private .internal", "http://vllm.internal:8000", true},
		{"dotless lan hostname", "http://vllm:8000", true},
		{"dotless lan hyphen", "http://sglang-node-01:30000", true},
		{"dotless lan underscore", "http://llama_server:8080", true},

		// Official OpenAI, commercial hosted APIs, and arbitrary public hosts (excluded).
		{"empty", "", false},
		{"official openai", "https://api.openai.com", false},
		{"official openai v1", "https://api.openai.com/v1", false},
		{"official openai trailing dot", "https://api.openai.com.", false},
		{"openrouter", "https://openrouter.ai/api", false},
		{"anthropic", "https://api.anthropic.com", false},
		{"deepseek", "https://api.deepseek.com", false},
		{"groq", "https://api.groq.com/openai", false},
		{"together", "https://api.together.xyz", false},
		{"fireworks", "https://api.fireworks.ai/inference", false},
		{"mistral", "https://api.mistral.ai", false},
		{"xai", "https://api.x.ai", false},
		{"dashscope", "https://dashscope.aliyuncs.com/compatible-mode", false},
		{"azure openai", "https://contoso.openai.azure.com", false},
		{"public domain", "https://vllm.example.com", false},
		{"public ipv4", "http://8.8.8.8:8000", false},
		{"public 172.15", "http://172.15.0.1:8000", false},
		{"public 172.32", "http://172.32.0.1:8000", false},
		{"cloud metadata link-local", "http://169.254.169.254:8000", false},
		{"public ipv6", "http://[2001:4860:4860::8888]:8000", false},
		{"ipv4-mapped public", "http://[::ffff:8.8.8.8]:8000", false},
		{"decimal ipv4 shorthand", "http://134744072:8000", false},
		{"hex ipv4 shorthand", "http://0x08080808:8000", false},

		// Ollama exclusions (silently ignores unknown JSON fields with HTTP 200).
		{"ollama localhost port", "http://localhost:11434", false},
		{"ollama loopback port", "http://127.0.0.1:11434", false},
		{"ollama ipv6 port", "http://[::1]:11434", false},
		{"ollama private ip port", "http://192.168.1.50:11434", false},
		{"ollama hostname", "http://ollama:8000", false},
		{"ollama hostname uppercase", "http://OLLAMA:8000", false},
		{"ollama hostname default port", "http://ollama:11434", false},
		{"ollama .local", "http://ollama.local:8000", false},
		{"ollama .internal", "http://ollama.internal:8000", false},
		{"ollama subdomain .internal", "http://gpu.ollama.internal:8000", false},

		// Malformed or non-HTTP URLs (excluded).
		{"ftp scheme", "ftp://localhost:8000", false},
		{"no scheme", "localhost:8000", false},
		{"bare .local", "http://.local:8000", false},
		{"bare .internal", "http://.internal:8000", false},
		{"bare .localhost", "http://.localhost:8000", false},
		{"double dot", "http://foo..local:8000", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOpenTurnEligibleBaseURL(tc.baseURL); got != tc.want {
				t.Fatalf("isOpenTurnEligibleBaseURL(%q) = %v, want %v", tc.baseURL, got, tc.want)
			}
		})
	}
}

func TestOpenAIChatModel_SupportsOpenTurnContinuation(t *testing.T) {
	var nilModel *OpenAIChatModel
	if nilModel.SupportsOpenTurnContinuation() {
		t.Fatal("nil model should not support open-turn continuation")
	}

	defaultModel, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "k", Model: "gpt-4o"})
	if err != nil {
		t.Fatal(err)
	}
	if defaultModel.SupportsOpenTurnContinuation() {
		t.Fatal("default OpenAI endpoint must not enable open-turn continuation")
	}

	ollamaModel, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "k", Model: "llama3", BaseURL: "http://127.0.0.1:11434"})
	if err != nil {
		t.Fatal(err)
	}
	if ollamaModel.SupportsOpenTurnContinuation() {
		t.Fatal("Ollama endpoint must not enable open-turn continuation")
	}

	localModel, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "k", Model: "qwen", BaseURL: "http://127.0.0.1:8000"})
	if err != nil {
		t.Fatal(err)
	}
	if !localModel.SupportsOpenTurnContinuation() {
		t.Fatal("local vLLM endpoint should enable open-turn continuation")
	}

	optInModel, err := NewOpenAIChatModel(OpenAIConfig{
		APIKey:                    "k",
		Model:                     "qwen",
		BaseURL:                   "https://vllm.example.com",
		AllowOpenTurnContinuation: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !optInModel.SupportsOpenTurnContinuation() {
		t.Fatal("explicit opt-in should enable open-turn continuation")
	}
}

func TestOpenAIChatRequest_OpenTurnWireSerialization(t *testing.T) {
	unset, err := json.Marshal(openAIChatRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unset), "continue_final_message") || strings.Contains(string(unset), "add_generation_prompt") {
		t.Fatalf("normal request leaked open-turn flags: %s", unset)
	}

	tr, fl := true, false
	set, err := json.Marshal(openAIChatRequest{
		Model:                "m",
		ContinueFinalMessage: &tr,
		AddGenerationPrompt:  &fl,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(set), `"continue_final_message":true`) ||
		!strings.Contains(string(set), `"add_generation_prompt":false`) {
		t.Fatalf("open-turn request missing expected wire flags: %s", set)
	}
}

type rewriteHostTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

func TestOpenAIChatModel_OpenTurnWireFlagsAndNoLeakage(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Errorf("unmarshal request: %v", err)
		}
		mu.Lock()
		payloads = append(payloads, decoded)
		mu.Unlock()

		if stream, _ := decoded["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	m, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "k", Model: "qwen", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	normalMsgs := []*message.Msg{message.UserMsg("user", "hello")}
	prefillMsgs := []*message.Msg{
		message.UserMsg("user", "write code"),
		message.AssistantMsg("bot", "func f() {\n\t  "),
	}

	// 1. Normal streamed request: no open-turn flags.
	ch, err := m.ChatStream(t.Context(), normalMsgs)
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}

	// 2. Open-turn prefill streamed request: both flags set, trailing whitespace preserved.
	ch, err = m.ChatStream(openturn.WithPrefill(t.Context()), prefillMsgs)
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}

	// 3. Subsequent normal Chat and ChatStream requests: no flag leakage.
	if _, err := m.Chat(t.Context(), normalMsgs); err != nil {
		t.Fatal(err)
	}
	ch, err = m.ChatStream(t.Context(), normalMsgs)
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}

	// 4. Prefill context with trailing user message: guard prevents emitting invalid flags.
	ch, err = m.ChatStream(openturn.WithPrefill(t.Context()), normalMsgs)
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 5 {
		t.Fatalf("got %d requests, want 5", len(payloads))
	}
	for _, idx := range []int{0, 2, 3, 4} {
		if _, ok := payloads[idx]["continue_final_message"]; ok {
			t.Errorf("request %d unexpectedly sent continue_final_message: %+v", idx, payloads[idx])
		}
		if _, ok := payloads[idx]["add_generation_prompt"]; ok {
			t.Errorf("request %d unexpectedly sent add_generation_prompt: %+v", idx, payloads[idx])
		}
	}
	if got, ok := payloads[1]["continue_final_message"].(bool); !ok || !got {
		t.Errorf("prefill request continue_final_message = %v (%T), want true", payloads[1]["continue_final_message"], payloads[1]["continue_final_message"])
	}
	if got, ok := payloads[1]["add_generation_prompt"].(bool); !ok || got {
		t.Errorf("prefill request add_generation_prompt = %v (%T), want false", payloads[1]["add_generation_prompt"], payloads[1]["add_generation_prompt"])
	}
	rawMsgs := payloads[1]["messages"].([]any)
	last := rawMsgs[len(rawMsgs)-1].(map[string]any)
	if last["role"] != "assistant" || last["content"] != "func f() {\n\t  " {
		t.Errorf("prefill trailing message = %+v, want exact raw whitespace", last)
	}
}

func TestOpenAIChatModel_OpenTurnDisabledOnRejectionNotOverflow(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		body         string
		wantDisabled bool
	}{
		{"400 unsupported field", http.StatusBadRequest, `{"error":{"message":"unknown parameter continue_final_message"}}`, true},
		{"422 validation error", http.StatusUnprocessableEntity, `{"detail":"continue_final_message not allowed"}`, true},
		{"400 context overflow", http.StatusBadRequest, `{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`, false},
		{"500 server error", http.StatusInternalServerError, `{"error":"internal"}`, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				http.Error(w, tc.body, tc.status)
			}))
			defer srv.Close()

			m, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "k", Model: "qwen", BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			msgs := []*message.Msg{
				message.UserMsg("user", "hi"),
				message.AssistantMsg("bot", "partial"),
			}
			if _, err := m.ChatStream(openturn.WithPrefill(t.Context()), msgs); err == nil {
				t.Fatal("expected error from server")
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
			if got := !m.SupportsOpenTurnContinuation(); got != tc.wantDisabled {
				t.Fatalf("disabled = %v, want %v", got, tc.wantDisabled)
			}

			// Verify buffered Chat follows the same rejection policy.
			m2, err := NewOpenAIChatModel(OpenAIConfig{APIKey: "k", Model: "qwen", BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m2.Chat(openturn.WithPrefill(t.Context()), msgs); err == nil {
				t.Fatal("expected error from server in Chat")
			}
			if got := !m2.SupportsOpenTurnContinuation(); got != tc.wantDisabled {
				t.Fatalf("Chat disabled = %v, want %v", got, tc.wantDisabled)
			}
		})
	}
}

func TestOpenAIChatModel_OpenTurnBlockedOnIneligibleEndpoint(t *testing.T) {
	var seen map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &seen)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	targetURL, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: rewriteHostTransport{target: targetURL, base: srv.Client().Transport}}

	for _, baseURL := range []string{"https://api.openai.com", "http://127.0.0.1:11434", "http://ollama:8000"} {
		t.Run(baseURL, func(t *testing.T) {
			seen = nil
			m, err := NewOpenAIChatModel(OpenAIConfig{
				APIKey:     "k",
				Model:      "m",
				BaseURL:    baseURL,
				HTTPClient: client,
			})
			if err != nil {
				t.Fatal(err)
			}
			msgs := []*message.Msg{
				message.UserMsg("user", "hi"),
				message.AssistantMsg("bot", "partial"),
			}
			ch, err := m.ChatStream(openturn.WithPrefill(context.Background()), msgs)
			if err != nil {
				t.Fatal(err)
			}
			for range ch {
			}
			if _, ok := seen["continue_final_message"]; ok {
				t.Fatalf("%s leaked continue_final_message: %+v", baseURL, seen)
			}
			if _, ok := seen["add_generation_prompt"]; ok {
				t.Fatalf("%s leaked add_generation_prompt: %+v", baseURL, seen)
			}
		})
	}
}
