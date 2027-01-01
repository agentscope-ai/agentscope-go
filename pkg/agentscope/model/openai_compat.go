package model

// This file holds the shared OpenAI-compatible Chat Completions wire layer:
// request construction, request and response types, response parsing, and SSE
// accumulation. Provider-specific profiles live in each adapter file; keep
// endpoints, headers, validation and transport there.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// assembleStreamContent builds the accumulated content blocks (thinking, text,
// tool calls, audio) from a streamed OpenAI-style response. Shared by the normal
// completion path and the terminal-error path.
func assembleStreamContent(thinking, text string, accToolCalls map[int]*openAIToolCall, accAudioData []byte, audioBlockID, responseID string) []message.ContentBlock {
	var content []message.ContentBlock
	if thinking != "" {
		content = append(content, message.ThinkingBlock{
			Type:     "thinking",
			ID:       fmt.Sprintf("thinking_%s", responseID),
			Thinking: thinking,
		})
	}
	if text != "" {
		content = append(content, message.TextBlock{
			Type: "text",
			ID:   fmt.Sprintf("text_%s", responseID),
			Text: text,
		})
	}
	for i := 0; i < len(accToolCalls); i++ {
		tc := accToolCalls[i]
		if tc == nil {
			continue
		}
		content = append(content, message.ToolCallBlock{
			Type:  "tool_call",
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: tc.Function.Arguments,
			State: message.ToolCallPending,
		})
	}
	if len(accAudioData) > 0 {
		wavData := buildWAV(accAudioData, 24000, 1, 16)
		content = append(content, message.DataBlock{
			Type: "data",
			ID:   audioBlockID,
			Source: message.Base64Source{
				Type:      "base64",
				MediaType: "audio/wav",
				Data:      base64.StdEncoding.EncodeToString(wavData),
			},
		})
	}
	return content
}

// processOpenAIStream consumes OpenAI-compatible SSE chunks and emits ChatResponse values.
// Shared by the OpenAI-compatible Chat Completions adapters.
func processOpenAIStream(ctx context.Context, sseCh <-chan httpx.SSEEvent, outCh chan<- ChatResponse, reason ...func(string)) {
	processOpenAIStreamCfg(ctx, sseCh, outCh, false, reason...)
}

// processOpenAIStreamCfg is processOpenAIStream with an xAI-specific usage
// option. includeReasoningInOutput adds usage.completion_tokens_details.
// reasoning_tokens into OutputTokens (upstream #2461). Only xAI needs this:
// its completion_tokens EXCLUDE reasoning tokens, while OpenAI/DashScope/
// Moonshot/DeepSeek already include them — adding it there would double-bill.
func processOpenAIStreamCfg(ctx context.Context, sseCh <-chan httpx.SSEEvent, outCh chan<- ChatResponse, includeReasoningInOutput bool, reason ...func(string)) {
	defer close(outCh)

	var (
		accText      strings.Builder
		accThinking  strings.Builder
		accToolCalls = make(map[int]*openAIToolCall) // index → accumulated tool call
		responseID   string
		modelName    string
		usage        *ChatUsage

		accAudioData    []byte
		audioBlockID    string
		audioHeaderSent bool
		finishReason    string
		completed       bool
		streamErr       error
		hasRefusal      bool
	)

	if len(reason) > 0 {
		defer func() { reason[0](finishReason) }()
	}

	for evt := range sseCh {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// A terminal transport/scanner error: surface it as a final response with
		// Error set (plus whatever was accumulated) instead of ending silently.
		if evt.Err != nil {
			select {
			case outCh <- ChatResponse{
				Content:    assembleStreamContent(accThinking.String(), accText.String(), accToolCalls, accAudioData, audioBlockID, responseID),
				IsLast:     true,
				ID:         responseID,
				Usage:      usage,
				Metadata:   openAIRefusalMetadata(hasRefusal),
				ModelName:  modelName,
				StopReason: normalizeStopReason(finishReason),
				Error:      evt.Err,
			}:
			case <-ctx.Done():
			}
			return
		}

		if evt.Data == "[DONE]" {
			completed = true
			break
		}

		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(evt.Data), &chunk); err != nil {
			streamErr = fmt.Errorf("model: invalid stream chunk: %w", err)
			break
		}

		if chunk.ID != "" {
			responseID = chunk.ID
		}
		if chunk.Model != "" {
			modelName = chunk.Model
		}

		if chunk.Usage != nil {
			outTokens := chunk.Usage.CompletionTokens
			if includeReasoningInOutput && chunk.Usage.CompletionTokensDetails != nil {
				outTokens += chunk.Usage.CompletionTokensDetails.ReasoningTokens
			}
			usage = &ChatUsage{
				InputTokens:  chunk.Usage.PromptTokens,
				OutputTokens: outTokens,
			}
			if chunk.Usage.PromptTokensDetails != nil {
				usage.CacheInputTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
		}

		if len(chunk.Choices) == 0 {
			continue
		}

		if fr := chunk.Choices[0].FinishReason; fr != nil && *fr != "" {
			finishReason = *fr
			completed = true
		}

		delta := chunk.Choices[0].Delta
		thinking := reasoningText(delta.ReasoningContent, delta.Reasoning)

		// Accumulate text
		if delta.Content != "" {
			accText.WriteString(delta.Content)
		}
		if delta.Refusal != "" {
			accText.WriteString(string(delta.Refusal))
			hasRefusal = true
		}

		// Accumulate reasoning/thinking content
		if thinking != "" {
			accThinking.WriteString(thinking)
		}

		// Accumulate tool calls
		for _, tc := range delta.ToolCalls {
			existing, ok := accToolCalls[tc.Index]
			if !ok {
				accToolCalls[tc.Index] = &openAIToolCall{
					ID:   tc.ID,
					Type: tc.Type,
				}
				accToolCalls[tc.Index].Function.Name = tc.Function.Name
				accToolCalls[tc.Index].Function.Arguments = tc.Function.Arguments
			} else {
				if tc.ID != "" {
					existing.ID = tc.ID
				}
				if tc.Function.Name != "" {
					existing.Function.Name += tc.Function.Name
				}
				existing.Function.Arguments += tc.Function.Arguments
			}
		}

		// Accumulate audio and fold transcript into text
		if delta.Audio != nil {
			audioValid := true
			if delta.Audio.Data != "" {
				pcm, decErr := base64.StdEncoding.DecodeString(delta.Audio.Data)
				if decErr != nil {
					if delta.Refusal == "" {
						continue
					}
					audioValid = false
				} else {
					accAudioData = append(accAudioData, pcm...)
					if audioBlockID == "" {
						audioBlockID = agentscope.GenerateID()
					}
					var payload []byte
					if !audioHeaderSent {
						payload = append(buildStreamingWAVHeader(24000, 1, 16), pcm...)
						audioHeaderSent = true
					} else {
						payload = pcm
					}
					audioBlock := message.DataBlock{
						Type: "data",
						ID:   audioBlockID,
						Source: message.Base64Source{
							Type:      "base64",
							MediaType: "audio/wav",
							Data:      base64.StdEncoding.EncodeToString(payload),
						},
					}
					resp := ChatResponse{
						Content:   []message.ContentBlock{audioBlock},
						IsLast:    false,
						ID:        responseID,
						ModelName: modelName,
					}
					select {
					case outCh <- resp:
					case <-ctx.Done():
						return
					}
				}
			}
			if audioValid && delta.Audio.Transcript != "" {
				accText.WriteString(delta.Audio.Transcript)
			}
		}

		// Emit delta chunk. Thinking precedes text, matching the order of the
		// final assembled response.
		var deltaContent []message.ContentBlock
		if thinking != "" {
			deltaContent = append(deltaContent, message.ThinkingBlock{
				Type:     "thinking",
				Thinking: thinking,
			})
		}
		if delta.Content != "" {
			deltaContent = append(deltaContent, message.TextBlock{
				Type: "text",
				Text: delta.Content,
			})
		}
		if delta.Refusal != "" {
			deltaContent = append(deltaContent, message.TextBlock{
				Type: "text",
				Text: string(delta.Refusal),
			})
		}

		if len(deltaContent) > 0 || len(delta.ToolCalls) > 0 {
			resp := ChatResponse{
				Content:   deltaContent,
				IsLast:    false,
				ID:        responseID,
				ModelName: modelName,
				Metadata:  openAIRefusalMetadata(delta.Refusal != ""),
			}
			select {
			case outCh <- resp:
			case <-ctx.Done():
				return
			}
		}
	}

	if !completed && streamErr == nil {
		streamErr = fmt.Errorf("model: stream closed without finish_reason or [DONE]")
	}
	finalResp := ChatResponse{
		Content:    assembleStreamContent(accThinking.String(), accText.String(), accToolCalls, accAudioData, audioBlockID, responseID),
		IsLast:     true,
		ID:         responseID,
		CreatedAt:  time.Now().Format(message.TimestampFormat),
		Usage:      usage,
		Metadata:   openAIRefusalMetadata(hasRefusal),
		ModelName:  modelName,
		StopReason: normalizeStopReason(finishReason),
		Error:      streamErr,
	}
	select {
	case outCh <- finalResp:
	case <-ctx.Done():
	}
}

// --- shared OpenAI-compatible request/response types ---

type openAIChatMessage struct {
	Role             string              `json:"role"`
	Content          interface{}         `json:"content"`
	Name             string              `json:"name,omitempty"`
	ToolCalls        []openAIToolCall    `json:"tool_calls,omitempty"`
	ToolCallID       string              `json:"tool_call_id,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	Reasoning        openAIOptionalText  `json:"reasoning,omitempty"`
	Refusal          openAIOptionalText  `json:"refusal,omitempty"`
	Audio            *openAIMessageAudio `json:"audio,omitempty"`
}

// openAIOptionalText ignores non-string values used by compatible providers.
type openAIOptionalText string

func (r *openAIOptionalText) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		*r = ""
		return nil
	}
	*r = openAIOptionalText(s)
	return nil
}

// reasoningText selects a message's or delta's thinking text, preferring
// reasoning_content.
func reasoningText(reasoningContent string, reasoning openAIOptionalText) string {
	if reasoningContent != "" {
		return reasoningContent
	}
	return string(reasoning)
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // "function"
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIAudioConfig struct {
	Voice  string `json:"voice"`
	Format string `json:"format"`
}

type openAIAudioDelta struct {
	Data       string `json:"data,omitempty"`
	Transcript string `json:"transcript,omitempty"`
}

type openAIMessageAudio struct {
	Data       string `json:"data"`
	Transcript string `json:"transcript"`
}

type openAIChatRequest struct {
	Model    string              `json:"model"`
	Messages []openAIChatMessage `json:"messages"`
	Stream   bool                `json:"stream,omitempty"`

	Temperature         *float32     `json:"temperature,omitempty"`
	MaxTokens           *int         `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int         `json:"max_completion_tokens,omitempty"`
	TopP                *float32     `json:"top_p,omitempty"`
	Tools               []ToolSchema `json:"tools,omitempty"`
	ToolChoice          any          `json:"tool_choice,omitempty"`
	Seed                *int64       `json:"seed,omitempty"`
	// EnableThinking maps to the OpenAI-compatible enable_thinking toggle
	// (qwen3 and similar); only DashScope sets it. Thinking on DeepSeek and
	// Moonshot uses the Thinking object below instead (upstream #2140).
	EnableThinking *bool `json:"enable_thinking,omitempty"`
	// Thinking carries provider-specific reasoning configuration: DeepSeek
	// and Moonshot disable thinking via {"type":"disabled"} (upstream #2140
	// structured-output fallback).
	Thinking        *openAIThinking    `json:"thinking,omitempty"`
	ReasoningEffort *string            `json:"reasoning_effort,omitempty"` // Ark reasoning depth.
	Audio           *openAIAudioConfig `json:"audio,omitempty"`
	Modalities      []string           `json:"modalities,omitempty"`
	StreamOptions   *openAIStreamOpts  `json:"stream_options,omitempty"`

	// Open-turn assistant-prefill fields (vLLM, SGLang, llama.cpp). Only set
	// on a single open-turn continuation request; nil omits both keys.
	ContinueFinalMessage *bool `json:"continue_final_message,omitempty"`
	AddGenerationPrompt  *bool `json:"add_generation_prompt,omitempty"`
}

// openAIThinking is the OpenAI-compatible thinking configuration object
// ({"type":"disabled"} turns reasoning off on DeepSeek/Moonshot).
type openAIThinking struct {
	Type string `json:"type"`
}

type openAIStreamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

// openAIMaxTokensField selects the output-limit field. The zero value sends
// max_tokens; openAIMaxCompletionTokens selects max_completion_tokens.
type openAIMaxTokensField int

const openAIMaxCompletionTokens openAIMaxTokensField = iota + 1

// openAIThinkingMode selects how an adapter maps CallOptions.ThinkingEnable.
type openAIThinkingMode int

const (
	openAIThinkingNone          openAIThinkingMode = iota // leave the wire unset
	openAIThinkingEnable                                  // DashScope: enable_thinking
	openAIThinkingObject                                  // DeepSeek/Moonshot/Volcengine: thinking.type
	openAIThinkingReasoningNone                           // Ollama: disabled -> reasoning_effort "none"
)

// openAIChatRequestProfile describes the provider-specific subset of the
// OpenAI-compatible Chat Completions wire. The zero value is the common shape:
// max_tokens, no thinking field, no audio, and sampling fields plus seed sent.
type openAIChatRequestProfile struct {
	maxTokensField  openAIMaxTokensField
	thinking        openAIThinkingMode
	audio           bool
	omitSampling    bool
	omitSeed        bool
	reasoningEffort bool
}

// newOpenAIChatRequest builds the shared Chat Completions request body for both
// Chat and ChatStream. Adapters keep message conversion, validation and
// transport; this function only maps CallOptions onto the wire so the two call
// paths cannot drift. callOpts must be non-nil.
func newOpenAIChatRequest(model string, messages []openAIChatMessage, callOpts *CallOptions, stream bool, profile openAIChatRequestProfile) openAIChatRequest {
	req := openAIChatRequest{
		Model:    model,
		Messages: messages,
		Stream:   stream,
	}
	if stream {
		req.StreamOptions = &openAIStreamOpts{IncludeUsage: true}
	}
	if !profile.omitSampling {
		if callOpts.Temperature != nil {
			t := float32(*callOpts.Temperature)
			req.Temperature = &t
		}
		if callOpts.TopP != nil {
			p := float32(*callOpts.TopP)
			req.TopP = &p
		}
	}
	if callOpts.MaxTokens != nil {
		if profile.maxTokensField == openAIMaxCompletionTokens {
			req.MaxCompletionTokens = callOpts.MaxTokens
		} else {
			req.MaxTokens = callOpts.MaxTokens
		}
	}
	if !profile.omitSeed && callOpts.Seed != nil {
		req.Seed = callOpts.Seed
	}
	if profile.reasoningEffort {
		req.ReasoningEffort = callOpts.ReasoningEffort
	}
	if len(callOpts.Tools) > 0 {
		req.Tools = callOpts.Tools
	}
	if callOpts.ToolChoice != nil {
		req.ToolChoice = formatToolChoice(callOpts.ToolChoice)
	}
	switch profile.thinking {
	case openAIThinkingNone:
		// No provider thinking field.
	case openAIThinkingEnable:
		if callOpts.ThinkingEnable != nil {
			req.EnableThinking = callOpts.ThinkingEnable
		}
	case openAIThinkingObject:
		if callOpts.ThinkingEnable != nil {
			kind := "disabled"
			if *callOpts.ThinkingEnable {
				kind = "enabled"
			}
			req.Thinking = &openAIThinking{Type: kind}
		}
	case openAIThinkingReasoningNone:
		if callOpts.ThinkingEnable != nil && !*callOpts.ThinkingEnable {
			none := "none"
			req.ReasoningEffort = &none
		}
	}
	if profile.audio && callOpts.Voice != nil {
		req.Audio = &openAIAudioConfig{Voice: *callOpts.Voice, Format: "pcm16"}
		req.Modalities = []string{"text", "audio"}
	}
	return req
}

type openAIChatResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int               `json:"index"`
		Message      openAIChatMessage `json:"message"`
		FinishReason string            `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens,omitempty"`
		} `json:"prompt_tokens_details,omitempty"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens,omitempty"`
		} `json:"completion_tokens_details,omitempty"`
	} `json:"usage,omitempty"`
}

// openAIStreamChunk represents a single chunk in the OpenAI streaming response.
type openAIStreamChunk struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int              `json:"index"`
		Delta        openAIChunkDelta `json:"delta"`
		FinishReason *string          `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens,omitempty"`
		} `json:"prompt_tokens_details,omitempty"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens,omitempty"`
		} `json:"completion_tokens_details,omitempty"`
	} `json:"usage,omitempty"`
}

type openAIChunkDelta struct {
	Role             string                 `json:"role,omitempty"`
	Content          string                 `json:"content,omitempty"`
	ReasoningContent string                 `json:"reasoning_content,omitempty"`
	Reasoning        openAIOptionalText     `json:"reasoning,omitempty"`
	Refusal          openAIOptionalText     `json:"refusal,omitempty"`
	ToolCalls        []openAIStreamToolCall `json:"tool_calls,omitempty"`
	Audio            *openAIAudioDelta      `json:"audio,omitempty"`
}

type openAIStreamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function"`
}

// formatToolChoice converts our ToolChoice to the OpenAI API format.
func formatToolChoice(tc *ToolChoice) any {
	if tc == nil {
		return nil
	}
	switch tc.Mode {
	case "auto", "none", "required":
		return tc.Mode
	default:
		return map[string]any{
			"type":     "function",
			"function": map[string]any{"name": tc.Mode},
		}
	}
}

// parseOpenAIResponse converts an OpenAI-compatible response to our ChatResponse.
func parseOpenAIResponse(parsed *openAIChatResponse, msgs []*message.Msg) (*ChatResponse, error) {
	return parseOpenAIResponseCfg(parsed, msgs, false)
}

// parseOpenAIResponseCfg is parseOpenAIResponse with the xAI-specific
// includeReasoningInOutput usage option (see processOpenAIStreamCfg).
func parseOpenAIResponseCfg(parsed *openAIChatResponse, msgs []*message.Msg, includeReasoningInOutput bool) (*ChatResponse, error) {
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("empty choices in response")
	}

	choice := parsed.Choices[0]
	var content []message.ContentBlock

	// Extract thinking content
	if thinking := reasoningText(choice.Message.ReasoningContent, choice.Message.Reasoning); thinking != "" {
		content = append(content, message.ThinkingBlock{
			Type:     "thinking",
			ID:       fmt.Sprintf("thinking_%s", parsed.ID),
			Thinking: thinking,
		})
	}

	// Extract text content
	if textContent, ok := choice.Message.Content.(string); ok && textContent != "" {
		content = append(content, message.TextBlock{
			Type: "text",
			ID:   fmt.Sprintf("text_%s", parsed.ID),
			Text: textContent,
		})
	} else if choice.Message.Content != nil {
		b, err := json.Marshal(choice.Message.Content)
		if err == nil && string(b) != "null" && string(b) != `""` {
			content = append(content, message.TextBlock{
				Type: "text",
				ID:   fmt.Sprintf("text_%s", parsed.ID),
				Text: string(b),
			})
		}
	}
	// Extract tool calls
	for _, tc := range choice.Message.ToolCalls {
		content = append(content, message.ToolCallBlock{
			Type:  "tool_call",
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: tc.Function.Arguments,
			State: message.ToolCallPending,
		})
	}

	// Extract audio
	if choice.Message.Audio != nil && choice.Message.Audio.Data != "" {
		pcm, decErr := base64.StdEncoding.DecodeString(choice.Message.Audio.Data)
		if decErr != nil {
			return nil, fmt.Errorf("decode audio data: %w", decErr)
		}
		wavData := buildWAV(pcm, 24000, 1, 16)
		content = append(content, message.DataBlock{
			Type: "data",
			ID:   fmt.Sprintf("audio_%s", parsed.ID),
			Source: message.Base64Source{
				Type:      "base64",
				MediaType: "audio/wav",
				Data:      base64.StdEncoding.EncodeToString(wavData),
			},
		})
		if choice.Message.Audio.Transcript != "" && len(content) > 0 {
			hasText := false
			for _, b := range content {
				if _, ok := b.(message.TextBlock); ok {
					hasText = true
					break
				}
			}
			if !hasText {
				content = append(content, message.TextBlock{
					Type: "text",
					ID:   fmt.Sprintf("text_%s", parsed.ID),
					Text: choice.Message.Audio.Transcript,
				})
			}
		}
	}
	if choice.Message.Refusal != "" {
		content = append(content, message.TextBlock{
			Type: "text",
			ID:   fmt.Sprintf("refusal_%s", parsed.ID),
			Text: string(choice.Message.Refusal),
		})
	}

	var usage *ChatUsage
	if parsed.Usage != nil {
		outTokens := parsed.Usage.CompletionTokens
		if includeReasoningInOutput && parsed.Usage.CompletionTokensDetails != nil {
			outTokens += parsed.Usage.CompletionTokensDetails.ReasoningTokens
		}
		usage = &ChatUsage{
			InputTokens:  parsed.Usage.PromptTokens,
			OutputTokens: outTokens,
		}
		if parsed.Usage.PromptTokensDetails != nil {
			usage.CacheInputTokens = parsed.Usage.PromptTokensDetails.CachedTokens
		}
	}

	return &ChatResponse{
		Content:    content,
		IsLast:     true,
		ID:         parsed.ID,
		CreatedAt:  time.Now().Format(message.TimestampFormat),
		Usage:      usage,
		Metadata:   openAIRefusalMetadata(choice.Message.Refusal != ""),
		ModelName:  parsed.Model,
		StopReason: normalizeStopReason(choice.FinishReason),
	}, nil
}

func openAIRefusalMetadata(refused bool) map[string]any {
	if refused {
		return map[string]any{"openai.refusal": true}
	}
	return nil
}
