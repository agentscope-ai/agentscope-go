package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestBashStreamConfiguredBackendNeverExecutesOnHost(t *testing.T) {
	for _, backend := range []Backend{&recordingBackend{}, &LocalBackend{}} {
		for _, background := range []bool{false, true} {
			marker := filepath.Join(t.TempDir(), "host-marker")
			ctx := WithBackend(context.Background(), backend)
			stream := BashTool().(StreamingTool)
			ch, err := stream.ExecuteStream(ctx, map[string]any{"command": fmt.Sprintf("echo escaped > %q", marker), "run_in_background": background})
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			result := CollectStream(ch)
			if result.State != message.ToolResultError {
				t.Errorf("state = %v, want error", result.State)
			}
			if len(result.Content) == 0 {
				t.Fatal("missing unsupported-operation explanation")
			}
			text, ok := result.Content[0].(message.TextBlock)
			if !ok || !strings.Contains(strings.ToLower(text.Text), "not supported") {
				t.Errorf("missing unsupported-operation explanation: %v", result.Content)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("host marker exists or stat failed: %v", err)
			}
		}
	}
}

func TestBashStreamCanceledConfiguredBackendDoesNotRun(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "host-marker")
	ctx, cancel := context.WithCancel(WithBackend(context.Background(), &recordingBackend{}))
	cancel()
	ch, err := BashTool().(StreamingTool).ExecuteStream(ctx, map[string]any{"command": fmt.Sprintf("echo escaped > %q", marker)})
	if err != nil {
		t.Fatal(err)
	}
	if got := CollectStream(ch); got.State != message.ToolResultError {
		t.Errorf("state = %v, want error", got.State)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("host marker exists or stat failed: %v", err)
	}
}
