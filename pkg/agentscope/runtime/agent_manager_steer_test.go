package runtime

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

// recordingModel records the last user text of every request so a test can
// confirm steered input reached the model.
type recordingModel struct {
	mu   sync.Mutex
	seen []string
}

func (m *recordingModel) record(msgs []*message.Msg) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i] != nil && msgs[i].Role == message.RoleUser {
			if txt := msgs[i].GetTextContent("\n"); txt != nil {
				m.seen = append(m.seen, *txt)
			}
			break
		}
	}
}

func (m *recordingModel) saw(text string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.seen {
		if strings.Contains(s, text) {
			return true
		}
	}
	return false
}

func (m *recordingModel) Chat(_ context.Context, msgs []*message.Msg, _ ...model.CallOption) (*model.ChatResponse, error) {
	m.record(msgs)
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "ok"}},
		IsLast:  true,
	}, nil
}

func (m *recordingModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...model.CallOption) (<-chan model.ChatResponse, error) {
	resp, err := m.Chat(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	ch := make(chan model.ChatResponse, 1)
	ch <- *resp
	close(ch)
	return ch, nil
}

func (m *recordingModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 0 }

func steerWaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

func TestSteerableBackgroundSteer(t *testing.T) {
	am := NewAgentManager(nil, nil)
	mock := &recordingModel{}
	ma, err := am.Spawn(context.Background(), mock, &AgentConfig{
		Name: "steerable", Background: true, Steerable: true, Timeout: 10 * time.Second,
	}, "task1")
	if err != nil {
		t.Fatal(err)
	}
	defer am.Stop(ma.ID)

	steerWaitFor(t, func() bool { return mock.saw("task1") })
	if ma.Info().Status != AgentStatusRunning {
		t.Fatalf("status = %v, want running", ma.Info().Status)
	}
	if err := am.Steer(ma.ID, "task2"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	steerWaitFor(t, func() bool { return mock.saw("task2") })

	if _, err := am.Interrupt(ma.ID); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if err := am.Stop(ma.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	info := ma.Info()
	if info.Status != AgentStatusStopped {
		t.Fatalf("status = %v, want stopped", info.Status)
	}
	if info.Result == nil {
		t.Fatal("result should be set after stop")
	}
}

func TestSteerNonSteerableFails(t *testing.T) {
	am := NewAgentManager(nil, nil)
	ma, err := am.Spawn(context.Background(), &amMockChatModel{}, &AgentConfig{Name: "sync"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if err := am.Steer(ma.ID, "x"); err == nil {
		t.Fatal("steering a non-steerable agent should fail")
	}
	if interrupted, err := am.Interrupt(ma.ID); err != nil || interrupted {
		t.Fatalf("Interrupt non-steerable = %v, %v; want false, nil", interrupted, err)
	}
}

func TestSteerUnknownAgent(t *testing.T) {
	am := NewAgentManager(nil, nil)
	if err := am.Steer("nope", "x"); err == nil {
		t.Fatal("steering unknown agent should fail")
	}
	if _, err := am.Interrupt("nope"); err == nil {
		t.Fatal("interrupting unknown agent should fail")
	}
}

func TestSteerNotRunning(t *testing.T) {
	am := NewAgentManager(nil, nil)
	mock := &recordingModel{}
	ma, err := am.Spawn(context.Background(), mock, &AgentConfig{
		Name: "steerable", Background: true, Steerable: true, Timeout: 10 * time.Second,
	}, "task1")
	if err != nil {
		t.Fatal(err)
	}
	steerWaitFor(t, func() bool { return mock.saw("task1") })
	if err := am.Stop(ma.ID); err != nil {
		t.Fatal(err)
	}
	if err := am.Steer(ma.ID, "late"); err == nil {
		t.Fatal("steering a stopped agent should fail")
	}
}
