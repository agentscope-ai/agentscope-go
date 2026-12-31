package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/audit"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"

	agentscope "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
	agenterrors "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/errors"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/confirmation"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/mcpprogress"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/runctx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/truncated"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/logging"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/middleware"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/protocol"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/skill"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/types"
)

const (
	defaultUnifiedMaxIters = 20
	defaultTriggerRatio    = 0.8

	// defaultModelAttempts is the default number of model-call attempts
	// (initial try plus retries) when ModelConfig.MaxRetries is unset.
	// Transient provider failures (429/5xx/network) are the norm over a
	// long agent run; failing the whole reply on the first blip makes the
	// agent unusable. Only errors classified as transient are retried.
	defaultModelAttempts = 3

	// defaultStreamIdleTimeout is the default maximum silence on a model
	// stream (5 minutes, codex stream_idle_timeout_ms parity). A stream
	// silent this long is effectively dead; continuing to wait would hang
	// the reply forever.
	defaultStreamIdleTimeout = 5 * time.Minute

	// maxContextOverflowRecoveries bounds how often one reasoning-acting
	// round may recover from a provider context-window rejection. Each
	// recovery shrinks the context (tool-result truncation first, then a
	// forced compaction); a request that still overflows after this many
	// shrinks is wedged (e.g. a single message larger than the window) and
	// must surface as an error instead of looping.
	maxContextOverflowRecoveries = 3
)

// UnifiedAgent is the v2 agent that uses native tool calling and supports streaming.
// It aligns with the Python AgentScope v2.0+ single Agent class design.
type UnifiedAgent struct {
	name         string
	systemPrompt string
	model        model.ChatModel
	toolkit      *tool.Toolkit
	state        *AgentState
	middlewares  []middleware.Middleware
	reactCfg     ReactConfig
	modelCfg     ModelConfig
	contextCfg   *ContextConfig
	// threadSummaryTokens replaces ContextConfig.ThreadSummaryTokens once
	// SetThreadSummaryTokens set it (threadSummarySet). Guarded by mu.
	threadSummaryTokens int
	threadSummarySet    bool
	readCache           *tool.ReadCache
	engine              *permission.Engine
	// unattended marks an agent nobody can answer confirmations for (a
	// spawned subagent): Ask/Passthrough decisions are denied instead of
	// waiting for a confirmation that would never arrive.
	unattended bool
	skills     []skill.Skill

	contentBlockCompaction bool
	compactionVersion      uint64
	retentionVersion       retentionVersion
	retentionWriters       uint64
	retentionTracking      bool
	retentionOwned         *retentionOwnership
	retentionRestored      bool

	// lastModelInputTokens is the provider-reported input size of the most
	// recent successful model call. It grounds the compression trigger:
	// byte-based estimates misjudge JSON tool blocks, code and CJK text,
	// while the provider's own count is exact for the request it served.
	lastModelInputTokens int

	confirmCh         chan event.UserConfirmResultEvent
	externalCh        chan event.ExternalExecutionResultEvent
	mu                sync.Mutex
	offloader         Offloader
	stateSaver        StateSaver
	replyRecovery     bool
	durableApprovals  bool
	approvalTimeout   time.Duration
	activeRecovery    *replyRecoveryRun
	checkpointMu      sync.Mutex
	historyGeneration uint64 // guarded by mu; any overlapping reply invalidates the older owner
	confirmStash      map[string]stashed[event.ConfirmResult]
	externalStash     map[string]stashed[message.ToolResultBlock]
	hookRunner        *loop.HookRunner
	stateAwareness    bool
	responseFormat    *model.ResponseFormat

	// pendingCompressionUsage accumulates the token usage burned by
	// context-compression model calls between drains (upstream #2433).
	pendingCompressionUsage *model.ChatUsage

	// agentDrivenCompression registers the compress_context tool so the
	// model itself can trigger compression (upstream #2143).
	agentDrivenCompression bool
	// planToolEnabled / contextRemainingEnabled register the update_plan and
	// get_context_remaining tools (see WithPlanTool/WithContextRemainingTool).
	planToolEnabled         bool
	planAfterInput          bool // WithPlanAfterLatestInput
	contextRemainingEnabled bool
	// planModeEnabled registers the enter_plan_mode / exit_plan_mode tools
	// (WithPlanModeTools); planMode is their controller, created after all
	// options ran so it binds the final permission engine.
	planModeEnabled bool
	planMode        *permission.PlanMode
	// workingMemory, when set (WithWorkingMemory), extracts salient facts
	// from messages compaction discards and retains them in the state.
	workingMemory  *WorkingMemoryConfig
	modelStreaming bool
	continuation   lengthContinuation

	// activeConv, when non-nil, is the Conversation owning this agent:
	// direct Reply/ReplyStream/ResumeReplyStream calls are rejected for the
	// conversation's lifetime and turns enter through Conversation.Submit.
	// activeReplies counts in-flight replies so NewConversation can refuse
	// to take over a busy agent. Both are guarded by mu.
	activeConv    *Conversation
	activeReplies int
	// runningCores counts reply cores (replyLoop goroutines) that have not
	// returned yet. activeReplies is released when the agent-owned forwarder
	// ends, which can come first: an OnReply middleware may stop forwarding
	// on cancellation while the core still waits for a tool that ignores
	// it. The between-replies seams (busyLocked) check both counters.
	// coresIdle is open while runningCores > 0 and closed when it drops to
	// zero. Both are guarded by mu.
	runningCores int
	coresIdle    chan struct{}

	// stats accumulates per-reply usage for the turn_stats event. It stays
	// installed after the reply ends so a swallowed round keeps
	// accumulating; the next replyLoop's beginTurnStats replaces it.
	stats *turnStats

	// Background pre-compression (ContextConfig.PrecompressRatio):
	// precompressRunning marks an in-flight generation; pendingPrecompress
	// holds a finished result until the hard compression trigger applies or
	// discards it. Both are guarded by mu. Neither is checkpointed — a
	// resumed reply simply regenerates.
	precompressRunning bool
	pendingPrecompress *precompressResult

	toolConcurrencyLimit int

	// Thread seams (opt-in and inert when unset; see thread_state.go,
	// fork.go and handoff.go).
	boundaryInput  BoundaryInput
	forkCaptureOn  bool
	lastCapture    *forkCapture // last captured model request; guarded by mu
	handedOff      atomic.Bool
	exclusiveTools map[string]bool

	// sandboxPolicy, when non-nil (WithSandboxPolicy), is enforced on every
	// default-path tool call before execution and injected into the tool
	// execution context. Inert when nil.
	sandboxPolicy *sandbox.Policy
}

// ReactConfig controls the ReAct reasoning-acting loop.
type ReactConfig struct {
	MaxIters     int
	StopOnReject bool
}

// ModelConfig controls model call behavior.
type ModelConfig struct {
	MaxRetries    int
	RetryDelay    time.Duration
	FallbackModel model.ChatModel

	// StreamIdleTimeout bounds the silence a model stream may produce: the
	// gap between stream setup and the first chunk, and between any two
	// chunks. A silent stream is treated as a transport failure — retried
	// while nothing was published, failing the reply once partial output
	// escaped (codex stream_idle_timeout parity). Zero selects the default
	// (defaultStreamIdleTimeout); a negative value disables the guard.
	StreamIdleTimeout time.Duration

	// Thinking configures extended thinking / reasoning effort on every model
	// call in the reply loop and on loop.Loop runs built from
	// UnifiedAgentRunner.LoopOptions(). nil leaves the provider default. Each
	// provider maps or ignores the fields per its own adapter.
	Thinking *ThinkingConfig
}

// ThinkingConfig carries the agent-level thinking/reasoning settings forwarded
// to the model on every reply-loop call and through UnifiedAgentRunner's loop
// bridge. Enable toggles extended thinking:
// nil leaves the provider default, true enables it and false disables it
// explicitly. Budget sets the thinking token budget when positive and Enable
// is explicitly true; it is ignored otherwise (the model layer only applies a
// budget alongside an enabled toggle). With Enable true and no Budget, each
// adapter derives its own default from that call's max_tokens (Anthropic:
// half the limit, at least 1024), so calls with different limits — a fork
// summary with its own cap versus the main request — send different budgets;
// Anthropic keys its prompt cache on the thinking settings, so such a fork
// misses the main request's cache. Set an explicit Budget to keep the main
// request and its forks on the same budget. ReasoningEffort and Level are
// passed through as model.WithReasoningEffort / model.WithThinkingLevel when
// non-empty, independently of Enable.
type ThinkingConfig struct {
	Enable          *bool
	Budget          int
	ReasoningEffort string
	Level           string
}

// clone returns a deep copy so a captured or inherited config cannot be
// mutated through the original's Enable pointer.
func (t *ThinkingConfig) clone() *ThinkingConfig {
	if t == nil {
		return nil
	}
	cp := *t
	if t.Enable != nil {
		enable := *t.Enable
		cp.Enable = &enable
	}
	return &cp
}

// appendThinkingOptions forwards thinking settings as model call options. The
// reply loop and ForkSummary share it so a fork sends the same options as the
// main request. An unset Enable adds no thinking toggle, preserving the
// provider default for effort-only or level-only configs.
func appendThinkingOptions(opts []model.CallOption, t *ThinkingConfig) []model.CallOption {
	if t == nil {
		return opts
	}
	if t.Enable != nil {
		opts = append(opts, model.WithThinking(*t.Enable, t.Budget))
	}
	if t.ReasoningEffort != "" {
		opts = append(opts, model.WithReasoningEffort(t.ReasoningEffort))
	}
	if t.Level != "" {
		opts = append(opts, model.WithThinkingLevel(t.Level))
	}
	return opts
}

// StateSchemaVersion is the newest ordinary schema LoadCheckpoint accepts.
// Ordinary writers stamp the lowest version that can carry the state: 1 by
// default, 2 with reply recovery counters, and 3 with thread state. A history
// fork has its own opt-in reader, LoadHistoryForkCheckpoint.
const StateSchemaVersion = 3

// AgentState holds conversation state for a session.
type AgentState struct {
	// HistoryFork is the non-executable display history of a history fork.
	HistoryFork   *CheckpointForkHistory `json:"checkpoint_history_fork,omitempty"`
	ReplyRecovery *ReplyRecoveryState    `json:"reply_recovery,omitempty"`
	SchemaVersion int                    `json:"schema_version,omitempty"`

	SessionID string
	Context   []*message.Msg
	Summary   string
	ReplyID   string
	CurIter   int

	PermissionCtx   *permission.Context `json:"permission_context,omitempty"`
	ToolCtx         *ToolStateContext   `json:"tool_context,omitempty"`
	TasksCtx        *TasksStateContext  `json:"tasks_context,omitempty"`
	MiddlewareState map[string]any      `json:"middleware_context,omitempty"`
	ReadCacheData   json.RawMessage     `json:"read_cache_data,omitempty"`
	// Plan is the current update_plan tracker state (see WithPlanTool). It
	// lives outside Context so compression and crash-resume preserve it.
	Plan []tool.PlanItem `json:"plan,omitempty"`
	// WorkingFacts (EXPERIMENTAL) holds salient facts extracted before
	// compaction discards messages (WithWorkingMemory). Like SummaryOffer it
	// does not raise the schema version: a loader that predates the field
	// drops the facts and the agent continues without them.
	WorkingFacts []WorkingFact `json:"working_facts,omitempty"`
	// SummaryOffer is a summary of the agent's own context
	// waiting for the compression trigger (OfferSummary). It is checkpointed
	// so an agent rebuilt from its checkpoint still holds it; a loader that
	// predates the field drops it, and the trigger then compresses
	// synchronously. It does not raise the schema version.
	SummaryOffer *SummaryOffer `json:"summary_offer,omitempty"`

	// Thread state (see ThreadUpdate). Any of these set makes
	// checkpoints carry at least schema version 3.

	// PeerSummary is a summary another participant's model wrote for this
	// agent's window (see ThreadUpdate). It is injected after the agent's own
	// summary on every call and is never rewritten by local compression.
	PeerSummary *PeerSummary `json:"peer_summary,omitempty"`
	// ThreadCursor is the last thread entry this agent has imported.
	ThreadCursor uint64 `json:"thread_cursor,omitempty"`
}

// ToolStateContext captures which tool groups are active for serialization.
type ToolStateContext struct {
	ActivatedGroups []string `json:"activated_groups"`
}

// TasksStateContext captures in-flight tasks for serialization.
type TasksStateContext struct {
	Tasks []TaskState `json:"tasks"`
}

// TaskState is the serializable form of a task.
type TaskState struct {
	ID          string   `json:"id"`
	Subject     string   `json:"subject"`
	Description string   `json:"description,omitempty"`
	State       string   `json:"state"`
	Owner       string   `json:"owner,omitempty"`
	Blocks      []string `json:"blocks,omitempty"`
	BlockedBy   []string `json:"blocked_by,omitempty"`
}

// AgentOption configures a UnifiedAgent.
type AgentOption func(*UnifiedAgent)

// WithToolkit sets the agent's toolkit.
// WithAgentDrivenCompression registers the compress_context tool (upstream
// #2143), letting the model compress the conversation history on its own
// initiative in addition to the automatic token-threshold compression.
func WithAgentDrivenCompression() AgentOption {
	return func(a *UnifiedAgent) {
		a.agentDrivenCompression = true
	}
}

func WithToolkit(tk *tool.Toolkit) AgentOption {
	return func(a *UnifiedAgent) { a.toolkit = tk }
}

// WithReactConfig sets the ReAct loop configuration.
func WithReactConfig(cfg ReactConfig) AgentOption {
	return func(a *UnifiedAgent) { a.reactCfg = cfg }
}

// WithModelConfig sets model call configuration.
func WithModelConfig(cfg ModelConfig) AgentOption {
	return func(a *UnifiedAgent) { a.modelCfg = cfg }
}

// WithState sets an initial agent state (for session recovery).
// WithStateSaver attaches a StateSaver used for automatic checkpointing
// (HARNESS_DESIGN F1). Checkpoints are written after every tool batch and
// when the reply parks awaiting user/external input, so a crashed process
// can resume mid-conversation via LoadCheckpoint + WithState.
//
// Crash semantics: checkpoints sit at batch boundaries. A crash mid-batch
// resumes by RE-EXECUTING THE WHOLE BATCH — side effects of batch tools are
// not exactly-once; prefer read-only/idempotent tools in crash-sensitive
// deployments.
func WithStateSaver(s StateSaver) AgentOption {
	return func(a *UnifiedAgent) { a.stateSaver = s }
}

func WithState(state *AgentState) AgentOption {
	return func(a *UnifiedAgent) {
		a.state = state
		a.retentionRestored = true
	}
}

// WithMiddlewares sets the middleware chain for the agent.
// Middlewares are applied in order: middlewares[0] is outermost.
func WithMiddlewares(mws ...middleware.Middleware) AgentOption {
	return func(a *UnifiedAgent) { a.middlewares = mws }
}

// WithContextConfig enables structured context compression.
// When set, the agent compresses its context window when token count exceeds
// the trigger ratio, using a model-generated structured summary.
// Also creates a ReadCache for file caching if none is already set.
func WithContextConfig(cfg *ContextConfig) AgentOption {
	return func(a *UnifiedAgent) {
		c := cfg.withDefaults()
		a.contextCfg = &c
		if a.readCache == nil {
			a.readCache = tool.NewReadCache(0, 0)
		}
	}
}

// WithContentBlockCompaction opts into experimental compaction of completed
// tool exchanges inside this agent's assistant messages. Requires
// WithContextConfig. Recent complete groups are retained when their estimated
// size fits the reserve target; the existing wholesale emergency fallback
// still applies when no useful split is possible.
func WithContentBlockCompaction() AgentOption {
	return func(a *UnifiedAgent) { a.contentBlockCompaction = true }
}

// WithReadCache sets a custom ReadCache for the agent.
// The cache is injected into the context for built-in tools.
func WithReadCache(rc *tool.ReadCache) AgentOption {
	return func(a *UnifiedAgent) { a.readCache = rc }
}

// WithPermissionContext configures a permission engine for the agent.
// When set, tool calls are checked against the engine before execution.
func WithPermissionContext(ctx *permission.Context) AgentOption {
	return func(a *UnifiedAgent) {
		a.engine = permission.NewEngine(ctx)
		a.confirmCh = make(chan event.UserConfirmResultEvent, 1)
		a.externalCh = make(chan event.ExternalExecutionResultEvent, 1)
	}
}

// withUnattended marks the agent as running without a user who could answer
// confirmation requests. Spawn sets it on every subagent: an Ask/Passthrough
// decision is denied immediately instead of blocking until the spawn timeout.
func withUnattended() AgentOption {
	return func(a *UnifiedAgent) { a.unattended = true }
}

// WithSkills sets the available skills for system prompt injection.
func WithSkills(skills []skill.Skill) AgentOption {
	return func(a *UnifiedAgent) {
		a.skills = skills
	}
}

// Offloader writes content to an external store and returns its path.
type Offloader interface {
	OffloadContent(ctx context.Context, content string, filename string) (path string, err error)
	OffloadToolResult(ctx context.Context, content string, toolCallID string) (path string, err error)
}

// WithOffloader sets the offloader used during context compression and tool
// result truncation. Compressed context and oversized tool results are
// offloaded to the workspace so they can be referenced later.
func WithOffloader(o Offloader) AgentOption {
	return func(a *UnifiedAgent) { a.offloader = o }
}

// WithLoopHooks registers loop.Hook instances that receive lifecycle
// notifications (model calls, tool executions, state transitions) from
// within the agent's replyLoop. This enables MetricsHook and TracingHook
// integration without changing the agent's internal control flow.
//
// BeforeToolExec and AfterToolExec receive protocol.StateAct and bracket the
// handling of a tool call, including any confirmation wait or external
// handshake and a denied outcome (with WithToolConcurrencyLimit, calls never
// admitted get none). Awaiting (asking or submitted) calls restored with
// WithState are bracketed the same way when the next reply re-prompts them,
// one at a time and without that admission. No transition to StateAct is
// reported for them: the loop's reported state stays StateWait.
// ResumeReplyStream returns restored asking calls to pending, so they take
// the ordinary path.
func WithLoopHooks(hooks ...loop.Hook) AgentOption {
	return func(a *UnifiedAgent) { a.hookRunner = loop.NewHookRunner(hooks...) }
}

// WithStateAwareness enables runtime state awareness injection into the system
// prompt. When enabled, the agent's current state (tasks, tool groups,
// permission mode) is appended to the system prompt before each model call.
func WithStateAwareness(enabled bool) AgentOption {
	return func(a *UnifiedAgent) { a.stateAwareness = enabled }
}

// WithResponseFormat sets a structured output response format for the agent.
// When configured, the agent will request the model to return output conforming
// to the specified format (e.g. json_schema) on every model call.
func WithResponseFormat(rf *model.ResponseFormat) AgentOption {
	return func(a *UnifiedAgent) { a.responseFormat = rf }
}

// NewUnifiedAgent creates the v2 unified agent.
//
// It panics if name is empty or model is nil: both are programmer errors that
// would otherwise surface as an obscure nil-dereference deep inside the reply
// loop. (This mirrors message.NewMsg, which also panics on invalid construction.)
// Options can reject invalid configuration during construction; explicitly
// configured WithToolConcurrencyLimit widths must be positive.
func NewUnifiedAgent(name, systemPrompt string, m model.ChatModel, opts ...AgentOption) *UnifiedAgent {
	if name == "" {
		panic("agent: NewUnifiedAgent requires a non-empty name")
	}
	if m == nil {
		panic("agent: NewUnifiedAgent requires a non-nil model")
	}
	a := &UnifiedAgent{
		name:           name,
		systemPrompt:   systemPrompt,
		model:          m,
		modelStreaming: true,
		toolkit:        tool.NewToolkit(),
		reactCfg:       ReactConfig{MaxIters: defaultUnifiedMaxIters},
		state:          &AgentState{SessionID: agentscope.GenerateID()},
	}
	for _, opt := range opts {
		opt(a)
	}
	// Restore session-granted working directories from a checkpoint. Rules
	// and mode are NOT merged back: learned rules persist through the
	// RuleStore/settings path, and the host's fresh configuration stays the
	// authority on both.
	if !a.durableApprovals && a.engine != nil && a.engine.Context != nil && a.state != nil && a.state.HistoryFork == nil &&
		a.state.PermissionCtx != nil && validateCheckpointSchema(a.state.SchemaVersion, a.state.HistoryFork) == nil {
		a.engine.MergeWorkingDirectories(a.state.PermissionCtx.WorkingDirectories)
	}
	// Upstream #2143: register the agent-driven compression tool AFTER all
	// options ran, so a WithToolkit replacement does not drop it.
	if a.agentDrivenCompression && a.toolkit != nil {
		a.toolkit.AddGroup("context_management",
			tool.NewCompressContextTool(a.compressContextForTool))
	}
	// Same late-registration rationale for the plan and context-budget tools.
	if a.planToolEnabled && a.toolkit != nil {
		a.toolkit.AddGroup("plan", tool.NewUpdatePlanTool(a.updatePlanFromTool))
	}
	if a.contextRemainingEnabled && a.toolkit != nil {
		a.toolkit.AddGroup("context_budget", tool.NewContextRemainingTool(a.contextRemainingForTool))
	}
	// Plan mode needs the permission engine its tools switch; without
	// WithPermissionContext there is nothing to gate, so the tools are not
	// registered (see WithPlanModeTools).
	if a.planModeEnabled && a.toolkit != nil && a.engine != nil {
		pm, err := permission.NewPlanMode(a.engine)
		if err != nil {
			panic(err)
		}
		a.planMode = pm
		a.toolkit.AddGroup("plan_mode",
			tool.NewEnterPlanModeTool(pm),
			tool.NewExitPlanModeTool(pm))
	}
	return a
}

// Name returns the agent name.
func (a *UnifiedAgent) Name() string { return a.name }

// Reply processes input and returns the current assistant message (synchronous).
// Cancellation is checked after draining events and under the state lock before
// returning success, including when a terminal event was already received.
// On cancellation the return message is nil; recorded partial state is retained.
// Calls an earlier reply left without a result are closed first, as
// ReplyStream describes.
func (a *UnifiedAgent) Reply(ctx context.Context, input string) (*message.Msg, error) {
	if a.durableApprovals {
		return nil, errors.New("agent: use ReplyStream for durable approvals")
	}
	ch, err := a.replyStream(ctx, input, nil, false, false)
	if err != nil {
		return nil, err
	}

	var replyID string
	var replyErr error
	for evt := range ch {
		if start, ok := evt.(event.ReplyStartEvent); ok {
			replyID = start.ReplyID
		}
		if end, ok := evt.(event.ReplyEndEvent); ok && end.ReplyID == replyID && end.FinishedReason == types.ReplyError {
			if end.Error != nil {
				replyErr = fmt.Errorf("agent %s: %s", a.name, end.Error.Message)
			} else {
				replyErr = fmt.Errorf("agent %s: reply failed", a.name)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if replyErr != nil {
		return nil, replyErr
	}

	// Match this invocation, never a reply already present in history.
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i := len(a.state.Context) - 1; i >= 0; i-- {
		msg := a.state.Context[i]
		if replyID != "" && msg.ID == replyID && msg.Role == message.RoleAssistant && msg.Name == a.name {
			if a.retentionOwned != nil {
				v, err := a.retentionCopyLocked(ctx, msg)
				if err != nil {
					return nil, err
				}
				return v.(*message.Msg), nil
			}
			return msg, nil
		}
	}
	return nil, fmt.Errorf("agent %s: no response generated", a.name)
}

// ReplyStream processes input and returns a channel of events (streaming).
// Callers must drain the channel until it closes (or cancel ctx): an
// abandoned stream wedges the forwarder and keeps the agent's in-flight
// reply slot held, which also blocks NewConversation.
//
// Before recording the input, the reply closes this agent's tool calls that
// an earlier reply left without a result, as a restored checkpoint can hold
// them: nothing runs and nothing is asked again. Each gets an interrupted
// result in its call's message, saying that a call awaiting approval did not
// run or that another call's outcome is unknown (for a submitted external
// call, also that a result the host returns now is not recorded), and
// answers still queued for earlier requests are dropped. The reply reports them with a
// ToolCallsInterruptedEvent. ResumeReplyStream continues such calls instead.
// While another reply core of this agent is still running (a canceled reply
// whose tool ignores cancellation), nothing is closed or dropped: that core
// may record its results after this input, a submitted call it waits for is
// requested again, and a call it awaits approval for ends this reply with a
// waiting message. Wait for the earlier core before starting a reply. Reply
// does the same.
func (a *UnifiedAgent) ReplyStream(ctx context.Context, input string) (<-chan event.Event, error) {
	return a.replyStream(ctx, input, nil, false, true)
}

func (a *UnifiedAgent) replyStream(ctx context.Context, input string, msg *message.Msg, resume, permissionHooks bool) (<-chan event.Event, error) {
	return a.startReply(ctx, input, msg, resume, permissionHooks, nil)
}

func (a *UnifiedAgent) startReply(ctx context.Context, input string, msg *message.Msg, resume, permissionHooks bool, answer *interruptAnswer) (<-chan event.Event, error) {
	if err := a.validateDurableConfig(); err != nil {
		return nil, err
	}
	if input == "" && msg == nil && !resume {
		return nil, fmt.Errorf("agent %s: empty input", a.name)
	}

	// Conversation exclusivity: while a Conversation owns the agent, only
	// its own turns (carrying the conversation handle) may run.
	a.mu.Lock()
	if a.durableApprovals && (a.state == nil || a.state.SessionID == "") {
		a.mu.Unlock()
		return nil, errors.New("agent: durable approvals require a session ID")
	}
	if a.activeConv != nil {
		if th := conversationTurnFrom(ctx); th == nil || th.conv != a.activeConv {
			a.mu.Unlock()
			return nil, fmt.Errorf("agent %s: a conversation is active; submit input via Conversation.Submit", a.name)
		}
	}
	if err := validateCheckpointSchema(a.state.SchemaVersion, a.state.HistoryFork); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	historySaver, historyEnabled := a.stateSaver.(CheckpointHistorySaver)
	if a.state.HistoryFork != nil {
		if !historyEnabled {
			a.mu.Unlock()
			return nil, fmt.Errorf("agent: a checkpoint history fork needs a CheckpointHistorySaver to start a reply")
		}
		if a.engine == nil || a.engine.Context == nil {
			a.mu.Unlock()
			return nil, fmt.Errorf("agent: a checkpoint history fork needs a current host permission context to start a reply")
		}
	}
	var history *historyReply
	if historyEnabled {
		a.historyGeneration++
		if a.activeReplies == 0 && a.runningCores == 0 {
			history = &historyReply{owner: a, saver: historySaver, sessionID: a.state.SessionID, generation: a.historyGeneration}
		}
	}
	a.invalidateRetentionLocked()
	a.activeReplies++
	a.mu.Unlock()
	if history != nil {
		expected, err := history.saver.CheckpointGeneration(ctx, history.sessionID)
		if err == nil {
			history.expected = expected
			ctx = context.WithValue(ctx, historyReplyKey{}, history)
		} else {
			logging.Warn("checkpoint history generation unavailable", "err", err)
			history = nil
		}
	}

	// Attach MiddleContext to the Go context for middleware state storage.
	mc := middleware.MiddleContext{}
	ctx = middleware.WithMiddleContext(ctx, mc)
	var run *replyRecoveryRun
	if a.replyRecovery {
		var err error
		ctx, run, err = a.beginRecovery(ctx, resume, answer)
		if err != nil {
			a.replyDone()
			return nil, err
		}
	}

	if a.readCache != nil {
		ctx = tool.WithReadCache(ctx, a.readCache)
	}

	// Wrap replyLoop through the OnReply middleware chain (an empty chain
	// is the identity), then observe the chain's output from this
	// agent-owned forwarder: it records whether each ReplyEndEvent escapes
	// the chain (swallow detection, Python #2322) and strips the internal
	// round-boundary sentinel.
	verdict := make(chan bool, 8)
	// Capture the owner's scope even if middleware replaces the core context.
	ownerCtx := ctx
	core := func(ctx context.Context, ri middleware.ReplyInput) <-chan event.Event {
		ch := make(chan event.Event, 32)
		release, accepted := runctx.Start(ownerCtx)
		if !accepted {
			close(ch)
			return ch
		}
		if run != nil && (recoveryRun(ctx) != run || !run.startCore()) {
			release()
			ch <- event.NewReplyEndEventWithError("", "", types.ErrorInternal, "recovery middleware must preserve its context and invoke an active reply at most once")
			close(ch)
			return ch
		}
		if history != nil {
			a.mu.Lock()
			if history.coreStarted {
				a.historyGeneration++
			}
			history.coreStarted = true
			a.mu.Unlock()
			ctx = context.WithValue(ctx, historyReplyKey{}, history)
		}
		a.coreStarted()
		go func() {
			defer release()
			// Keep these defers in this order: the core is released before
			// its channel closes, so a consumer that sees the stream end never
			// finds the core still counted (between-replies seams would refuse).
			defer close(ch)
			defer a.coreFinished()
			a.replyLoop(ctx, ri.UserInput, msg, ch, verdict, permissionHooks && !resume)
		}()
		return ch
	}
	chain := middleware.BuildReplyChain(a.middlewares, core)
	chainOut := chain(ctx, middleware.ReplyInput{
		AgentName: a.name,
		UserInput: input,
	})

	out := make(chan event.Event, 32)
	go func() {
		defer close(out)
		if answer != nil {
			defer answer.signal(ErrInterruptConflict)
		}
		defer a.sealRecovery(run)
		defer a.replyDone()
		// Conversation turns keep forwarding on the session context: after
		// Interrupt cancels the turn context, the terminal ReplyEnd must
		// still escape instead of racing ctx.Done() in the select below.
		fwdCtx := ctx
		if th := conversationTurnFrom(ctx); th != nil {
			fwdCtx = th.conv.ctx
		}
		var curReplyID string
		failurePublished := false
		sawEnd := false
		for evt := range chainOut {
			switch e := evt.(type) {
			case event.ReplyStartEvent:
				curReplyID = e.ReplyID
				sawEnd = false
			case event.ReplyEndEvent:
				e = a.acceptRecoveryEnd(ctx, &e)
				evt = e
				if run != nil && run.err() != nil {
					failurePublished = true
				}
				if e.ReplyID == curReplyID {
					sawEnd = true
				}
			case event.CustomEvent:
				if e.Name == roundBoundSentinel {
					select {
					case verdict <- sawEnd:
					default:
					}
					sawEnd = false
					continue
				}
			}
			select {
			case out <- evt:
			case <-fwdCtx.Done():
				return
			}
		}
		if run != nil && run.err() != nil && !failurePublished {
			emit(fwdCtx, out, event.NewReplyEndEventWithError(a.state.SessionID, curReplyID, types.ErrorInternal, checkpointError(run.err()).Message))
		}
	}()
	return out, nil
}

// replyDone releases one in-flight reply slot (see activeReplies).
func (a *UnifiedAgent) replyDone() {
	a.mu.Lock()
	a.invalidateRetentionLocked()
	a.activeReplies--
	a.mu.Unlock()
}

// coreStarted counts a reply core that is about to run (see runningCores).
func (a *UnifiedAgent) coreStarted() {
	a.mu.Lock()
	a.invalidateRetentionLocked()
	if a.runningCores == 0 {
		a.coresIdle = make(chan struct{})
	}
	a.runningCores++
	a.mu.Unlock()
}

// coreFinished releases a reply core once replyLoop has returned.
func (a *UnifiedAgent) coreFinished() {
	a.mu.Lock()
	a.invalidateRetentionLocked()
	a.runningCores--
	if a.runningCores == 0 {
		close(a.coresIdle)
		a.coresIdle = nil
	}
	a.mu.Unlock()
}

// Observe injects external messages into the agent's context.
// It validates each message: system-role messages and messages containing
// tool_call, tool_result, or thinking blocks are rejected.
//
// Observe is not safe to call while a reply is running: an injection that
// lands between a pending tool_call and its tool_result splits the pair and
// orphans the call. When a Conversation is active, use Conversation.Submit
// instead — it injects only at the certified StateReason boundary.
func (a *UnifiedAgent) Observe(ctx context.Context, msgs []*message.Msg) error {
	if a.durableApprovals {
		return errors.New("agent: use ReplyStream for durable input")
	}
	if a.retentionOwned != nil {
		a.mu.Lock()
		v, err := a.retentionCopyLocked(ctx, msgs)
		a.mu.Unlock()
		if err != nil {
			return err
		}
		msgs = v.([]*message.Msg)
	}

	for _, m := range msgs {
		if m == nil {
			continue
		}
		if m.Role == message.RoleSystem {
			return fmt.Errorf("observe: system-role messages are not allowed")
		}
		if len(m.GetContentBlocks(message.ContentBlockToolCall)) > 0 {
			return fmt.Errorf("observe: messages containing tool_call blocks are not allowed")
		}
		if len(m.GetContentBlocks(message.ContentBlockToolResult)) > 0 {
			return fmt.Errorf("observe: messages containing tool_result blocks are not allowed")
		}
		if len(m.GetContentBlocks(message.ContentBlockThinking)) > 0 {
			return fmt.Errorf("observe: messages containing thinking blocks are not allowed")
		}
	}

	a.mu.Lock()
	a.invalidateRetentionLocked()
	defer a.mu.Unlock()
	for _, m := range msgs {
		if m != nil {
			a.state.Context = append(a.state.Context, m)
		}
	}
	return nil
}

// SubmitUserConfirm submits a user confirmation result for pending tool calls.
// Call this after receiving a RequireUserConfirmEvent from the event stream.
// Set ReplyID to that event's ReplyID: a waiting reply drops a result naming
// another reply, because tool-call IDs may repeat across replies.
// ResumeReplyStream asks again under the reply ID the checkpoint held. An
// empty ReplyID matches the waiting reply, by tool-call ID only.
func (a *UnifiedAgent) SubmitUserConfirm(result *event.UserConfirmResultEvent) {
	if a.durableApprovals {
		return
	}
	if a.confirmCh != nil {
		a.confirmCh <- *result
	}
}

// SubmitExternalResult submits results from external tool execution.
// Call this after receiving a RequireExternalExecutionEvent from the event
// stream. Results whose IDs match no pending call are parked for other
// waiters (batched results); the wait ends only on a matching result or
// context cancellation. Set ReplyID to the request event's ReplyID, as for
// SubmitUserConfirm: a result naming another reply is dropped whole, and an
// empty ReplyID matches by tool-call ID only.
// Submission transfers ownership of the result objects and their nested maps
// and slices to the agent. Do not mutate them after this call.
func (a *UnifiedAgent) SubmitExternalResult(result *event.ExternalExecutionResultEvent) {
	if a.externalCh != nil {
		a.externalCh <- *result
	}
}

// SubmitUserConfirmContext is SubmitUserConfirm with a context.
// The confirmation channel holds one value. While a reply
// core is running the call waits for room, and returns ctx.Err() instead of
// blocking once ctx ends. While no reply core is running nothing can be
// waiting for the value, so a value still in the channel (one a reply that
// has since ended never read) is dropped and result takes its place, to be
// read by the next reply, whose waiters match it as SubmitUserConfirm
// describes; a next reply with new input that closes unanswered calls drops
// it instead (see ReplyStream). A value a running reply may still read is
// never dropped. It returns ctx.Err() at once when ctx has already ended, and
// an error when result or ctx is nil or the agent has no permission context
// (WithPermissionContext), which is what creates the channel.
func (a *UnifiedAgent) SubmitUserConfirmContext(ctx context.Context, result *event.UserConfirmResultEvent) error {
	if a.durableApprovals {
		return ErrInterruptConflict
	}
	if result == nil {
		return fmt.Errorf("agent %s: submit confirmation: nil result", a.name)
	}
	return submitHandshake(ctx, a, a.confirmCh, *result, "confirmation")
}

// SubmitExternalResultContext is SubmitExternalResult with a context,
// with the waiting and stale-value rules of
// SubmitUserConfirmContext. Submission transfers ownership of the result
// objects and their nested maps and slices to the agent.
func (a *UnifiedAgent) SubmitExternalResultContext(ctx context.Context, result *event.ExternalExecutionResultEvent) error {
	if result == nil {
		return fmt.Errorf("agent %s: submit external result: nil result", a.name)
	}
	return submitHandshake(ctx, a, a.externalCh, *result, "external result")
}

// submitHandshake sends v on ch, one of the agent's one-value handshake
// channels, following SubmitUserConfirmContext's rules.
func submitHandshake[T any](ctx context.Context, a *UnifiedAgent, ch chan T, v T, what string) error {
	if ctx == nil {
		return fmt.Errorf("agent %s: submit %s: nil context", a.name, what)
	}
	if ch == nil {
		return fmt.Errorf("agent %s: submit %s: no permission context is configured, so no reply waits for it", a.name, what)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		a.mu.Lock()
		if a.runningCores == 0 {
			// No reply core runs, and none can start while mu is held: the
			// channel has no reader, so a value in it is stale. Replace it.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- v:
				a.mu.Unlock()
				return nil
			default:
				// A SubmitUserConfirm or SubmitExternalResult call that does
				// not take mu filled the channel in between; try again.
			}
			a.mu.Unlock()
			continue
		}
		idle := a.coresIdle
		a.mu.Unlock()
		select {
		case ch <- v:
			return nil
		case <-idle:
			// The last reply core ended while the channel was full; loop to
			// drop the value it left unread.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// PermissionEngine returns the agent's permission engine, or nil if not configured.
func (a *UnifiedAgent) PermissionEngine() *permission.Engine {
	return a.engine
}

// ReadCache returns the agent's file read cache, or nil if not configured.
func (a *UnifiedAgent) ReadCache() *tool.ReadCache {
	return a.readCache
}

// roundBoundSentinel names the internal CustomEvent emitted after each
// ReplyEndEvent: the agent-owned forwarder outside the middleware chain
// uses it to report whether the end event escaped the chain (was not
// swallowed). Middleware MUST forward CustomEvent values whose name starts
// with "agentscope." — dropping them stalls swallow detection until the
// reply context ends.
const roundBoundSentinel = "agentscope.round_bound"

// replyLoop runs one reply and emits its events on ch. The caller (the core
// goroutine in replyStream) closes ch after replyLoop returns.
func (a *UnifiedAgent) replyLoop(ctx context.Context, input string, msg *message.Msg, ch chan<- event.Event, verdict <-chan bool, permissionHooks bool) {
	// Conversation turns emit terminal events on the session context:
	// Interrupt cancels the turn context before these fire, and a
	// canceled-ctx select may silently drop the ReplyEnd (the host would
	// see the turn hang). Non-conversation replies keep ctx, so behavior
	// is unchanged outside conversations.
	endCtx := ctx
	if th := conversationTurnFrom(ctx); th != nil {
		endCtx = th.conv.ctx
	}

	hooks := a.hookRunner
	if hooks == nil {
		hooks = loop.NewHookRunner()
	}

	replyID := agentscope.GenerateID()
	run := recoveryRun(ctx)
	if run != nil {
		defer a.recoveryCoreDone(run)
		run.mu.Lock()
		if run.resume {
			replyID = run.id
		} else {
			run.id = replyID
		}
		run.mu.Unlock()
	}
	a.clearConfirmStash()
	a.clearExternalStash()
	a.handedOff.Store(false) // a handoff mark never outlives the reply that made it

	a.mu.Lock()
	a.state.ReplyID = replyID
	if run == nil || !run.resume {
		a.state.CurIter = 0
	}
	a.mu.Unlock()
	a.beginTurnStats()

	// HARNESS_DESIGN A2: make the reply ID visible to middleware hooks
	// (recorders, etc.) via the MiddleContext and to audit loggers via ctx.
	if mc := middleware.GetMiddleContext(ctx); mc != nil {
		mc.Set("agent", "reply_id", replyID)
	}
	ctx = audit.WithReplyID(ctx, replyID)

	hooks.OnLoopStart()
	defer hooks.OnLoopEnd(nil)

	emit(ctx, ch, event.NewReplyStartEvent(a.state.SessionID, replyID, a.name, message.RoleAssistant))

	if msg != nil && input != replyMessageText(msg) {
		a.emitTurnStats(endCtx, ch, replyID)
		emit(endCtx, ch, event.NewReplyEndEventWithError(a.state.SessionID, replyID, types.ErrorInvalidRequest, "OnReply cannot rewrite typed message text"))
		return
	}

	var interrupted []interruptedCall
	a.mu.Lock()
	if run == nil || !run.resume {
		if ctx.Err() == nil {
			a.closeHistoryTraceLocked()
		}
		// New input closes the calls an earlier reply left without a
		// result; their results go before the input (see
		// interruptUnansweredCallsLocked). The answers still queued for
		// them go too. While another core of this agent has not returned
		// (a canceled reply whose tool ignores cancellation), it may still
		// record results or read answers, so its calls are left to it.
		if a.runningCores == 1 {
			interrupted = a.interruptUnansweredCallsLocked()
			if len(interrupted) > 0 {
				dropQueuedAnswers(a.confirmCh)
				dropQueuedAnswers(a.externalCh)
			}
		} else {
			logrus.WithField("agent", a.name).Debug("another reply core is still running; calls without a result are left to it")
		}
		userMsg := msg
		if userMsg == nil {
			userMsg = message.UserMsg(a.name, input)
		}
		// WithThreadInput: the input is a thread entry; tag it and raise the
		// cursor in the same state update.
		if seq, ok := threadInputFrom(ctx); ok {
			if msg != nil {
				userMsg = copyReplyMessage(msg)
			}
			a.tagThreadInputLocked(userMsg, seq)
		}
		a.state.Context = append(a.state.Context, userMsg)
	}
	a.mu.Unlock()
	emitInterruptedCalls(ctx, ch, replyID, interrupted)

	if run != nil && !(a.durableApprovals && run.resume) {
		if err := a.checkpointBoundary(ctx); err != nil {
			a.emitTurnStats(endCtx, ch, replyID)
			emit(endCtx, ch, event.NewReplyEndEventWithError(a.state.SessionID, replyID, types.ErrorInternal, checkpointError(err).Message))
			return
		}
	}
	var skipForkCapture bool
	modelCallHandler := a.buildModelCallHandler(ch, replyID, &skipForkCapture)
	actingHandler := a.buildActingHandler()

	// Swallow loop (Python #2322): an OnReply middleware may swallow the
	// ReplyEndEvent (receive it without forwarding it) to force another
	// reasoning-acting round. Detection: after emitting the end event the
	// loop emits an internal sentinel; the agent-owned forwarder outside
	// the chain reports on `verdict` whether the end event escaped. A new
	// round restarts the iteration counter, which also unblocks a swallowed
	// exceed-max-iters end. Interrupted and handed-off ends cannot be
	// swallowed.
	madeProgress := true
	for {
		var complete bool
		reason, progress, errInfo := a.reactRound(ctx, ch, replyID, hooks, modelCallHandler, actingHandler, permissionHooks, &complete, &skipForkCapture)
		if run != nil && run.err() != nil {
			a.emitTurnStats(endCtx, ch, replyID)
			emit(endCtx, ch, event.NewReplyEndEventWithError(a.state.SessionID, replyID, types.ErrorInternal, checkpointError(run.err()).Message))
			return
		}
		if progress {
			madeProgress = true
		}

		if run != nil && run.durable != nil && reason == types.ReplyHandedOff {
			run.durable.terminal.Store(true)
		}
		if reason == types.ReplyInterrupted || reason == types.ReplyHandedOff {
			// Cannot be swallowed to continue the reply (Python parity). A
			// handed-off end is final too: the foreground already moved to
			// another participant, so no middleware may start another round.
			a.emitTurnStats(endCtx, ch, replyID)
			emit(endCtx, ch, event.NewReplyEndEventWithReason(a.state.SessionID, replyID, reason))
			return
		}

		if run != nil && run.durable != nil {
			run.durable.terminal.Store(true)
		}
		if errInfo != nil {
			emit(endCtx, ch, event.NewReplyEndEventWithError(a.state.SessionID, replyID, errInfo.Type, errInfo.Message))
		} else {
			end := event.NewReplyEndEventWithReason(a.state.SessionID, replyID, reason)
			if complete {
				a.setHistoryCandidate(ctx, checkpointHistoryReply(ctx), &end)
			}
			emit(endCtx, ch, end)
		}

		emit(ctx, ch, event.NewCustomEvent(replyID, roundBoundSentinel, nil))
		select {
		case delivered := <-verdict:
			if run != nil && run.durable != nil {
				run.durable.terminal.Store(false)
			}
			a.setHistoryCandidate(ctx, checkpointHistoryReply(ctx), nil)
			if delivered {
				// The end event escaped; stats follow it (a swallowed round
				// must not surface partial-turn stats as final).
				a.emitTurnStats(endCtx, ch, replyID)
				return
			}
			// Swallowed: force another round — unless the middleware keeps
			// swallowing without any reasoning/acting in between (busy loop).
			if !madeProgress {
				logrus.WithField("agent", a.name).Error(
					"a middleware swallowed the ReplyEndEvent twice without any reasoning/acting in between; ending the reply")
				emit(ctx, ch, event.NewCustomEvent(replyID, "error.swallow_loop", map[string]any{
					"error": "a middleware swallowed the ReplyEndEvent twice without progress",
				}))
				// Keep the reply start/end pairing intact.
				a.emitTurnStats(endCtx, ch, replyID)
				emit(endCtx, ch, event.NewReplyEndEventWithError(a.state.SessionID, replyID,
					types.ErrorInternal, "ReplyEndEvent swallowed repeatedly without progress"))
				return
			}
			madeProgress = false
			continue
		case <-ctx.Done():
			return
		}
	}
}

// reactRound runs one reasoning-acting cycle until an exit condition:
// final text (completed), iteration exhaustion (exceed_max_iters), model
// failure (error), context cancellation (interrupted), a committed handoff
// after a tool step (handed_off), or a parked wait
// state. It emits every lifecycle event except ReplyEndEvent, which the
// swallow loop in replyLoop owns.
func (a *UnifiedAgent) reactRound(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	hooks *loop.HookRunner,
	modelCallHandler middleware.ModelCallHandler,
	actingHandler middleware.ActingHandler,
	permissionHooks bool,
	complete *bool,
	skipForkCapture *bool,
) (reason types.ReplyFinishedReason, madeProgress bool, errInfo *types.ReplyErrorInfo) {
	curState := protocol.StateReason
	finishedNormally := false
	incomplete := false

	overflowRecoveries := 0
	startIteration := 0
	if run := recoveryRun(ctx); run != nil {
		startIteration = run.iteration()
	}
reactLoop:
	for iter := startIteration; iter < a.reactCfg.MaxIters; iter++ {
		a.recordIteration(iter)
		if run := recoveryRun(ctx); run != nil {
			run.setIteration(iter)
		}
		if ctx.Err() != nil {
			return types.ReplyInterrupted, madeProgress, nil
		}
		a.mu.Lock()
		a.state.CurIter = iter
		a.mu.Unlock()

		// State machine: decide next action based on tool call states
		nextState, exitMsg := a.checkNextAction()

		if nextState != curState {
			hooks.OnStateTransition(curState, nextState, iter)
			curState = nextState
		}

		switch nextState {
		case protocol.StateWait:
			if a.durableApprovals {
				recoveryRun(ctx).fail(ErrCheckpointSchema)
				return types.ReplyError, madeProgress, checkpointError(ErrCheckpointSchema)
			}
			// Crash-recovery re-prompt (HARNESS_DESIGN F1): under
			// ResumeReplyStream, submitted calls have no blocked waiter, so
			// their execution is requested again (a reply with new input has
			// closed them instead). Of the calls another running core still
			// awaits, a submitted one is requested again and one awaiting
			// approval is left to it. When nothing is awaiting (e.g. an
			// external system parked us), fall through to the wait exit.
			if err := a.checkpointBoundary(ctx); err != nil {
				return types.ReplyError, madeProgress, checkpointError(err)
			}
			if a.repromptAwaitingCalls(ctx, ch, replyID, actingHandler, hooks, iter) {
				// Checkpoint again after the inline execution of resumed
				// calls: the pre-reprompt snapshot still holds the
				// ASKING/SUBMITTED call, and a crash before the next
				// batch-boundary checkpoint would re-execute an
				// already-executed tool on resume (HARNESS review M-2).
				if run := recoveryRun(ctx); run != nil {
					run.setIteration(iter + 1)
				}
				if err := a.checkpointBoundary(ctx); err != nil {
					return types.ReplyError, madeProgress, checkpointError(err)
				}
				madeProgress = true
				if a.handedOff.Load() {
					return types.ReplyHandedOff, madeProgress, nil
				}
				continue
			}
			// Waiting for external events — emit to consumer, don't save to context
			if exitMsg != nil {
				emitContentEvents(ctx, ch, replyID, exitMsg.Content)
			}
			return types.ReplyCompleted, madeProgress, nil

		case protocol.StateAct:
			// Execute pending tool calls from prior iteration
			toolCalls := a.getExecutableToolCalls()
			// WithExclusiveTools: a mixed step is answered with error results
			// and nothing runs (toolCalls comes back empty).
			toolCalls = a.enforceExclusiveTools(ctx, ch, replyID, toolCalls)
			if a.durableApprovals {
				if stop := a.durableStep(ctx, ch, replyID, toolCalls, hooks, iter); stop {
					return types.ReplyInterrupted, true, nil
				}
			} else if a.toolConcurrencyLimit > 0 {
				a.executeBoundedToolStep(ctx, ch, replyID, toolCalls, actingHandler, hooks, curState, iter, false)
			} else {
				a.recordToolCalls(len(toolCalls))
				batches := batchToolCalls(toolCalls, a.toolkit, a.wouldRequireHITL)
				for _, batch := range batches {
					if batch.concurrent && len(batch.calls) > 1 {
						for _, tc := range batch.calls {
							hooks.BeforeToolExec(curState, iter, tc.Name)
						}
						a.executeConcurrentBatch(ctx, ch, replyID, batch.calls, actingHandler)
						for _, tc := range batch.calls {
							hooks.AfterToolExec(curState, iter, tc.Name, nil)
						}
					} else {
						for _, tc := range batch.calls {
							hooks.BeforeToolExec(curState, iter, tc.Name)
							a.executeAndRecord(ctx, ch, replyID, &tc, actingHandler, false)
							hooks.AfterToolExec(curState, iter, tc.Name, nil)
						}
					}
				}
			}
			madeProgress = true
			// Checkpoint at the batch boundary (HARNESS_DESIGN F1): a crash
			// after this point resumes from the recorded results, never
			// mid-batch.
			if run := recoveryRun(ctx); run != nil {
				run.setIteration(iter + 1)
			}
			if err := a.checkpointBoundary(ctx); err != nil {
				return types.ReplyError, madeProgress, checkpointError(err)
			}
			if a.toolConcurrencyLimit > 0 && ctx.Err() != nil {
				return types.ReplyInterrupted, madeProgress, nil
			}
			// MarkHandedOff: the step committed a handoff; end without
			// another model call.
			if a.handedOff.Load() {
				return types.ReplyHandedOff, madeProgress, nil
			}
			// Transition back to Reason after acting
			hooks.OnStateTransition(curState, protocol.StateReason, iter)
			curState = protocol.StateReason
			continue

		case protocol.StateReason:
			// Conversation steering drain (EXPERIMENTAL): user input queued
			// via Conversation.Submit during the turn is injected here — the
			// certified boundary where checkNextAction has confirmed no tool
			// call awaits its result, so appending user messages can never
			// split a tool_call/tool_result pair (ad-hoc mid-turn Observe
			// injection lacks this guarantee).
			if th := conversationTurnFrom(ctx); th != nil {
				if err := a.drainConversationOps(ctx, ch, replyID, th.conv); err != nil {
					return types.ReplyError, madeProgress, checkpointError(err)
				}
			}
			// Thread boundary input (WithBoundaryInput) uses the same
			// certified boundary, with or without a Conversation.
			if a.boundaryInput != nil {
				if end, errInfo := a.drainBoundaryInput(ctx, ch, replyID); end != "" {
					return end, madeProgress, errInfo
				}
			}

			// Compress context before model call. Detect whether compression
			// actually happened by observing state.Summary change, and emit a
			// "compacted" CustomEvent so consumers can surface it (e.g. lathe's
			// TUI / stream-json). This avoids changing compressContext's return
			// signature or the middleware CompressHandler API.
			a.mu.Lock()
			prevSummary := a.state.Summary
			prevCompaction := a.compactionVersion
			a.mu.Unlock()
			if err := a.compressContext(ctx); err != nil {
				if errors.Is(err, model.ErrModelContentPolicy) {
					info := classifyReplyError(err)
					return types.ReplyError, madeProgress, &info
				}
				logrus.WithError(err).WithField("agent", a.name).Warn("context compression failed")
			}
			a.mu.Lock()
			compacted := (a.state.Summary != prevSummary && a.state.Summary != "") || a.compactionVersion != prevCompaction
			a.mu.Unlock()
			if compacted {
				emit(ctx, ch, event.NewCustomEvent(replyID, "compacted", nil))
			}
			// Upstream #2433: surface compression-call usage as a
			// model-call-end event so budgets, cost tracking and
			// reply-message accounting include it.
			if cu := a.takeCompressionUsage(); cu != nil {
				a.recordModelCallUsage(cu)
				emit(ctx, ch, event.NewModelCallEndEventWithCache(replyID,
					cu.InputTokens, cu.OutputTokens,
					cu.CacheCreationInputTokens, cu.CacheInputTokens))
			}

			modelMsgs := a.prepareModelInput(ctx)
			schemas := a.toolkit.GetToolSchemas()

			hooks.BeforeModelCall(curState, iter)
			emit(ctx, ch, event.NewModelCallStartEvent(replyID, ""))

			resp, err := modelCallHandler(ctx, &middleware.ModelCallInput{
				AgentName: a.name,
				Messages:  modelMsgs,
				Tools:     schemas,
			})
			if err == nil && resp == nil {
				err = fmt.Errorf("agent: model returned no response")
			}
			if err == nil && resp != nil && errors.Is(resp.Error, model.ErrModelContentPolicy) {
				err = resp.Error
				a.recordModelCallUsage(resp.Usage)
			}
			if err != nil {
				hooks.AfterModelCall(curState, iter, err)
				logrus.WithError(err).Error("agent: model call failed")
				emitModelCallEnd(ctx, ch, replyID, resp)
				if ctx.Err() != nil {
					return types.ReplyInterrupted, madeProgress, nil
				}
				// The provider rejected the request as too large. The token
				// estimate that gates automatic compression is heuristic, so
				// this happens in practice; recover like codex does: shrink
				// the context and retry the same step instead of killing the
				// reply. Bounded so a wedged request still fails honestly.
				// Never replay a published prefix after a continuation overflows.
				if model.IsContextLimitExceeded(err) && !errors.Is(err, errContinuation) && overflowRecoveries < maxContextOverflowRecoveries {
					overflowRecoveries++
					logrus.WithError(err).WithField("agent", a.name).Warn(
						"provider reports context overflow; shrinking context and retrying")
					emit(ctx, ch, event.NewCustomEvent(replyID, "context_overflow_recovery",
						map[string]any{"attempt": overflowRecoveries}))
					a.recoverContextOverflow(ctx)
					iter--
					continue
				}
				info := classifyReplyError(err)
				return types.ReplyError, madeProgress, &info
			}

			hooks.AfterModelCall(curState, iter, nil)
			madeProgress = true

			// Upstream #2350: a provider can deliver a partial reply and
			// report the truncation on ChatResponse.Error instead of failing
			// the call. Nothing downstream inspected that field, so a
			// cut-off stream was indistinguishable from a complete one.
			// Surface it for operators and consumers; the accumulated
			// content is still saved and used, because a truncated reply is
			// usually more useful than none.
			if resp.Error != nil {
				logrus.WithError(resp.Error).WithField("agent", a.name).
					Warn("model returned a partial response")
				emit(ctx, ch, event.NewCustomEvent(replyID, "model_partial_response",
					map[string]any{"error": resp.Error.Error()}))
			}

			var inputTok, outputTok, cacheCreate, cacheRead int
			if resp.Usage != nil {
				inputTok = resp.Usage.InputTokens
				outputTok = resp.Usage.OutputTokens
				cacheCreate = resp.Usage.CacheCreationInputTokens
				cacheRead = resp.Usage.CacheInputTokens
				if total := resp.Usage.EffectiveInputTokens(); total > 0 {
					a.mu.Lock()
					a.lastModelInputTokens = total
					a.mu.Unlock()
				}
			}
			a.recordModelCallUsage(resp.Usage)
			emit(ctx, ch, event.NewModelCallEndEventWithCache(replyID, inputTok, outputTok, cacheCreate, cacheRead))

			// Transition to Inspect after model call
			hooks.OnStateTransition(curState, protocol.StateInspect, iter)
			curState = protocol.StateInspect

			// A length stop can hide later calls even when the first call parses.
			// Reject the whole batch before persisting a recovery checkpoint.
			original := resp
			var rejected bool
			resp, rejected = truncated.WithoutTools(resp)
			incomplete = incomplete || rejected || resp.Error != nil ||
				resp.StopReason == model.StopReasonLength || resp.StopReason == model.StopReasonContentFilter
			if rejected {
				emit(ctx, ch, event.NewCustomEvent(replyID, "truncated_tool_batch_rejected",
					truncated.RejectedCallsPayload(original.Content)))
				if resp.GetTextContent() == "" {
					info := classifyReplyError(fmt.Errorf("agent: incomplete model response: truncated tool batch"))
					return types.ReplyError, madeProgress, &info
				}
			}
			// Save response to context (merges into last assistant msg)
			a.saveToContext(resp.Content, resp.Usage)
			if a.replyRecovery {
				// A pending tool still belongs to this iteration. Persisting the
				// next iteration here could skip it at MaxIters after a crash.
				if len(extractToolCalls(resp.Content)) == 0 {
					recoveryRun(ctx).setIteration(iter + 1)
				}
				if err := a.checkpointBoundary(ctx); err != nil {
					return types.ReplyError, madeProgress, checkpointError(err)
				}
			}

			// Emit streaming events for consumers
			if !a.streamsModel() {
				emitContentEvents(ctx, ch, replyID, resp.Content)
			}

			// Inspect: check for tool calls
			toolCalls := extractToolCalls(resp.Content)
			if len(toolCalls) == 0 {
				// No tool calls — transition to Exit
				hooks.OnStateTransition(curState, protocol.StateExit, iter)
				finishedNormally = true
				*complete = !incomplete && resp.StopReason != model.StopReasonToolCalls
				break reactLoop
			}

			// Tool calls found — transition to Act
			hooks.OnStateTransition(curState, protocol.StateAct, iter)
			curState = protocol.StateAct

			// Execute tool calls (a mixed step with an exclusive tool is
			// answered with error results instead; see WithExclusiveTools)
			toolCalls = a.enforceExclusiveTools(ctx, ch, replyID, toolCalls)
			if a.durableApprovals {
				if stop := a.durableStep(ctx, ch, replyID, toolCalls, hooks, iter); stop {
					return types.ReplyInterrupted, true, nil
				}
			} else if a.toolConcurrencyLimit > 0 {
				a.executeBoundedToolStep(ctx, ch, replyID, toolCalls, actingHandler, hooks, curState, iter, permissionHooks)
			} else {
				a.recordToolCalls(len(toolCalls))
				batches := batchToolCalls(toolCalls, a.toolkit, a.wouldRequireHITL)
				for _, batch := range batches {
					if batch.concurrent && len(batch.calls) > 1 {
						for _, tc := range batch.calls {
							hooks.BeforeToolExec(curState, iter, tc.Name)
						}
						a.executeConcurrentBatch(ctx, ch, replyID, batch.calls, actingHandler)
						for _, tc := range batch.calls {
							hooks.AfterToolExec(curState, iter, tc.Name, nil)
						}
					} else {
						for _, tc := range batch.calls {
							hooks.BeforeToolExec(curState, iter, tc.Name)
							a.executeAndRecord(ctx, ch, replyID, &tc, actingHandler, permissionHooks)
							hooks.AfterToolExec(curState, iter, tc.Name, nil)
						}
					}
				}
			}

			// Checkpoint at the batch boundary (HARNESS_DESIGN F1).
			if run := recoveryRun(ctx); run != nil {
				run.setIteration(iter + 1)
			}
			if err := a.checkpointBoundary(ctx); err != nil {
				return types.ReplyError, madeProgress, checkpointError(err)
			}
			if a.toolConcurrencyLimit > 0 && ctx.Err() != nil {
				return types.ReplyInterrupted, madeProgress, nil
			}
			if a.handedOff.Load() {
				return types.ReplyHandedOff, madeProgress, nil
			}
			// After acting, transition back to Reason
			hooks.OnStateTransition(curState, protocol.StateReason, iter)
			curState = protocol.StateReason
		}

	}

	if !finishedNormally {
		// Upstream #2443: the iteration budget is exhausted. Give the model
		// ONE forced finalization call — tools disabled plus a system
		// reminder — so the reply ends with a text summary instead of
		// silence. The reply still finishes as EXCEED_MAX_ITERS (Python
		// parity); the end is swallowable like any non-interrupted end.
		if a.forcedFinalSummary(ctx, ch, replyID, modelCallHandler, skipForkCapture) {
			madeProgress = true
		}
		emit(ctx, ch, event.NewExceedMaxItersEvent(replyID, a.name))
		return types.ReplyExceedMaxIters, madeProgress, nil
	}
	return types.ReplyCompleted, madeProgress, nil
}

// classifyReplyError maps a model-call failure onto the structured
// reply-error taxonomy (parity with Python's ErrorType).
func classifyReplyError(err error) types.ReplyErrorInfo {
	t := types.ErrorUnknown
	switch {
	case errors.Is(err, agenterrors.ErrModelRateLimited):
		t = types.ErrorRateLimit
	case errors.Is(err, agenterrors.ErrModelTimeout):
		t = types.ErrorConnection
	case errors.Is(err, agenterrors.ErrModelContextLimit):
		t = types.ErrorInvalidRequest
	case model.IsContextLimitExceeded(err):
		// Adapters surface overflow as plain HTTP error strings; give them
		// the same taxonomy slot as the typed sentinel.
		t = types.ErrorInvalidRequest
	}
	var ae *agenterrors.AgentError
	if errors.As(err, &ae) && t == types.ErrorUnknown {
		if ae.Retryable {
			t = types.ErrorUpstream
		}
	}
	return types.ReplyErrorInfo{Type: t, Message: agenterrors.GetAgentMessage(err)}
}

// emitContentEvents emits streaming events for content blocks.
func emitContentEvents(ctx context.Context, ch chan<- event.Event, replyID string, content []message.ContentBlock) {
	for _, b := range content {
		switch blk := b.(type) {
		case message.TextBlock:
			emit(ctx, ch, event.NewTextBlockStartEvent(replyID, blk.ID))
			emit(ctx, ch, event.NewTextBlockDeltaEvent(replyID, blk.ID, blk.Text))
			emit(ctx, ch, event.NewTextBlockEndEvent(replyID, blk.ID))
		case message.ThinkingBlock:
			emit(ctx, ch, event.NewThinkingBlockStartEvent(replyID, blk.ID))
			emit(ctx, ch, event.NewThinkingBlockDeltaEvent(replyID, blk.ID, blk.Thinking))
			emit(ctx, ch, event.NewThinkingBlockEndEvent(replyID, blk.ID))
		case message.DataBlock:
			if src, ok := blk.Source.(message.Base64Source); ok {
				emit(ctx, ch, event.NewDataBlockStartEvent(replyID, blk.ID, src.MediaType))
				emit(ctx, ch, event.NewDataBlockDeltaEvent(replyID, blk.ID, src.Data, src.MediaType))
				emit(ctx, ch, event.NewDataBlockEndEvent(replyID, blk.ID))
			}
		}
	}
}

// buildModelCallHandler returns a ModelCallHandler wrapped with middleware.
func (a *UnifiedAgent) buildModelCallHandler(ch chan<- event.Event, replyID string, skipForkCapture *bool) middleware.ModelCallHandler {
	core := func(ctx context.Context, input *middleware.ModelCallInput) (*model.ChatResponse, error) {
		var opts []model.CallOption
		if len(input.Tools) > 0 {
			opts = append(opts, model.WithTools(input.Tools))
		}
		if input.ToolChoice != nil {
			opts = append(opts, model.WithToolChoice(input.ToolChoice))
		}
		opts = ApplyResponseFormat(opts, a.responseFormat)
		opts = appendThinkingOptions(opts, a.modelCfg.Thinking)
		if a.forkCaptureOn && (skipForkCapture == nil || !*skipForkCapture) {
			a.captureForkRequest(input) // WithForkCapture: record the request about to be sent
		}
		if a.streamsModel() {
			return a.callModelStreaming(ctx, input.Messages, opts, ch, replyID)
		}
		return a.callModel(ctx, input.Messages, opts)
	}
	if len(a.middlewares) == 0 {
		return core
	}
	return middleware.BuildModelCallChain(a.middlewares, core)
}

// buildActingHandler returns an ActingHandler wrapped with middleware.
func (a *UnifiedAgent) buildActingHandler() middleware.ActingHandler {
	core := func(ctx context.Context, input *middleware.ActingInput) (*tool.ToolResponse, error) {
		return a.toolkit.CallToolFromBlock(ctx, &input.ToolCall)
	}
	if len(a.middlewares) == 0 {
		return core
	}
	return middleware.BuildActingChain(a.middlewares, core)
}

// executeToolCallWithPermission checks permissions before executing a tool call.
// It returns the result state, the output text, and any non-text blocks the
// tool produced (see toolOutcome).
func (a *UnifiedAgent) executeToolCallWithPermission(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	tc *message.ToolCallBlock,
	actingHandler middleware.ActingHandler,
	permissionHooks bool,
) toolOutcome {
	wasSubmitted := tc.State == message.ToolCallSubmitted
	if t := a.toolkit.Get(tc.Name); wasSubmitted && (t == nil || !t.IsExternalTool()) {
		return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError,
			fmt.Sprintf("submitted tool %q is no longer an active external tool", tc.Name))
	}
	// Sandbox policy is enforced before permission prompting so a violating
	// call is rejected outright rather than asking the user to approve it.
	if reason := a.sandboxPolicyDenial(tc); reason != "" {
		return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError, reason)
	}
	if a.engine != nil && tc.State != message.ToolCallAllowed {
		t := a.toolkit.Get(tc.Name)
		if t == nil {
			return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError,
				fmt.Sprintf("tool %q not found or not active", tc.Name))
		}

		input, err := tc.ParseInput()
		if err != nil {
			return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError,
				fmt.Sprintf("parse tool input: %v", err))
		}

		decision, permErr := a.checkToolPermission(ctx, t, tc, input,
			permissionHooks && ch != nil && !t.IsExternalTool())
		if permErr != nil {
			return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError,
				fmt.Sprintf("permission check error: %v", permErr))
		}

		switch decision.Behavior {
		case permission.BehaviorDeny:
			return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultDenied,
				decision.Message)

		case permission.BehaviorAsk, permission.BehaviorPassthrough:
			if a.unattended {
				return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultDenied,
					fmt.Sprintf("tool %q requires confirmation; spawned subagents run unattended and cannot ask", tc.Name))
			}
			a.updateToolCallState(tc.ID, message.ToolCallAsking)
			tc.SuggestedRules = rulesToAny(decision.SuggestedRules)
			emit(ctx, ch, event.NewRequireUserConfirmEvent(replyID, []message.ToolCallBlock{*tc}))

			// Block waiting for user confirmation
			confirmed, resultTC := a.waitForConfirmation(ctx, answerIDs{reply: replyID}, tc.ID)
			if !confirmed {
				a.updateToolCallState(tc.ID, message.ToolCallFinished)
				return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultDenied,
					"Permission denied by user")
			}
			a.updateToolCallState(tc.ID, message.ToolCallAllowed)
			*tc = resultTC
		}
	}

	// Check if this is an external tool — pause and wait for external result.
	t := a.toolkit.Get(tc.Name)
	if wasSubmitted && (t == nil || !t.IsExternalTool()) {
		return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError,
			fmt.Sprintf("submitted tool %q is no longer an active external tool", tc.Name))
	}
	if t != nil && t.IsExternalTool() {
		return a.executeExternalTool(ctx, ch, replyID, tc, t, wasSubmitted)
	}

	// Widen the file-tool path jail with every working directory in
	// permission scope: the host-declared session directories plus any the
	// user granted after a jail escape. No-op for tools that never consult
	// the jail.
	if a.engine != nil {
		if dirs := a.engine.GrantedDirectories(); len(dirs) > 0 {
			ctx = tool.WithWorkspaceGrants(ctx, dirs)
		}
	}
	if a.sandboxPolicy != nil {
		ctx = sandbox.WithPolicy(ctx, a.sandboxPolicy)
	}
	return a.executeTool(ctx, ch, replyID, tc, actingHandler)
}

// waitForConfirmation waits for the answer to toolCallID's confirmation
// request. Answers naming a reply outside ids are dropped (see answerIDs).
func (a *UnifiedAgent) waitForConfirmation(ctx context.Context, ids answerIDs, toolCallID string) (bool, message.ToolCallBlock) {
	var input <-chan event.UserConfirmResultEvent = a.confirmCh
	if scoped := confirmation.Input(ctx, a); scoped != nil {
		input = scoped
	}
	for {
		// A canceled reply takes no answer: its core can outlive the close
		// of its stream, and an answer queued by then may be a later reply's.
		if ctx.Err() != nil {
			return false, message.ToolCallBlock{}
		}
		// A batch confirmation consumed by an earlier waiter may already
		// carry our call (HARNESS review M2): check the stash before reading.
		if confirmed, tc, found := a.takeStashedConfirm(ids, toolCallID); found {
			return confirmed, tc
		}
		select {
		case result, ok := <-input:
			if !ok {
				return false, message.ToolCallBlock{}
			}
			if ids.other(result.ReplyID) {
				// An answer to another reply's request, such as a late
				// answer to a canceled reply. Tool-call IDs may repeat
				// across replies, so it must not approve or deny this
				// reply's call; drop it whole, before stashing any entry.
				logrus.WithFields(logrus.Fields{"agent": a.name, "reply_id": result.ReplyID, "current_reply_id": ids.reply}).
					Warn("agent: dropping a confirmation that names another reply")
				continue
			}
			var match *event.ConfirmResult
			for i := range result.ConfirmResults {
				cr := &result.ConfirmResults[i]
				if cr.ToolCall.ID == toolCallID {
					match = cr
					continue
				}
				// Not ours: keep it for the other waiter(s) instead of
				// dropping it on the floor (also stash entries AFTER our
				// match — a batch answer must not lose later results).
				a.stashConfirm(result.ReplyID, cr)
			}
			if match != nil {
				if match.Confirmed {
					// Add user-approved rules to the engine, persisting them
					// through the configured RuleStore when one is set so
					// "always allow" survives the session. Directory-grant
					// rules are intercepted first: they widen the file-tool
					// jail for the session and are neither evaluated as
					// permission rules nor written to the rule store.
					for _, r := range match.Rules {
						if rule, ok := r.(permission.Rule); ok {
							if dir, isGrant := permission.ParseGrantDirRule(rule); isGrant {
								a.engine.AddWorkingDirectory(permission.WorkingDirectory{Path: dir, Source: "granted"})
								continue
							}
							if err := a.engine.AddRulePersistent(rule); err != nil {
								logrus.WithError(err).WithField("agent", a.name).Warn("persist permission rule failed; applying in memory only")
								a.engine.AddRule(rule)
							}
						}
					}
					return true, match.ToolCall
				}
				return false, match.ToolCall
			}
			// Event answered no known call; keep waiting.
		case <-ctx.Done():
			return false, message.ToolCallBlock{}
		}
	}
}

// stashLimit bounds the parked-event stashes: a stream of malformed
// SubmitUserConfirm / SubmitExternalResult events with fabricated IDs must
// not grow a stash unbounded within one reply (HARNESS review L-4).
// Entries over the limit are dropped with a warning; stashes hold batched
// answers for concurrent waiters of ONE reply, so the bound is generous.
const stashLimit = 1024

// stashed is a parked batch entry with the reply ID its event named. Takers
// check it again, so an entry never answers a call of another reply.
type stashed[T any] struct {
	reply string
	value T
}

// stashConfirm parks a confirmation meant for another call so its waiter can
// pick it up (batch ConfirmResults support). reply is the event's ReplyID.
func (a *UnifiedAgent) stashConfirm(reply string, cr *event.ConfirmResult) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.confirmStash == nil {
		a.confirmStash = map[string]stashed[event.ConfirmResult]{}
	}
	if _, exists := a.confirmStash[cr.ToolCall.ID]; !exists && len(a.confirmStash) >= stashLimit {
		logrus.WithField("tool_call_id", cr.ToolCall.ID).Warn("agent: confirmation stash limit reached, dropping entry")
		return
	}
	a.confirmStash[cr.ToolCall.ID] = stashed[event.ConfirmResult]{reply: reply, value: *cr}
}

// takeStashedConfirm retrieves and removes a parked confirmation for
// toolCallID whose reply ID ids accepts. An entry naming another reply stays
// parked; the stash is cleared when the next reply starts.
func (a *UnifiedAgent) takeStashedConfirm(ids answerIDs, toolCallID string) (bool, message.ToolCallBlock, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.confirmStash[toolCallID]
	if !ok || ids.other(entry.reply) {
		return false, message.ToolCallBlock{}, false
	}
	delete(a.confirmStash, toolCallID)
	return entry.value.Confirmed, entry.value.ToolCall, true
}

// clearConfirmStash drops leftover parked confirmations; called at the start
// of every reply so stale events cannot leak across replies.
func (a *UnifiedAgent) clearConfirmStash() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.confirmStash = nil
}

// waitForExternalResult waits for the result of toolCallID's external
// execution. Results naming a reply outside ids are dropped (see answerIDs).
func (a *UnifiedAgent) waitForExternalResult(ctx context.Context, ids answerIDs, toolCallID string) *message.ToolResultBlock {
	if a.externalCh == nil {
		return nil
	}
	for {
		// A canceled reply takes no result (see waitForConfirmation).
		if ctx.Err() != nil {
			return nil
		}
		// A batched result consumed by an earlier waiter may already carry
		// our call (HARNESS review M-1): check the stash before reading.
		if tr, found := a.takeStashedExternalResult(ids, toolCallID); found {
			return &tr
		}
		select {
		case result := <-a.externalCh:
			if ids.other(result.ReplyID) {
				// A result for another reply's call, such as a late answer
				// to a canceled reply: the tool-call ID alone cannot tell
				// the two calls apart, so drop it whole.
				logrus.WithFields(logrus.Fields{"agent": a.name, "reply_id": result.ReplyID, "current_reply_id": ids.reply}).
					Warn("agent: dropping an external result that names another reply")
				continue
			}
			var match *message.ToolResultBlock
			for i := range result.ExecutionResults {
				tr := &result.ExecutionResults[i]
				if tr.ID == toolCallID {
					match = tr
					continue
				}
				// Not ours: keep it for the other waiter(s) instead of
				// dropping it on the floor (same mechanism as the
				// confirmation stash).
				a.stashExternalResult(result.ReplyID, tr)
			}
			if match != nil {
				return match
			}
			// Event answered no known call; keep waiting.
		case <-ctx.Done():
			return nil
		}
	}
}

// answerIDs is the reply ID an answer to one of a reply's calls may name. A
// reply asks again only on ResumeReplyStream, which keeps the checkpoint's
// reply ID, so the request the host saw before a restart names it too.
type answerIDs struct{ reply string }

// other reports whether an answer naming reply got belongs to another reply.
// An answer without a reply ID matches any reply, so hosts that leave it
// empty keep tool-call-ID matching.
func (m answerIDs) other(got string) bool {
	return m.reply != "" && got != "" && got != m.reply
}

// stashExternalResult parks an external result meant for another call so its
// waiter can pick it up (batch ExecutionResults support, HARNESS review M-1).
// reply is the event's ReplyID.
func (a *UnifiedAgent) stashExternalResult(reply string, tr *message.ToolResultBlock) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.externalStash == nil {
		a.externalStash = map[string]stashed[message.ToolResultBlock]{}
	}
	if _, exists := a.externalStash[tr.ID]; !exists && len(a.externalStash) >= stashLimit {
		logrus.WithField("tool_call_id", tr.ID).Warn("agent: external result stash limit reached, dropping entry")
		return
	}
	a.externalStash[tr.ID] = stashed[message.ToolResultBlock]{reply: reply, value: *tr}
}

// takeStashedExternalResult retrieves and removes a parked external result
// for toolCallID whose reply ID ids accepts (see takeStashedConfirm).
func (a *UnifiedAgent) takeStashedExternalResult(ids answerIDs, toolCallID string) (message.ToolResultBlock, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.externalStash[toolCallID]
	if !ok || ids.other(entry.reply) {
		return message.ToolResultBlock{}, false
	}
	delete(a.externalStash, toolCallID)
	return entry.value, true
}

// clearExternalStash drops leftover parked external results; called at the
// start of every reply so stale events cannot leak across replies.
func (a *UnifiedAgent) clearExternalStash() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.externalStash = nil
}

func (a *UnifiedAgent) executeTool(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	tc *message.ToolCallBlock,
	actingHandler middleware.ActingHandler,
) toolOutcome {
	t := a.toolkit.Get(tc.Name)
	// MCP streams updates only. Keep the normal acting handler so schema
	// validation, middleware and the single final response are unchanged.
	source, progress := t.(mcpprogress.Source)
	if st, ok := t.(tool.StreamingTool); ok && !progress {
		var streamed toolOutcome
		core := func(coreCtx context.Context, _ *middleware.ActingInput) (*tool.ToolResponse, error) {
			streamed = a.executeStreamingTool(coreCtx, ch, replyID, tc, st)
			content := []message.ContentBlock{message.TextBlock{Type: "text", Text: streamed.text}}
			content = append(content, streamed.extra...)
			return &tool.ToolResponse{Content: content, State: streamed.state}, nil
		}
		handler := core
		if len(a.middlewares) > 0 {
			handler = middleware.BuildActingChain(a.middlewares, core)
		}
		_, _ = handler(ctx, &middleware.ActingInput{AgentName: a.name, ToolCall: *tc})
		return streamed
	}

	return a.executeSyncTool(ctx, ch, replyID, tc, actingHandler, source)
}

func (a *UnifiedAgent) executeSyncTool(
	ctx context.Context, ch chan<- event.Event, replyID string, tc *message.ToolCallBlock,
	actingHandler middleware.ActingHandler, source mcpprogress.Source,
) toolOutcome {
	actingCtx := ctx
	if source != nil && ch != nil {
		callID := tc.ID
		emitToolResultStart(ctx, ch, replyID, tc)
		listenCtx, stop := context.WithCancel(ctx)
		defer stop()
		actingCtx = source.WithMCPProgress(listenCtx, func(p mcpprogress.Update) {
			emitMCPProgress(listenCtx, ch, replyID, callID, p)
		})
	}
	toolResp, execErr := actingHandler(actingCtx, &middleware.ActingInput{
		AgentName: a.name,
		ToolCall:  *tc,
	})

	var resultState message.ToolResultState
	var outputText string
	switch {
	case execErr != nil:
		if _, ok := execErr.(agenterrors.DeveloperError); ok {
			logrus.WithError(execErr).Error("agent: developer error in tool execution")
		}
		resultState = message.ToolResultError
		outputText = agenterrors.GetAgentMessage(execErr)
	case toolResp != nil:
		resultState = toolResp.State
		for _, b := range toolResp.Content {
			if tb, ok := b.(message.TextBlock); ok {
				outputText += tb.Text
			}
		}
	default:
		resultState = message.ToolResultSuccess
	}

	outputText = a.truncateToolResult(ctx, outputText, tc.ID)
	var toolMeta map[string]any
	var extra []message.ContentBlock
	if toolResp != nil {
		toolMeta = toolResp.Metadata
		// Upstream #2114: keep non-text blocks (images) so multimodal
		// providers can render them. Only on success — an error response
		// carries no payload worth forwarding.
		if resultState == message.ToolResultSuccess {
			extra = nonTextBlocks(toolResp.Content)
		}
	}
	// A workspace-jail escape arrives as an error response carrying escape
	// metadata. Prompt at most once, before finishing the result. MCP may
	// have opened it already, so both refusal and retry must reuse that start.
	if esc, ok := workspaceEscapeFromMeta(toolMeta); ok && resultState == message.ToolResultError &&
		ch != nil && a.engine != nil && ctx.Value(workspaceGrantKey{tc}) == nil {
		ctx = context.WithValue(ctx, workspaceGrantKey{tc}, source != nil)
		return a.handleWorkspaceEscape(ctx, ch, replyID, tc, actingHandler, esc, outputText)
	}
	if source == nil {
		emitToolResultStart(ctx, ch, replyID, tc)
	}
	outcome := finishToolResult(ctx, ch, replyID, tc, resultState, outputText, extra, toolMeta)
	// update_plan surfaces a plan_updated custom event so hosts can render
	// the tracker live; the metadata marker travels with the tool response.
	emitPlanUpdateIfPresent(ctx, ch, replyID, resultState, toolMeta)
	return outcome
}

func emitMCPProgress(ctx context.Context, ch chan<- event.Event, replyID, callID string, p mcpprogress.Update) {
	if ch == nil || ctx.Err() != nil {
		return
	}
	value := map[string]any{"tool_call_id": callID, "progress": p.Progress}
	if p.Total != nil {
		value["total"] = *p.Total
	}
	emit(ctx, ch, event.NewCustomEvent(replyID, mcpprogress.Name, value))
}

// executeStreamingTool runs a StreamingTool and emits incremental events.
func (a *UnifiedAgent) executeStreamingTool(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	tc *message.ToolCallBlock,
	st tool.StreamingTool,
) toolOutcome {
	input, parseErr := tc.ParseInput()
	if parseErr != nil {
		return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError,
			fmt.Sprintf("parse tool input: %v", parseErr))
	}

	streamCh, startErr := st.ExecuteStream(ctx, input)
	if startErr != nil {
		return a.emitToolResult(ctx, ch, replyID, tc, message.ToolResultError,
			fmt.Sprintf("start streaming tool: %v", startErr))
	}

	emitToolResultStart(ctx, ch, replyID, tc)

	var finalState message.ToolResultState
	var finalText string
	var finalExtra []message.ContentBlock
	var finalMeta map[string]any

	for chunk := range streamCh {
		// A decorator may expose only the underlying StreamingTool.
		meta, p, ok := mcpprogress.Split(chunk.Metadata)
		if ok && !chunk.IsFinal {
			emitMCPProgress(ctx, ch, replyID, tc.ID, p)
		}
		// Last non-nil metadata wins, including payloads sent before the final
		// chunk. This matches tool.CollectStream.
		if meta != nil {
			finalMeta = meta
		}
		if chunk.IsFinal {
			finalState = chunk.State
			for _, b := range chunk.Content {
				if tb, ok := b.(message.TextBlock); ok {
					finalText += tb.Text
				}
			}
			finalExtra = nonTextBlocks(chunk.Content)
		} else {
			for _, b := range chunk.Content {
				if tb, ok := b.(message.TextBlock); ok {
					emit(ctx, ch, event.NewToolResultTextDeltaEvent(replyID, tc.ID, tb.Text))
				}
			}
		}
	}

	if finalState == "" {
		finalState = message.ToolResultSuccess
	}

	finalText = a.truncateToolResult(ctx, finalText, tc.ID)
	emitToolResultData(ctx, ch, replyID, tc.ID, finalExtra)
	end := event.NewToolResultEndEvent(replyID, tc.ID, finalState)
	if len(finalMeta) > 0 {
		end.Metadata = finalMeta
	}
	emit(ctx, ch, end)
	return toolOutcome{state: finalState, text: finalText, extra: finalExtra, metadata: finalMeta}
}

func (a *UnifiedAgent) truncateToolResult(ctx context.Context, outputText, toolCallID string) string {
	if a.contextCfg != nil && a.contextCfg.ToolResultLimit > 0 {
		limit := a.contextCfg.ToolResultLimit
		truncated, wasTruncated := TruncateToolResult(outputText, limit)
		if wasTruncated && a.offloader != nil {
			path, offErr := a.offloader.OffloadContent(ctx, outputText,
				fmt.Sprintf("tool_result_%s.txt", toolCallID))
			if offErr == nil {
				truncated = fitToolText(outputText, uint64(limit)*4, path)
			}
		}
		return truncated
	}
	return outputText
}

func emitToolResultStart(ctx context.Context, ch chan<- event.Event, replyID string, tc *message.ToolCallBlock) {
	if started, _ := ctx.Value(workspaceGrantKey{tc}).(bool); !started {
		emit(ctx, ch, event.NewToolResultStartEvent(replyID, tc.ID, tc.Name))
	}
}

func (a *UnifiedAgent) emitToolResult(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	tc *message.ToolCallBlock,
	state message.ToolResultState,
	text string,
	metadata ...map[string]any,
) toolOutcome {
	return a.emitToolResultWithExtra(ctx, ch, replyID, tc, state, text, nil, metadata...)
}

// emitToolResultWithExtra is emitToolResult plus the non-text blocks a tool
// produced (upstream #2114 images). They are emitted as tool_result_data_delta
// events between the text delta and tool_result_end so consumers that rebuild
// a message purely from the event stream — channel gateways, the console
// renderer, replay tapes — see the same image the model does.
// message.ApplyEvent already merges them via appendResultData.
func (a *UnifiedAgent) emitToolResultWithExtra(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	tc *message.ToolCallBlock,
	state message.ToolResultState,
	text string,
	extra []message.ContentBlock,
	metadata ...map[string]any,
) toolOutcome {
	emitToolResultStart(ctx, ch, replyID, tc)
	return finishToolResult(ctx, ch, replyID, tc, state, text, extra, metadata...)
}

// finishToolResult completes a result whose start has already been emitted.
func finishToolResult(
	ctx context.Context, ch chan<- event.Event, replyID string, tc *message.ToolCallBlock,
	state message.ToolResultState, text string, extra []message.ContentBlock, metadata ...map[string]any,
) toolOutcome {
	if text != "" {
		emit(ctx, ch, event.NewToolResultTextDeltaEvent(replyID, tc.ID, text))
	}
	emitToolResultData(ctx, ch, replyID, tc.ID, extra)
	end := event.NewToolResultEndEvent(replyID, tc.ID, state)
	var md map[string]any
	if len(metadata) > 0 && len(metadata[0]) > 0 {
		md = metadata[0]
		end.Metadata = md // e.g. Edit/Write "diff" (M6b)
	}
	emit(ctx, ch, end)
	return toolOutcome{state: state, text: text, extra: extra, metadata: md}
}

// maxEventInlineDataBytes caps the base64 payload carried by a single
// tool_result_data_delta event.
//
// The model does not need this event: it reads the image from
// ToolResultBlock.Output. The event exists for consumers that rebuild a message
// from the stream, and those (channel gateways, the console renderer) cannot
// render a few hundred KB of base64 anyway. What they can do is store it:
// middleware.NewRunJSONL serializes every event verbatim, and the flight
// recorder's tail is capped by COUNT (tailCap) with no byte accounting, so an
// uncapped image event turns a reply with a handful of screenshots into
// megabytes of run log and a multi-megabyte crash dump. Above the cap the
// event is dropped with a debug log and the block stays on Output.
const maxEventInlineDataBytes = 64 * 1024

// emitToolResultData turns non-text tool output into tool_result_data_delta
// events. An event that would violate the source invariant (exactly one of
// data/url, upstream #2370), or whose payload exceeds maxEventInlineDataBytes,
// is skipped rather than emitted: the block is still carried on
// ToolResultBlock.Output, so nothing is lost for the model.
func emitToolResultData(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	toolCallID string,
	extra []message.ContentBlock,
) {
	for _, b := range extra {
		db, ok := b.(message.DataBlock)
		if !ok {
			continue
		}
		var data, url string
		switch src := db.Source.(type) {
		case message.Base64Source:
			data = src.Data
		case message.URLSource:
			url = src.URL
		default:
			continue
		}
		if len(data) > maxEventInlineDataBytes {
			logrus.WithFields(logrus.Fields{
				"tool_call_id": toolCallID,
				"media_type":   db.GetMediaType(),
				"bytes":        len(data),
				"cap":          maxEventInlineDataBytes,
			}).Debug("tool result data too large for the event stream; it stays on the tool result output")
			continue
		}
		evt := event.NewToolResultDataDeltaEvent(replyID, toolCallID, db.ID, db.GetMediaType(), data, url)
		if err := evt.Validate(); err != nil {
			logrus.WithError(err).WithField("tool_call_id", toolCallID).
				Debug("skipping invalid tool result data delta")
			continue
		}
		emit(ctx, ch, evt)
	}
}

func rulesToAny(rules []permission.Rule) []any {
	if len(rules) == 0 {
		return nil
	}
	out := make([]any, len(rules))
	for i, r := range rules {
		out[i] = r
	}
	return out
}

func (a *UnifiedAgent) prepareModelInput(ctx context.Context) []*message.Msg {
	a.mu.Lock()
	defer a.mu.Unlock()

	// Apply OnSystemPrompt pipeline through middleware
	prompt := a.systemPrompt
	if len(a.middlewares) > 0 {
		prompt = middleware.ApplySystemPromptPipeline(ctx, a.middlewares, a.name, prompt)
	}
	return a.modelInputLocked(prompt)
}

// modelInputLocked builds the model input around prompt, the system prompt
// after the OnSystemPrompt pipeline (ThreadView passes the raw prompt and
// runs no middleware). Caller holds a.mu. The returned slice shares the live
// Context message pointers.
func (a *UnifiedAgent) modelInputLocked(prompt string) []*message.Msg {
	// Inject runtime state awareness if enabled
	if a.stateAwareness {
		prompt = InjectStateAwareness(prompt, a.state)
	}

	// Append skill instructions if skills are configured
	if len(a.skills) > 0 {
		instructions := skill.FormatSkillInstructions(a.skills)
		if instructions != "" {
			prompt = prompt + "\n\n" + instructions
		}
	}

	sysMsg := message.SystemMsg(a.name, prompt)
	msgs := make([]*message.Msg, 0, len(a.state.Context))
	msgs = append(msgs, sysMsg)

	if a.state.Summary != "" {
		msgs = append(msgs, message.UserMsg(a.name, "[Previous context summary]: "+a.state.Summary))
	}
	// The peer summary follows the agent's own summary; nothing is added
	// while none is held.
	msgs = append(msgs, threadPromptMsgs(a.name, a.state.PeerSummary)...)
	// Retained facts follow the summaries: they survive compaction outside
	// Context, so re-inject them on every call (see WithWorkingMemory).
	if len(a.state.WorkingFacts) > 0 {
		msgs = append(msgs, workingFactsMsg(a.name, a.state.WorkingFacts))
	}
	// The plan lives outside Context precisely so it survives compression;
	// re-inject it on every call or the model loses its tracker after one.
	return a.withPlan(msgs, a.state.Context)
}

func (a *UnifiedAgent) callModel(ctx context.Context, msgs []*message.Msg, opts []model.CallOption) (*model.ChatResponse, error) {
	retries := a.modelCfg.MaxRetries
	if retries <= 0 {
		retries = defaultModelAttempts
	}
	delay := a.modelCfg.RetryDelay
	if delay <= 0 {
		delay = time.Second
	}

	var lastErr error
	for i := 0; i < retries; i++ {
		if i > 0 {
			timer := time.NewTimer(retryBackoff(delay, i))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := a.model.Chat(ctx, msgs, opts...)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		var policy *model.ContentPolicyError
		if err == nil && resp != nil && errors.As(resp.Error, &policy) {
			err = resp.Error
		}
		if errors.As(err, &policy) {
			if resp != nil {
				a.recordModelCallUsage(resp.Usage)
			}
			if !policy.AllowFailover() {
				return resp, err
			}
			lastErr = err
			if !policy.RetrySamePayload() {
				break
			}
			continue
		}
		if err == nil {
			return resp, nil
		}
		// Permanent errors (4xx other than 429) are not worth retrying on
		// the same model; stop retrying and let the fallback try. A
		// context-window rejection also stops retries: the fallback may
		// have a larger window, and the reply loop compacts otherwise.
		if model.IsContextLimitExceeded(err) || !model.IsRetryableError(err) {
			lastErr = err
			break
		}
		lastErr = err
	}

	if a.modelCfg.FallbackModel != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := a.modelCfg.FallbackModel.Chat(ctx, msgs, opts...)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		var policy *model.ContentPolicyError
		if err == nil && resp != nil && errors.As(resp.Error, &policy) {
			err = resp.Error
		}
		if errors.As(err, &policy) {
			if resp != nil {
				a.recordModelCallUsage(resp.Usage)
			}
			return resp, err
		}
		if err == nil {
			return resp, nil
		}
		lastErr = err
	}

	return nil, lastErr
}

func extractToolCalls(content []message.ContentBlock) []message.ToolCallBlock {
	var calls []message.ToolCallBlock
	for _, b := range content {
		if tc, ok := b.(message.ToolCallBlock); ok {
			calls = append(calls, tc)
		}
	}
	return calls
}

func emit(ctx context.Context, ch chan<- event.Event, evt event.Event) {
	if ch == nil {
		return
	}
	select {
	case ch <- evt:
	case <-ctx.Done():
	}
}

// --- Concurrent tool execution ---

type toolBatch struct {
	calls      []message.ToolCallBlock
	concurrent bool
}

// toolResult is one finished call in a concurrent batch. metadata is the tool
// response metadata forwarded to both the end event and the persisted block.
type toolResult struct {
	index    int
	state    message.ToolResultState
	text     string
	extra    []message.ContentBlock
	metadata map[string]any
}

// toolOutcome is the result of executing one tool call.
//
// text is the tool-result string the model sees. extra carries the non-text
// blocks the tool produced (images from Read, upstream #2114). Keeping them
// separate matters: the rest of the pipeline is string-based, and dropping
// non-text blocks turned an image read into an EMPTY tool result, which the
// model reads as "the file is empty".
type toolOutcome struct {
	state    message.ToolResultState
	text     string
	extra    []message.ContentBlock
	metadata map[string]any
	// externalOutput preserves the submitted block sequence without flattening it.
	externalOutput any
}

// nonTextBlocks returns the blocks of a tool response that are not text,
// preserving order. It returns nil for text-only responses so the common path
// keeps storing a plain string in ToolResultBlock.Output.
func nonTextBlocks(content []message.ContentBlock) []message.ContentBlock {
	var out []message.ContentBlock
	for _, b := range content {
		if _, isText := b.(message.TextBlock); isText {
			continue
		}
		out = append(out, b)
	}
	return out
}

// toolResultOutput builds ToolResultBlock.Output: a plain string when the tool
// produced only text (backwards compatible with every consumer), or a block
// list when there is something non-text to preserve. The text is repeated as a
// leading TextBlock so GetOutputText and text-only formatters still work.
func toolResultOutput(text string, extra []message.ContentBlock) any {
	if len(extra) == 0 {
		return text
	}
	blocks := make([]message.ContentBlock, 0, len(extra)+1)
	if text != "" {
		blocks = append(blocks, message.TextBlock{Type: "text", Text: text})
	}
	blocks = append(blocks, extra...)
	return blocks
}

// wouldRequireHITL reports whether executing tc would block for human-in-the-loop
// confirmation or external execution — in which case it must not run in a
// concurrent batch (see batchToolCalls). This preflight is engine-only and must
// not invoke permission middleware: it may run more than once, and concurrent
// dispatch batches are outside the hook integration's initial scope.
func (a *UnifiedAgent) wouldRequireHITL(tc *message.ToolCallBlock) bool {
	t := a.toolkit.Get(tc.Name)
	if t == nil {
		return false
	}
	if t.IsExternalTool() {
		return true
	}
	if a.engine == nil || tc.State == message.ToolCallAllowed {
		return false
	}
	input, err := tc.ParseInput()
	if err != nil {
		return true // will be handled (error/ask) on the sequential path
	}
	decision, err := a.engine.CheckPermission(t, input)
	if err != nil {
		return true
	}
	// Ask/Passthrough both block waiting for a user confirmation.
	// An unattended agent denies them immediately, so they do not block.
	return (decision.Behavior == permission.BehaviorAsk || decision.Behavior == permission.BehaviorPassthrough) && !a.unattended
}

// batchToolCalls groups consecutive concurrency-safe tool calls into concurrent
// batches. Non-concurrent-safe calls form single-item sequential batches. A tool
// that would block on human-in-the-loop confirmation (or external execution) is
// also kept sequential: concurrent goroutines cannot each wait on the agent's
// single confirm/external channel without losing or crossing confirmations, so
// such tools must run one at a time on the (correct) sequential path.
func batchToolCalls(calls []message.ToolCallBlock, tk *tool.Toolkit, blocksHITL func(*message.ToolCallBlock) bool) []toolBatch {
	if len(calls) <= 1 {
		return []toolBatch{{calls: calls, concurrent: false}}
	}

	var batches []toolBatch
	var curBatch []message.ToolCallBlock
	curConcurrent := false

	for i, tc := range calls {
		safe := true
		if t := tk.Get(tc.Name); t != nil {
			safe = t.IsConcurrencySafe()
		}
		if safe && blocksHITL != nil && blocksHITL(&calls[i]) {
			safe = false // needs HITL/external → force sequential
		}

		if i == 0 {
			curConcurrent = safe
			curBatch = []message.ToolCallBlock{tc}
			continue
		}

		if safe == curConcurrent && safe {
			curBatch = append(curBatch, tc)
		} else {
			batches = append(batches, toolBatch{calls: curBatch, concurrent: curConcurrent})
			curBatch = []message.ToolCallBlock{tc}
			curConcurrent = safe
		}
	}
	if len(curBatch) > 0 {
		batches = append(batches, toolBatch{calls: curBatch, concurrent: curConcurrent})
	}
	return batches
}

// executeAndRecord runs a single tool call, emits events, and merges the result into context.
func (a *UnifiedAgent) executeAndRecord(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	tc *message.ToolCallBlock,
	actingHandler middleware.ActingHandler,
	permissionHooks bool,
) {
	start := event.NewToolCallStartEvent(replyID, tc.ID, tc.Name)
	start.ToolCallInput = tc.Input
	emit(ctx, ch, start)
	emit(ctx, ch, event.NewToolCallEndEvent(replyID, tc.ID))

	outcome := a.executeToolCallWithPermission(ctx, ch, replyID, tc, actingHandler, permissionHooks)

	resultBlock := message.ToolResultBlock{
		Type:     "tool_result",
		ID:       tc.ID,
		Name:     tc.Name,
		Output:   toolResultOutput(outcome.text, outcome.extra),
		State:    outcome.state,
		Metadata: outcome.metadata,
	}
	if outcome.externalOutput != nil {
		resultBlock.Output = outcome.externalOutput
	}
	a.saveToContext([]message.ContentBlock{resultBlock}, nil)
	a.updateToolCallState(tc.ID, message.ToolCallFinished)
}

// executeConcurrentBatch runs all tool calls in the batch concurrently, then
// emits events and appends results in the original call order.
func (a *UnifiedAgent) executeConcurrentBatch(
	ctx context.Context,
	ch chan<- event.Event,
	replyID string,
	calls []message.ToolCallBlock,
	actingHandler middleware.ActingHandler,
) {
	results := make([]toolResult, len(calls))
	var wg sync.WaitGroup
	wg.Add(len(calls))

	for i, tc := range calls {
		go func(idx int, tc *message.ToolCallBlock) {
			defer wg.Done()
			outcome := a.executeToolCallWithPermission(ctx, nil, replyID, tc, actingHandler, false)
			results[idx] = toolResult{index: idx, state: outcome.state, text: outcome.text, extra: outcome.extra, metadata: outcome.metadata}
		}(i, &tc)
	}
	wg.Wait()

	a.recordConcurrentResults(ctx, ch, replyID, calls, results)
}

func (a *UnifiedAgent) recordConcurrentResults(ctx context.Context, ch chan<- event.Event, replyID string, calls []message.ToolCallBlock, results []toolResult) {
	// Emit events and merge results into context in original order
	for i, tc := range calls {
		start := event.NewToolCallStartEvent(replyID, tc.ID, tc.Name)
		start.ToolCallInput = tc.Input
		emit(ctx, ch, start)
		emit(ctx, ch, event.NewToolCallEndEvent(replyID, tc.ID))

		r := results[i]
		emit(ctx, ch, event.NewToolResultStartEvent(replyID, tc.ID, tc.Name))
		if r.text != "" {
			emit(ctx, ch, event.NewToolResultTextDeltaEvent(replyID, tc.ID, r.text))
		}
		emitToolResultData(ctx, ch, replyID, tc.ID, r.extra)
		end := event.NewToolResultEndEvent(replyID, tc.ID, r.state)
		if len(r.metadata) > 0 {
			end.Metadata = r.metadata
		}
		emit(ctx, ch, end)

		resultBlock := message.ToolResultBlock{
			Type:     "tool_result",
			ID:       tc.ID,
			Name:     tc.Name,
			Output:   toolResultOutput(r.text, r.extra),
			State:    r.state,
			Metadata: r.metadata,
		}
		a.saveToContext([]message.ContentBlock{resultBlock}, nil)
		a.updateToolCallState(tc.ID, message.ToolCallFinished)
	}
}

// filterAudioBlocks removes audio DataBlocks from content to prevent
// audio data from bloating persisted context.
func filterAudioBlocks(content []message.ContentBlock) []message.ContentBlock {
	filtered := make([]message.ContentBlock, 0, len(content))
	for _, b := range content {
		if db, ok := b.(message.DataBlock); ok {
			mt := message.NormalizeMediaType(db.GetMediaType())
			if strings.HasPrefix(mt, "audio/") {
				continue
			}
		}
		filtered = append(filtered, b)
	}
	return filtered
}

// forcedFinalSummary runs the single tools-disabled finalization model call
// after the react budget is exhausted (upstream #2443). Events mirror a
// regular loop iteration so consumers and accounting see the call. It
// reports whether a final response was produced.
func (a *UnifiedAgent) forcedFinalSummary(ctx context.Context, ch chan<- event.Event, replyID string, modelCallHandler middleware.ModelCallHandler, skipForkCapture *bool) bool {
	hint := fmt.Sprintf(
		"<system-reminder>You have reached the maximum of %d reasoning-acting iterations. Summarize the work and findings so far and return the final answer as text. Do not call any tools.</system-reminder>",
		a.reactCfg.MaxIters)
	msgs := a.prepareModelInput(ctx)
	msgs = append(msgs, message.NewMsg("system", message.RoleUser, []message.ContentBlock{
		message.HintBlock{
			Type:   "hint",
			Source: `{"label": "System", "sublabel": "Max Iterations Reached"}`,
			Hint:   hint,
		},
	}))

	// Keep the active toolkit schemas alongside ToolChoice "none" so providers
	// that key prompt prefix caches on the tool list can reuse the loop's
	// cached prefix. Skip captureForkRequest via the reply-local flag (immune
	// to middleware replacing ctx) so a subsequent ForkSnapshot/ForkSummary
	// does not inherit ToolChoice "none" or the ephemeral max-iterations hint.
	var tools []model.ToolSchema
	if a.toolkit != nil {
		tools = a.toolkit.GetToolSchemas()
	}
	if skipForkCapture != nil {
		*skipForkCapture = true
		defer func() { *skipForkCapture = false }()
	}

	emit(ctx, ch, event.NewModelCallStartEvent(replyID, ""))
	resp, err := modelCallHandler(ctx, &middleware.ModelCallInput{
		AgentName:  a.name,
		Messages:   msgs,
		Tools:      tools,
		ToolChoice: &model.ToolChoice{Mode: "none"},
	})
	if err == nil && resp == nil {
		err = fmt.Errorf("agent: model returned no response")
	}
	if err != nil {
		emitModelCallEnd(ctx, ch, replyID, resp)
		logrus.WithError(err).WithField("agent", a.name).
			Warn("forced finalization call failed")
		return false
	}

	var inputTok, outputTok, cacheCreate, cacheRead int
	if resp.Usage != nil {
		inputTok = resp.Usage.InputTokens
		outputTok = resp.Usage.OutputTokens
		cacheCreate = resp.Usage.CacheCreationInputTokens
		cacheRead = resp.Usage.CacheInputTokens
	}
	a.recordModelCallUsage(resp.Usage)
	emit(ctx, ch, event.NewModelCallEndEventWithCache(replyID, inputTok, outputTok, cacheCreate, cacheRead))

	// tool_choice "none" is a request, not a guarantee: local and
	// proxy-backed providers (Ollama, vLLM, assorted OpenAI-compatible
	// gateways) routinely ignore it and return tool calls anyway. Those
	// calls will never be executed — this reply ends with
	// ReplyExceedMaxIters — but if they were stored, the next Reply would
	// find pending calls on the last assistant message and run them as
	// ghost tool calls (or park waiting for confirmation). Drop them.
	content := resp.Content
	if dropped := countToolCallBlocks(content); dropped > 0 {
		logrus.WithFields(logrus.Fields{
			"agent": a.name,
			"calls": dropped,
		}).Warn("forced finalization returned tool calls despite tool_choice=none; dropping them")
		content = withoutToolCallBlocks(content)
	}

	a.saveToContext(content, resp.Usage)
	if !a.streamsModel() {
		emitContentEvents(ctx, ch, replyID, content)
	}
	return true
}

// countToolCallBlocks reports how many tool calls a content slice carries.
func countToolCallBlocks(content []message.ContentBlock) int {
	n := 0
	for _, b := range content {
		if _, ok := b.(message.ToolCallBlock); ok {
			n++
		}
	}
	return n
}

// withoutToolCallBlocks strips tool calls, keeping text and thinking so the
// finalization reply still contributes its summary.
func withoutToolCallBlocks(content []message.ContentBlock) []message.ContentBlock {
	out := make([]message.ContentBlock, 0, len(content))
	for _, b := range content {
		if _, ok := b.(message.ToolCallBlock); ok {
			continue
		}
		out = append(out, b)
	}
	return out
}
