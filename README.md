<p align="center">
  <img src="https://img.alicdn.com/imgextra/i1/O1CN01nTg6w21NqT5qFKH1u_!!6000000001621-55-tps-550-550.svg" alt="AgentScope" width="120" />
</p>

# AgentScope Go

[![CI](https://github.com/agentscope-ai/agentscope-go/actions/workflows/ci.yml/badge.svg)](https://github.com/agentscope-ai/agentscope-go/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.26.12%2B-00ADD8?logo=go)](go.mod)
[![License](https://img.shields.io/badge/License-Apache--2.0-blue)](LICENSE)

[Español](README.es-ES.md) · [Quick start](#quick-start) · [Examples](#examples) · [Documentation](#documentation) · [Contributing](#contributing)

AgentScope Go is a Go library for building LLM applications with agents, tools
and multi-agent workflows. It implements the core concepts of
[AgentScope](https://github.com/agentscope-ai/agentscope) through Go interfaces,
contexts and channels, and can be embedded in a service or command-line program.

## What you can build

- **Tool-using assistants:** connect model calls to Go functions, manage context
  and request human confirmation for tool execution. Use [AskUser](docs/tools.md#askuser)
  to collect structured choices through your own frontend. Since v2.0.12,
  opt into [bounded tool dispatch](docs/tools.md#bounded-tool-dispatch-experimental)
  with `agent.WithToolConcurrencyLimit(width)`.
- **Multi-agent workflows:** coordinate agents with pipelines, message routing
  and leader/worker teams. Since v2.0.12, use the experimental
  [TeamPipeline](docs/team-pipeline.md) for serial named-member delegation
  and participant confirmation/external-result routing.
- **Applications with memory:** combine retrieval, conversation state and memory
  middleware with your own data sources.
- **Services and experiments:** expose an HTTP service or browser UI, record
  model responses, evaluate runs and inspect traces.

Since v2.0.13, `sandbox.AutoSelectStrict` can limit automatic sandbox selection to
explicitly named registered providers. It fails if none can initialize and does
not fall back to the no-op provider unless that provider is named. See its Go
documentation for cancellation, cleanup, and diagnostic behavior.

## Quick start

Building from this checkout requires **Go 1.26.12+**. Use the latest patch of
your Go release line. The example needs an Anthropic API key and an available
model ID. See [Model providers](#model-providers) for other adapters.

### Install in your application

Install the latest tagged release from the community module path. Applications
using `github.com/alanfokco/agentscope-go/v2` need to update their import prefix;
see the [module migration notes](CHANGELOG.md#changed--repository-and-module-path-move).

From a new directory:

```bash
mkdir agentscope-demo
cd agentscope-demo
go mod init example.com/agentscope-demo
go get github.com/agentscope-ai/agentscope-go/v2@latest
```

### Create an agent

Save this as `main.go`:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func main() {
	cm, err := model.NewAnthropicChatModel(&model.AnthropicConfig{
		SecretAPIKey:    model.NewSecretStr(os.Getenv("ANTHROPIC_API_KEY")),
		Model:           os.Getenv("ANTHROPIC_MODEL"),
		MaxOutputTokens: 1024,
	})
	if err != nil {
		log.Fatal(err)
	}

	assistant := agent.NewUnifiedAgent(
		"assistant", "You are a helpful assistant. Keep answers concise.", cm,
	)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	reply, err := assistant.Reply(ctx, "What is an AI agent? Explain in one sentence.")
	if err != nil {
		log.Fatal(err)
	}
	if text := reply.GetTextContent("\n"); text != nil {
		fmt.Println(*text)
	}
}
```

Set your key and a model ID available to your account, then run the program.
These shell commands use Bash/Zsh syntax; in PowerShell, set environment variables
with `$env:NAME = 'value'`.

```bash
export ANTHROPIC_API_KEY='your-api-key'
export ANTHROPIC_MODEL='your-model-id'
go mod tidy
go run .
```

The program makes a model API request and prints its reply. To add function
calling, see [the tool example](examples/agent_v2/); for configuration and next
steps, see [Getting started](docs/getting-started.md).

## Model providers

Adapters are available for **OpenAI** (Chat Completions and Responses),
**Anthropic**, **DashScope**, **DeepSeek**, **Gemini**, **Moonshot**, **xAI**,
**Ollama**, **Volcengine Ark**, **MiniMax** and **Zhipu (GLM)**. See [provider configuration](docs/model-providers.md) and the
[adapter source](pkg/agentscope/model/) for options and defaults.

Tool calling, multimodal input, thinking and usage reporting depend on the
provider and model. Provider `ChatStream` methods expose response chunks;
`UnifiedAgent.ReplyStream` streams thinking/text deltas from `ChatStream` by
default when no middleware is installed. Legacy middleware chains keep buffered
`Chat` calls so response filters can run before publication. Use
`agent.WithModelStreaming(false)` for the previous buffered behavior.
`agent.WithLengthContinuation(firstTokens, totalTokens)` enables one bounded
continuation for truncated OpenAI Chat Completions text streams. See
[agent streaming](docs/streaming.md) for completion, cancellation and fallback
semantics.

For local models, configure the context window and request timeout for your
server and device. Model cards describe model capabilities; they do not configure
the server. See [edge deployment](docs/edge-deployment.md) and
[the tracked local-model limitations](https://github.com/agentscope-ai/agentscope-go/issues/8).

## Examples

Examples run from a repository checkout, separately from the application above.
This worker-pool demo uses simulated jobs and needs no model API key:

```bash
git clone https://github.com/agentscope-ai/agentscope-go.git
cd agentscope-go
go run ./examples/agent_pool
```

Start with [agent_v2](examples/agent_v2/) for function tools,
[model_call](examples/model_call/) for direct model streaming, or
[webui](examples/webui/) for a browser interface. Check each example's source for
its model choice, environment variables and required services or runtimes.

<details>
<summary>Browse all examples</summary>

| Example | Demonstrates |
|---|---|
| [simple](examples/simple/) | A custom agent with a single model call |
| [agent_v2](examples/agent_v2/) | UnifiedAgent with a function tool |
| [react_tool](examples/react_tool/) | A custom FunctionTool |
| [react_builtin_tools](examples/react_builtin_tools/) | The built-in coding toolkit |
| [streaming](examples/streaming/) | Agent lifecycle events and provider text deltas |
| [ask_user](examples/ask_user/) | Structured questions with a simulated model and host answer |
| [console](examples/console/) | Terminal chat and tool-call confirmation |
| [managed_routing_eval](examples/managed_routing_eval/) | Managed fixed/rules/classifier comparisons, offline fixtures and opt-in live pilot |
| [managed_routing](examples/managed_routing/) | Managed pools, classification and fallback with offline fixtures |
| [tier_routing](examples/tier_routing/) | UnifiedAgent with fixed and three-tier routed fake ChatModels |
| [main_thread](examples/main_thread/) | A cloud master with a sub-agent and an edge agent sharing one session, with scripted models |
| [embodied_demo](examples/embodied_demo/) | Single-device observation, edge/cloud planning and simulated action loop |
| [managed_task](examples/managed_task/) | Fixed-model managed text execution with a local HTTP fixture |
| [classifier](examples/classifier/) | Typed classification with offline fake results and attempt accounting |
| [piccolo](examples/piccolo/) | Local Piccolo text decisions with an offline fixture and opt-in live server |
| [permission_advisory](examples/permission_advisory/) | Shadow-mode classifier advice with unchanged scripted user confirmation |
| [model_call](examples/model_call/) | Direct model streaming, tool calls and structured output |
| [volcengine](examples/volcengine/) | Direct Ark chat streaming with API-key authentication |
| [minimax](examples/minimax/) | MiniMax tool use with preserved thinking and a streamed follow-up |
| [structured_output](examples/structured_output/) | Structured output through tool calling |
| [multi_provider](examples/multi_provider/) | Provider configuration and model cards |
| [multimodal](examples/multimodal/) | Image input using URLs and base64 data |
| [multiagent](examples/multiagent/) | Multi-agent conversation |
| [multiagent_multimodal](examples/multiagent_multimodal/) | Multi-agent conversation with image input |
| [openai_response](examples/openai_response/) | OpenAI Responses API |
| [openai_server](examples/openai_server/) | OpenAI-compatible Chat Completions serving with a simulated order assistant |
| [middleware](examples/middleware/) | Model-call and tool-execution hooks |
| [permission](examples/permission/) | Tool permission modes |
| [tracing](examples/tracing/) | Tracing with LoggerTracer |
| [tracing_otlp](examples/tracing_otlp/) | An OTLP integration setup pattern |
| [agent_loop](examples/agent_loop/) | Loop configuration and metrics |
| [embedding](examples/embedding/) | Text embeddings and similarity |
| [long_term_memory](examples/long_term_memory/) | Long-term memory middleware |
| [agentic_memory](examples/agentic_memory/) | File-based memory and MEMORY.md |
| [rag_react](examples/rag_react/) | Retrieval with an in-memory index |
| [pipeline_multi_agent](examples/pipeline_multi_agent/) | Pipeline and MsgHub coordination |
| [goal_pipeline](examples/goal_pipeline/) | Bounded executor-verifier loop with offline models and an actual artifact |
| [team_pipeline](examples/team_pipeline/) | Offline named-member delegation with host confirmation and a follow-up |
| [agent_team](examples/agent_team/) | Leader/worker agent coordination |
| [mcp](examples/mcp/) | MCP tool discovery and calls |
| [mcp_streamable](examples/mcp_streamable/) | MCP Streamable HTTP client with an in-process spec server |
| [a2a_http](examples/a2a_http/) | Agent-to-agent communication over HTTP |
| [grpc_a2a](examples/grpc_a2a/) | TCP messaging with newline-delimited JSON, not gRPC |
| [replay](examples/replay/) | Simulated response tapes and file persistence |
| [replayview](examples/replayview/) | A terminal viewer for RunJSONL logs |
| [rundiff](examples/rundiff/) | Compare RunJSONL logs |
| [eval_harness](examples/eval_harness/) | Score recorded response fixtures |
| [agent_pool](examples/agent_pool/) | A bounded worker pool with simulated jobs |
| [hotreload](examples/hotreload/) | Typed configuration reloads |
| [bench](examples/bench/) | Load testing and latency reports |
| [quality_load](examples/quality_load/) | Task quality under scheduled arrivals, with offline fixtures |
| [qdrant_filter](examples/qdrant_filter/) | Metadata filtering against a local Qdrant server |
| [wasm_sandbox](examples/wasm_sandbox/) | WASM runtime discovery and sandbox configuration |
| [hub_install](examples/hub_install/) | Component registries and installation APIs |
| [skill_partitions](examples/skill_partitions/) | Per-agent workspace skill directories |
| [workspace_sharing](examples/workspace_sharing/) | Session/workspace bindings and artifact access |
| [access_control](examples/access_control/) | Resource grants and access checks |
| [document_parser](examples/document_parser/) | Document parsing and chunking |
| [audit_logging](examples/audit_logging/) | Sandbox policy checks and audit records |
| [guardrail](examples/guardrail/) | Block, redact and warn with mock model responses |
| [spend_cap](examples/spend_cap/) | Observed-cost budgets with a mock model |
| [agent_service](examples/agent_service/) | HTTP service and SSE events |
| [framework_service](examples/framework_service/) | Agent SSE streaming and MCP tool endpoints mounted into Gin and Echo |
| [scoped_service](examples/scoped_service/) | Offline shared service with owner-scoped sessions and file tools |
| [webui](examples/webui/) | Embedded browser UI |
| [dingtalk_channel](examples/dingtalk_channel/) | DingTalk messages and confirmations |
| [scheduled_task](examples/scheduled_task/) | One-shot and recurring tasks |
| [realtime_echo](examples/realtime_echo/) | A realtime-interface echo client |
| [edge_offline](examples/edge_offline/) | Cloud/local routing with Ollama |
| [edge_sensor](examples/edge_sensor/) | Sensor middleware with a mock sensor |
| [edge_serial_robot](examples/edge_serial_robot/) | Device tools with a mock serial device |
| [edge_fleet](examples/edge_fleet/) | In-memory pub/sub fleet simulation |
| [werewolves](examples/werewolves/) | A multi-agent Werewolves game |
| [k8s_workspace](examples/k8s_workspace/) | Kubernetes workspace configuration and cluster tools |

</details>

The [examples guide](docs/examples.md) provides running instructions and links
to the same catalog.

## Documentation

| Topic | Guide |
|---|---|
| Setup and a first agent | [Getting started](docs/getting-started.md) |
| Models and tools | [Providers](docs/model-providers.md) · [Tools](docs/tools.md) |
| Context compaction | [Experimental tool-exchange retention](docs/context-compaction.md) |
| Managed text tasks | [Fixed-deployment execution, limits and accounting](docs/managed-task.md) · [Routing and deployment pools](docs/managed-routing.md) · [Evaluation workflow](docs/managed-routing-evaluation.md) |
| Probabilistic classification | [Classifier API and attempt accounting](docs/classifier.md) · [Jev adapter](docs/jev.md) · [Bailian adapter](docs/bailian.md) · [OpenAI Decisions adapter](docs/openai-decisions.md) |
| Middleware and memory | [Middleware](docs/middleware.md) |
| Goal execution | [Experimental GoalPipeline and Agent adapters](docs/goal-pipeline.md) |
| Named-member teams | [Experimental serial TeamPipeline and host interactions](docs/team-pipeline.md) |
| Cloud-edge shared session | [Main Thread log, Coordinator, participants and routing](docs/main-thread.md) · [Design](docs/design/main-thread.md) |
| Managed loop | [Experimental durable server loop with steering and access rules](docs/managed-loop.md) |
| Shared HTTP service | [Experimental owner-scoped sessions and request-aware construction](docs/scoped-service.md) |
| Application deployment | [Deployment](docs/deployment.md) · [Execution and session limits](docs/adversarial-hardening.md) · [Reply recovery](docs/reply-recovery.md) · [Durable approvals](docs/reply-recovery.md#durable-local-approvals) |
| OpenAI-compatible serving | [Experimental Chat Completions handler and client contract](docs/openai-serving.md) |
| Runtime and evaluation | [Runtime features](docs/go-exclusive.md) · [Load and quality testing](docs/benchmarks.md) · [Replay and evaluation source](pkg/agentscope/replay/) |
| Local models and devices | [Edge deployment](docs/edge-deployment.md) · [Device tools](docs/device-tools.md) · [Multi-device coordination](docs/multi-device.md) · [Offline operation](docs/offline-operation.md) |
| Implementation and compatibility | [Source map](CLAUDE.md) · [API stability](STABILITY.md) · [Changelog](CHANGELOG.md) |

## Project status

Stability varies by package. The core model, message, agent, tool, permission,
formatter and error APIs have documented stability commitments; other packages
include experimental interfaces. Read [STABILITY.md](STABILITY.md) for the exact
scope and remaining hardening work. Features on `main` may not be in a release.

For deployments that execute shell commands or access files, configure and test
the appropriate workspace backend and permissions. Permission checks alone do
not provide complete process, network or resource isolation. Deployment
requirements depend on the selected providers and backends.

### Local workspace snapshots

A caller can assert `ws.(workspace.Snapshotter)` on a `workspace.Workspace`.
Call `Snapshot(ctx, paths)` before a turn, inspect `snapshot.Skipped()`, then
use `Diff(ctx, snapshot)` or `Restore(ctx, snapshot)` on the same workspace.
Use clean, workspace-relative file paths whose parent directories can be listed.
On Windows and macOS, differently cased spellings of the same absent path are
rejected when its nearest existing parent directory is case-insensitive.
Include anticipated new files to undo their creation. Restore is authoritative
for the selected names, including edits made by a shell or by a user after
capture. Coordinate writers during each call.

Snapshots hold private, in-memory copies of selected regular files and their
permission bits. Snapshot memory grows with the total captured bytes. Untracked
files over 2 MiB are reported and excluded. Restore preflights the plan, creates
missing parent directories for files it recreates, and returns completed file
paths if a later write fails. Directories, symlinks, and Git metadata are outside
the supported selection.

## Contributing

Bug reports, regression tests, documentation and focused feature contributions
are welcome. For a bug, include the version or commit, configuration and a minimal
reproduction with secrets removed. For a larger feature, open an issue to discuss
the use case and API before starting a broad implementation.

Read [CONTRIBUTING.md](CONTRIBUTING.md) for setup and the PR process, and
[AGENTS.md](AGENTS.md) for validation and review requirements. Small PRs with a
clear purpose are easier to review; there is no need to take on a whole subsystem.
Please follow our [Code of Conduct](CODE_OF_CONDUCT.md).

Report suspected vulnerabilities privately through [SECURITY.md](SECURITY.md),
not in a public issue.

## License and citation

Licensed under [Apache-2.0](LICENSE). For research using AgentScope, see
[AgentScope: A Flexible yet Robust Multi-Agent Platform](https://arxiv.org/abs/2402.14034).
