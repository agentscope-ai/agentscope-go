package realtime

import (
	"context"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestEchoClientEchoesFirstMessageOnce(t *testing.T) {
	first := message.UserMsg("user", "hello")
	second := message.UserMsg("user", "ignored")
	stream, err := EchoClient{}.Start(context.Background(), []*message.Msg{first, second})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer stream.Close()

	got, err := stream.Recv()
	if err != nil || got != first {
		t.Fatalf("first Recv = %v, %v; want the first message", got, err)
	}
	got, err = stream.Recv()
	if err != nil || got != nil {
		t.Fatalf("second Recv = %v, %v; want nil, nil", got, err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEchoClientEmptyInput(t *testing.T) {
	stream, err := EchoClient{}.Start(context.Background(), nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	got, err := stream.Recv()
	if err != nil || got != nil {
		t.Fatalf("Recv = %v, %v; want nil, nil", got, err)
	}
}
