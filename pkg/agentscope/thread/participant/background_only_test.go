package participant_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/thread"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/thread/participant"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/thread/route"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// TestE2EBackgroundOnlyParticipant runs a second cloud participant that only
// takes background tasks, over real agents and the router: a transfer to it
// is refused without a trace in the log, and a task runs there with its own
// tools.
func TestE2EBackgroundOnlyParticipant(t *testing.T) {
	workerDesc := thread.Descriptor{Name: "worker", Zone: thread.ZoneCloud, Description: "writes long reports",
		Window: 200000, BackgroundOnly: true}
	descs := []thread.Descriptor{e2eEdgeDesc, e2eCloudDesc, workerDesc}
	models := map[string]*wireModel{}
	build := func(d thread.Descriptor, tools ...tool.Tool) thread.Participant { //nolint:gocritic // the descriptor is copied on purpose
		prep, err := participant.Prepare(d, participant.PrepareOptions{})
		if err != nil {
			t.Fatal(err)
		}
		m := newWireModel(t, d.Name)
		models[d.Name] = m
		a := agent.NewUnifiedAgent(d.Name, participant.SystemPromptSection(d, descs), m, append([]agent.AgentOption{
			agent.WithToolkit(tool.NewToolkit(append(prep.Tools(), tools...)...)),
			agent.WithPermissionContext(permission.NewContext(permission.ModeBypass)),
		}, prep.Options()...)...)
		p, err := prep.Participant(participant.AgentConfig{Descriptor: d, Agent: a})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	written := make(chan string, 1)
	writeFile := tool.NewFunctionTool("write_file", "Write a file.", objectSchema(`"path":{"type":"string"}`, "path"),
		func(_ context.Context, in map[string]any) (any, error) {
			written <- in["path"].(string)
			return "written", nil
		})
	edge, cloud, worker := build(e2eEdgeDesc), build(e2eCloudDesc), build(workerDesc, writeFile)
	router, err := route.New(route.Config{Mode: route.CloudBased, Edge: "edge", Cloud: "cloud"})
	if err != nil {
		t.Fatal(err)
	}
	store := thread.NewMemoryStore()
	c, err := thread.NewCoordinator(t.Context(), thread.Config{
		Store: store, Participants: []thread.Participant{worker, edge, cloud}, Router: router,
		Summaries: thread.SummaryPolicy{Disabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	events := collect(c.Events(), nil)
	read := func() []thread.Entry {
		entries, err := store.Read(t.Context(), 0, thread.Filter{}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}

	const task = "Write the trip report to report.md."
	// The worker reports only after the cloud has replied. A report during
	// the reply would reach the cloud at its next step instead of waking it.
	replied := make(chan struct{})
	models["cloud"].script(
		act("", toolCall(participant.ToolTransfer, map[string]any{"to": "worker", "goal": "a trip report", "remaining": []string{"write it"}})),
		inspect(func(c *wireCall) {
			if text := c.text(); !strings.Contains(text, "transfer failed: ") || !strings.Contains(text, "worker only runs background tasks") {
				t.Errorf("the model does not see why the transfer failed:\n%s", text)
			}
			if entries := read(); len(entries) != 2 {
				t.Errorf("the refused transfer left %d entries, want the input and the router's owner change", len(entries))
			}
		}, act("", toolCall(participant.ToolAssignTask, map[string]any{"to": "worker", "task": task, "notify": true}))),
		say("The report is being written."),
		inspect(func(c *wireCall) {
			if !strings.Contains(c.lastUser(), "The report is in report.md.") {
				t.Errorf("the task's report did not reach the cloud:\n%s", c.lastUser())
			}
		}, say("Your report is in report.md.")),
	)
	models["worker"].script(
		inspect(func(c *wireCall) {
			if !strings.Contains(c.lastUser(), task) || !slices.Contains(c.tools, "write_file") {
				t.Errorf("the worker got the tools %v and the input:\n%s", c.tools, c.lastUser())
			}
		}, act("", toolCall("write_file", map[string]any{"path": "report.md"}))),
		func(ctx context.Context, c *wireCall) (*model.ChatResponse, error) {
			select {
			case <-replied:
				return say("The report is in report.md.")(ctx, c)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	)

	if _, err := c.Submit(t.Context(), thread.Query{Text: "Write a report on my trip."}); err != nil {
		t.Fatal(err)
	}
	events.waitFor(t, "the cloud's first reply", func(evs []thread.Event) bool {
		return slices.ContainsFunc(evs, func(ev thread.Event) bool { //nolint:gocritic // slices passes elements by value
			return ev.Entry != nil && ev.Entry.Kind == thread.KindReply
		})
	})
	close(replied)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := c.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case path := <-written:
		if path != "report.md" {
			t.Fatalf("the worker wrote %q", path)
		}
	default:
		t.Fatal("the worker's tool did not run")
	}
	for name, m := range models {
		if n := m.pending(); n != 0 {
			t.Errorf("%s has %d unused turns", name, n)
		}
	}
	if owner, _ := c.Owner(); owner != "cloud" {
		t.Fatalf("owner = %q", owner)
	}
	for _, e := range read() {
		if e.Owner != nil && e.Owner.To != "cloud" {
			t.Errorf("owner change = %+v", e.Owner)
		}
		if e.Kind == thread.KindReply && e.Origin.Participant != "cloud" {
			t.Errorf("%s replied to the user", e.Origin.Participant)
		}
	}
	for _, ev := range events.all() {
		if ev.Foreground && ev.Participant != "cloud" {
			t.Errorf("foreground event of %s: %+v", ev.Participant, ev)
		}
	}
	// The cloud's prompt says what the worker is for; the worker's own prompt
	// does not invite it to take part in the foreground.
	if sys := models["cloud"].requests("main")[0].msgs[0].text; !strings.Contains(sys, "worker (zone cloud, window 200000 tokens, only runs background tasks)") ||
		!strings.Contains(sys, "Hand the conversation over with transfer") {
		t.Errorf("cloud prompt:\n%s", sys)
	}
	if sys := models["worker"].requests("main")[0].msgs[0].text; strings.Contains(sys, "Hand the conversation over with transfer") {
		t.Errorf("worker prompt:\n%s", sys)
	}
}
