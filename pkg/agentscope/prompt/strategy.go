package prompt

import (
	"fmt"
	"sort"
	"strings"
)

// AgentRole distinguishes the execution context a system prompt is composed
// for: the primary user-facing agent, a delegated subagent, or a single
// workflow step.
type AgentRole string

const (
	RoleMain     AgentRole = "main"
	RoleSubagent AgentRole = "subagent"
	RoleWorkflow AgentRole = "workflow"
)

// Section names and priorities used by ComposeFor.
const (
	SectionRole              = "agent_role"
	SectionModelGuidance     = "model_guidance"
	SectionToolErrorRecovery = "tool_error_recovery"

	PriorityRole              = 1
	PriorityToolErrorRecovery = 80
	PriorityModelGuidance     = 90
)

// ToolError describes one recent tool failure for recovery-hint injection.
type ToolError struct {
	ToolName string
	Error    string
	Attempt  int // 1-based attempt count; 0 omits the attempt annotation
}

// ComposeOptions selects the per-model prompt strategy, the agent role, and
// optional tool-error recovery hints for ComposeFor.
type ComposeOptions struct {
	Model      string      // model identifier, e.g. "claude-sonnet-4-5" or "qwen3.7-max"
	Role       AgentRole   // empty defaults to RoleMain
	ToolErrors []ToolError // recent failures; non-empty injects a recovery section
}

// SectionStyle controls how ComposeFor renders each section.
type SectionStyle int

const (
	// StyleMarkdown joins section content verbatim (markdown headings).
	StyleMarkdown SectionStyle = iota
	// StyleXMLTags wraps each section in <section name="..."> tags, which
	// Anthropic models follow more reliably.
	StyleXMLTags
)

// ModelStrategy is the per-model prompt strategy resolved from a model name.
type ModelStrategy struct {
	Family   string       // "anthropic", "openai", "gemini", "dashscope", "deepseek" or "generic"
	Style    SectionStyle // section rendering style
	Guidance string       // family-specific prompting guidance appended last
}

// StrategyForModel resolves a prompt strategy from a model identifier by
// prefix matching. An optional "provider/" prefix is ignored. Unknown models
// get the generic strategy.
func StrategyForModel(model string) ModelStrategy {
	name := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	switch {
	case strings.HasPrefix(name, "claude"), strings.Contains(name, "anthropic"):
		return ModelStrategy{
			Family: "anthropic",
			Style:  StyleXMLTags,
			Guidance: "Sections are delimited by XML tags; reference them by their name attribute. " +
				"Keep instructions literal and explicit, and prefer positive directions over prohibitions. " +
				"Think through uncertain tool arguments before emitting the call.",
		}
	case strings.HasPrefix(name, "gpt-"), strings.HasPrefix(name, "chatgpt"),
		strings.HasPrefix(name, "o1"), strings.HasPrefix(name, "o3"), strings.HasPrefix(name, "o4"):
		return ModelStrategy{
			Family: "openai",
			Style:  StyleMarkdown,
			Guidance: "Follow the markdown section headings as a hierarchy of instructions. " +
				"State output format contracts explicitly and emit tool arguments as complete, valid JSON.",
		}
	case strings.HasPrefix(name, "gemini"):
		return ModelStrategy{
			Family: "gemini",
			Style:  StyleMarkdown,
			Guidance: "Keep instructions concise and direct; the most important constraints come first. " +
				"Use short numbered steps for multi-part tasks.",
		}
	case strings.HasPrefix(name, "qwen"), strings.HasPrefix(name, "qwq"), strings.HasPrefix(name, "qvq"),
		strings.Contains(name, "dashscope"):
		return ModelStrategy{
			Family: "dashscope",
			Style:  StyleMarkdown,
			Guidance: "State the task goal explicitly before the constraints. " +
				"Chinese or English instructions are both supported; keep tool arguments as strict JSON.",
		}
	case strings.HasPrefix(name, "deepseek"):
		return ModelStrategy{
			Family: "deepseek",
			Style:  StyleMarkdown,
			Guidance: "Give precise step-by-step instructions and state the completion criteria explicitly. " +
				"Reason about tool results before deciding the next call.",
		}
	default:
		return ModelStrategy{
			Family:   "generic",
			Style:    StyleMarkdown,
			Guidance: "Follow the sections in order; ask for clarification only when blocked.",
		}
	}
}

// ComposeFor assembles a system prompt tailored to a model and agent role.
// It never mutates the composer. Compared with Compose it:
//   - prepends a role section (main, subagent or workflow);
//   - drops sections that are noise for the role (subagents drop git status;
//     workflow steps drop git status and environment);
//   - renders sections in the model family's style (XML tags for Anthropic,
//     markdown otherwise) and appends family-specific guidance;
//   - injects a tool-error recovery section when opts.ToolErrors is non-empty.
func (c *PromptComposer) ComposeFor(opts ComposeOptions) string {
	role := opts.Role
	if role == "" {
		role = RoleMain
	}
	strategy := StrategyForModel(opts.Model)

	sections := c.Sections()
	out := make([]PromptSection, 0, len(sections)+3)
	appendSection := func(section PromptSection) {
		if strings.TrimSpace(section.Content) == "" {
			return
		}
		if strategy.Style == StyleXMLTags {
			section.Content = fmt.Sprintf("<section name=%q>\n%s\n</section>", section.Name, section.Content)
		}
		out = append(out, section)
	}

	appendSection(roleSection(role))
	for _, section := range sections {
		if roleDropsSection(role, section.Name) {
			continue
		}
		appendSection(section)
	}
	if len(opts.ToolErrors) > 0 {
		appendSection(toolErrorRecoverySection(opts.ToolErrors))
	}
	if strategy.Guidance != "" {
		appendSection(PromptSection{
			Name:     SectionModelGuidance,
			Priority: PriorityModelGuidance,
			Content:  "# Model guidance (" + strategy.Family + ")\n\n" + strategy.Guidance,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].Name < out[j].Name
	})
	parts := make([]string, 0, len(out))
	for _, section := range out {
		parts = append(parts, section.Content)
	}
	return strings.Join(parts, "\n\n")
}

func roleDropsSection(role AgentRole, name string) bool {
	switch role {
	case RoleSubagent:
		return name == SectionGitStatus
	case RoleWorkflow:
		return name == SectionGitStatus || name == SectionEnvironment
	default:
		return false
	}
}

func roleSection(role AgentRole) PromptSection {
	var content string
	switch role {
	case RoleSubagent:
		content = "# Agent role\n\nYou are a subagent delegated a single task by a parent agent. " +
			"Complete only the delegated task; do not ask the user questions. " +
			"Return a concise result to the parent and ignore repository state unrelated to the task."
	case RoleWorkflow:
		content = "# Agent role\n\nYou are executing one step of a workflow. " +
			"Produce exactly the outputs this step requires; do not start unrelated work or converse with the user."
	default:
		content = "# Agent role\n\nYou are the primary agent interacting with the user. " +
			"Own the full conversation: plan, delegate when useful, and synthesize results. " +
			"Use the environment and project context in the sections below."
	}
	return PromptSection{Name: SectionRole, Priority: PriorityRole, Content: content}
}

func toolErrorRecoverySection(failures []ToolError) PromptSection {
	var b strings.Builder
	b.WriteString("# Tool error recovery\n\nRecent tool failures:\n")
	for _, failure := range failures {
		if failure.Attempt > 0 {
			fmt.Fprintf(&b, "- %s (attempt %d): %s\n", failure.ToolName, failure.Attempt, failure.Error)
		} else {
			fmt.Fprintf(&b, "- %s: %s\n", failure.ToolName, failure.Error)
		}
	}
	b.WriteString("\nRecovery strategy:\n")
	b.WriteString("1. Read the error text before retrying; decide whether the cause is bad input, permissions, or a transient failure.\n")
	b.WriteString("2. Fix the arguments or choose an alternative tool; never repeat an identical failing call.\n")
	b.WriteString("3. For transient failures, retry at most once after re-checking state.\n")
	b.WriteString("4. If the failure blocks the task, report the blocker with the exact error instead of looping.")
	return PromptSection{
		Name:     SectionToolErrorRecovery,
		Priority: PriorityToolErrorRecovery,
		Content:  b.String(),
	}
}
