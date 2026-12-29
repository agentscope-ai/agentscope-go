package agent

import (
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// WithSandboxPolicy opts the agent into sandbox policy enforcement on the
// default reply path (Reply / ReplyStream / ResumeReplyStream) and on the
// runtime loop bridge. When set, every tool call is checked against the policy
// before execution using the resolved tool instance (tool.CheckSandboxPolicy),
// and a violating call is rejected with an error result instead of running;
// the policy is also injected into the tool execution context so tools can
// read it (sandbox.GetPolicy).
//
// The check is fail-closed: tools that declare no capabilities (see
// tool.SandboxCapabilityDeclarer), including host external/MCP tools, are
// denied under AllowExec=false or NetDisabled. Process.AllowExec=false is the
// zero value; set it to true to permit exec-capable and undeclared tools.
// Network.Mode's zero value (sandbox.NetUnspecified) requests no network
// restriction.
//
// The option is additive and inert when nil: agents without a policy behave
// exactly as before. Passing nil clears a previously configured policy.
//
// This is call-level enforcement. It does not by itself confine the process at
// the kernel level. The sandbox.Sandbox light backends (seatbelt on macOS,
// landlock on Linux) confine commands executed THROUGH Sandbox.Execute;
// built-in tool execution is not yet routed through a backend automatically
// (follow-up wiring). Hosts needing kernel confinement today can run the agent
// process itself inside a container or seatbelt wrapper, or execute commands
// via a backend they wire themselves. NetworkPolicy.AllowedHosts host-level
// egress allow-listing is not provided by this path (see the sandbox package
// documentation).
func WithSandboxPolicy(policy *sandbox.Policy) AgentOption {
	return func(a *UnifiedAgent) {
		a.sandboxPolicy = policy
	}
}

// sandboxPolicyDenial returns the policy denial reason for the call, or "" when
// the call is acceptable (or no policy is configured). A malformed input is not
// reported here; the normal execution path surfaces the parse error. The check
// uses the resolved tool instance so call-name aliases and casing cannot dodge
// it; an unregistered tool is denied fail-closed under a restrictive policy.
func (a *UnifiedAgent) sandboxPolicyDenial(tc *message.ToolCallBlock) string {
	if a.sandboxPolicy == nil {
		return ""
	}
	input, err := tc.ParseInput()
	if err != nil {
		return ""
	}
	var t tool.Tool
	if a.toolkit != nil {
		t = a.toolkit.Get(tc.Name)
	}
	return tool.CheckSandboxPolicy(a.sandboxPolicy, t, input)
}
