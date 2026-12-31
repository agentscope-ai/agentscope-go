package managedloop_test

import (
	"context"
	"fmt"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agenttest"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/managedloop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// A caller starts a run, approves a tool call, and reads the log. The model is
// a stand-in.
func ExampleServer() {
	deploy := tool.NewFunctionTool("deploy", "Deploys the service", []byte(`{"type":"object"}`),
		func(context.Context, map[string]any) (any, error) { return "deployed", nil })
	server, err := managedloop.NewServer(managedloop.Config{
		Store: managedloop.NewMemoryStore(),
		Agents: []managedloop.Agent{{
			Name: "ops", Prompt: "You operate a service.",
			Model: agenttest.NewMockModel(
				agenttest.OnNthCall(1, agenttest.RespondWithToolCall("deploy", nil)),
				agenttest.Default(agenttest.RespondWithText("The service is live.")),
			),
			Tools: func(context.Context, managedloop.Session) ([]tool.Tool, error) { return []tool.Tool{deploy}, nil },
		}},
	})
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	var loop managedloop.ManagedLoop = server
	req := managedloop.Request{Agent: "ops", Input: []*message.Msg{message.UserMsg("ann", "Deploy it.")}}
	res, err := loop.Run(ctx, "session-1", "run-1", req)
	for err == nil && res.End == "" {
		req = managedloop.Request{} // the server knows the run
		for _, call := range res.Asks {
			fmt.Println("approved:", call.Name)
			req.Confirm = append(req.Confirm, event.ConfirmResult{Confirmed: true, ToolCall: call})
		}
		res, err = loop.Run(ctx, "session-1", "run-1", req)
	}
	if err != nil {
		panic(err)
	}
	fmt.Println(res.End, res.Text)

	log, err := loop.Log(ctx, "session-1", managedloop.LogQuery{Run: "run-1"})
	if err != nil {
		panic(err)
	}
	for i := range log {
		fmt.Print(log[i].Kind, " ")
	}
	// Output:
	// approved: deploy
	// completed The service is live.
	// input model start result model end
}
