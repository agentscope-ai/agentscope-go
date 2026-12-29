package runtime

import (
	"context"
	"fmt"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// backgroundManagerAdapter adapts an AgentManager to tool.BackgroundAgentManager.
// Spawned background agents are steerable and run on a context detached from
// the spawning reply so they outlive the tool call that created them.
type backgroundManagerAdapter struct {
	am          *AgentManager
	parentModel model.ChatModel
}

func (a backgroundManagerAdapter) SpawnBackground(ctx context.Context, cfg tool.BackgroundSpawnConfig, task string) (string, error) {
	ma, err := a.am.Spawn(context.WithoutCancel(ctx), a.parentModel, &AgentConfig{
		Name:         cfg.Name,
		SystemPrompt: cfg.SystemPrompt,
		Timeout:      cfg.Timeout,
		Background:   true,
		Steerable:    true,
	}, task)
	if err != nil {
		return "", err
	}
	return ma.ID, nil
}

func (a backgroundManagerAdapter) SteerAgent(_ context.Context, id, input string) error {
	return a.am.Steer(id, input)
}

func (a backgroundManagerAdapter) InterruptAgent(_ context.Context, id string) (bool, error) {
	return a.am.Interrupt(id)
}

func (a backgroundManagerAdapter) BackgroundStatus(_ context.Context, id string) (tool.BackgroundAgentStatus, error) {
	ma, ok := a.am.Get(id)
	if !ok {
		return tool.BackgroundAgentStatus{}, fmt.Errorf("agent %s not found", id)
	}
	info := ma.Info()
	return backgroundStatus(&info), nil
}

func (a backgroundManagerAdapter) ListBackground(_ context.Context) ([]tool.BackgroundAgentStatus, error) {
	infos := a.am.List()
	out := make([]tool.BackgroundAgentStatus, 0, len(infos))
	for _, info := range infos {
		out = append(out, backgroundStatus(info))
	}
	return out, nil
}

func backgroundStatus(info *ManagedAgentInfo) tool.BackgroundAgentStatus {
	status := tool.BackgroundAgentStatus{
		ID:         info.ID,
		Name:       info.Name,
		Status:     info.Status.String(),
		StartedAt:  info.StartedAt,
		FinishedAt: info.FinishedAt,
	}
	if info.Result != nil {
		status.Output = info.Result.Output
	}
	if info.Err != nil {
		status.Err = info.Err.Error()
	}
	return status
}

// NewBackgroundAgentTool builds the background-agent tool over am, using
// parentModel as the default model for spawned agents (B12).
func NewBackgroundAgentTool(am *AgentManager, parentModel model.ChatModel) tool.Tool {
	return tool.BackgroundAgentTool(tool.WithBackgroundAgentManager(backgroundManagerAdapter{am: am, parentModel: parentModel}))
}
