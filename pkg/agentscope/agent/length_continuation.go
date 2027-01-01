package agent

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/openturn"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

type lengthContinuation struct{ first, total int }

// WithLengthContinuation opts in to one text continuation per streamed OpenAI
// Chat Completions reasoning step. The first request gets at most firstTokens;
// both together get at most totalTokens. Nonpositive limits disable the option.
// Only a length stop with reported output usage and remaining budget qualifies.
func WithLengthContinuation(firstTokens, totalTokens int) AgentOption {
	return func(a *UnifiedAgent) {
		a.continuation = lengthContinuation{min(firstTokens, totalTokens), totalTokens}
	}
}

func (c lengthContinuation) enabled(opts []model.CallOption) bool {
	if c.first <= 0 {
		return false
	}
	// Forced finalization sets ToolChoice to "none" and stays a single call.
	var call model.CallOptions
	for _, opt := range opts {
		opt(&call)
	}
	return call.ToolChoice == nil && (call.ResponseFormat == nil || call.ResponseFormat.Type == "text")
}

func plainCompletion(resp *model.ChatResponse) bool {
	if len(resp.Content) != 1 || resp.Metadata["openai.refusal"] == true {
		return false
	}
	b, ok := resp.Content[0].(message.TextBlock)
	return ok && b.Text != ""
}

func (c lengthContinuation) eligible(resp *model.ChatResponse) bool {
	return resp != nil && resp.Error == nil && resp.StopReason == model.StopReasonLength &&
		resp.Usage != nil && resp.Usage.OutputTokens > 0 && resp.Usage.OutputTokens <= c.first &&
		resp.Usage.OutputTokens < c.total && plainCompletion(resp)
}

var errContinuation = errors.New("agent: length continuation failed")

const continuationUserPrompt = "Continue from the exact cut-off point. Return only the remaining text without repeating the prefix."

func isOpenTurnFallbackError(err error) bool {
	if err == nil || model.IsContextLimitExceeded(err) {
		return false
	}
	var policy *model.ContentPolicyError
	if errors.As(err, &policy) {
		return false
	}
	return openturn.IsHTTPPrefillRejection(err)
}

// Continue inside the current iteration, outside the retry and fallback loops.
// Only the provider sees the temporary assistant prefix (and, when open-turn
// prefill is unavailable or rejected, the temporary user instruction).
func (a *UnifiedAgent) continueText(target model.ChatModel, msgs []*message.Msg, first *model.ChatResponse, s *replyContentStream, idle time.Duration) (*model.ChatResponse, error) {
	if err := s.finish(first); err != nil {
		return first, err
	}
	if err := s.ctx.Err(); err != nil {
		return first, err
	}
	s.prefix = first.GetTextContent()
	msgs = append(slices.Clip(msgs), message.AssistantMsg(a.name, s.prefix))
	remaining := a.continuation.total - first.Usage.OutputTokens
	opts := ApplyResponseFormat([]model.CallOption{model.WithMaxTokens(remaining)}, a.responseFormat)

	var (
		next        *model.ChatResponse
		established bool
		err         error
	)
	openAIModel, _ := target.(*model.OpenAIChatModel)
	if openAIModel != nil && openAIModel.SupportsOpenTurnContinuation() {
		next, established, err = streamModelAttempt(openturn.WithPrefill(s.ctx), target, msgs, opts, s, idle)
		if err != nil && !established && s.ctx.Err() == nil && isOpenTurnFallbackError(err) {
			logrus.WithError(err).Warn("agent: open-turn length continuation rejected; falling back to user prompt")
			msgs = append(slices.Clip(msgs), message.UserMsg("user", continuationUserPrompt))
			next, _, err = streamModelAttempt(s.ctx, target, msgs, opts, s, idle)
		}
	} else {
		msgs = append(slices.Clip(msgs), message.UserMsg("user", continuationUserPrompt))
		next, _, err = streamModelAttempt(s.ctx, target, msgs, opts, s, idle)
	}
	if next == nil {
		next = &model.ChatResponse{}
	}
	if err == nil && (next.Usage == nil || next.Usage.OutputTokens <= 0 || next.Usage.OutputTokens > remaining) {
		err = errors.New("agent: missing or invalid continuation output usage")
	}
	// One logical model operation contributes two requests to turn_stats.
	// The reply loop accounts for the combined usage on success. Context
	// pressure depends only on the latest prompt, not the sum of both.
	a.recordModelCallUsage(nil)
	usage := addForkUsage(first.Usage, next.Usage)
	if next.Usage != nil {
		usage.TotalInputTokens = next.Usage.EffectiveInputTokens()
	}
	next.Usage = usage
	if err != nil {
		a.recordModelCallUsage(usage)
		if model.IsContextLimitExceeded(err) {
			err = fmt.Errorf("%w: %w", errContinuation, err)
		}
	}
	return next, err
}
