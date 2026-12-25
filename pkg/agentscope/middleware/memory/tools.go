package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

var searchMemorySchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"keywords": {
			"type": "array",
			"items": {"type": "string"},
			"description": "Short, targeted search keywords to find relevant memories."
		},
		"limit": {
			"type": "integer",
			"default": 5,
			"description": "Maximum number of memories to return."
		}
	},
	"required": ["keywords"]
}`)

var addMemorySchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"thinking": {
			"type": "string",
			"description": "Your reasoning for why this information should be remembered. Not stored."
		},
		"content": {
			"type": "array",
			"items": {"type": "string"},
			"description": "The information to remember. Each item is stored as a separate memory."
		}
	},
	"required": ["thinking", "content"]
}`)

var deleteMemorySchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"ids": {
			"type": "array",
			"items": {"type": "string"},
			"description": "The IDs of the memories to delete, as shown by search_memory."
		}
	},
	"required": ["ids"]
}`)

var editMemorySchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"id": {
			"type": "string",
			"description": "The ID of the memory to edit, as shown by search_memory."
		},
		"content": {
			"type": "string",
			"description": "The corrected or updated memory text that replaces the old content."
		}
	},
	"required": ["id", "content"]
}`)

var listMemorySchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"limit": {
			"type": "integer",
			"default": 50,
			"description": "Maximum number of memories to return."
		}
	}
}`)

// maxMemoryToolLimit caps the limit argument of the memory tools so the
// float64->int conversion cannot overflow a 32-bit int (CodeQL
// go/incorrect-integer-conversion). A list/search beyond this is impractical.
const maxMemoryToolLimit = 1000

// memoryToolLimit parses a positive integer limit from a tool argument, falling
// back to def when absent/invalid and clamping to maxMemoryToolLimit.
func memoryToolLimit(v any, def int) int {
	f, ok := v.(float64)
	if !ok || f <= 0 {
		return def
	}
	if f > maxMemoryToolLimit {
		f = maxMemoryToolLimit
	}
	return int(f)
}

// SearchMemoryTool searches the memory store for relevant memories.
type SearchMemoryTool struct {
	tool.BaseTool
	store   MemoryStore
	userID  string
	agentID string
	scoped  bool
}

func newSearchMemoryTool(store MemoryStore, userID, agentID string, scopeByAgent bool) *SearchMemoryTool {
	return &SearchMemoryTool{
		BaseTool: tool.BaseTool{
			ToolName:        "search_memory",
			ToolDescription: "Retrieve memories based on short, targeted search keywords. Use when the conversation depends on information from past interactions.",
			ToolSchema:      searchMemorySchema,
			ConcurrencySafe: true,
			ReadOnly:        true,
		},
		store:   store,
		userID:  userID,
		agentID: agentID,
		scoped:  scopeByAgent,
	}
}

func (t *SearchMemoryTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	keywordsRaw, ok := input["keywords"]
	if !ok {
		return tool.NewTextResponse("(no keywords supplied -- nothing to search)"), nil
	}
	keywordsList, ok := keywordsRaw.([]any)
	if !ok || len(keywordsList) == 0 {
		return tool.NewTextResponse("(no keywords supplied -- nothing to search)"), nil
	}

	limit := memoryToolLimit(input["limit"], 5)

	opts := &SearchOptions{TopK: limit}
	if t.scoped && t.agentID != "" {
		opts.AgentID = t.agentID
	}

	seen := make(map[string]bool)
	var allResults []Memory

	for _, kw := range keywordsList {
		kwStr, ok := kw.(string)
		if !ok || kwStr == "" {
			continue
		}
		results, err := t.store.Search(ctx, kwStr, t.userID, opts)
		if err != nil {
			continue
		}
		for _, m := range results {
			if !seen[m.ID] {
				seen[m.ID] = true
				allResults = append(allResults, m)
			}
		}
	}

	if len(allResults) == 0 {
		return tool.NewTextResponse("(no relevant memories found)"), nil
	}
	if len(allResults) > limit {
		allResults = allResults[:limit]
	}

	var sb strings.Builder
	for _, m := range allResults {
		sb.WriteString("- ")
		sb.WriteString(m.Text)
		sb.WriteString(" (id: ")
		sb.WriteString(m.ID)
		sb.WriteString(")\n")
	}
	return tool.NewTextResponse(sb.String()), nil
}

func (t *SearchMemoryTool) CheckPermissions(_ map[string]any, _ *permission.Context) permission.Decision {
	return permission.Decision{
		Behavior: permission.BehaviorAllow,
		Message:  "auto-allowed: memory search tool",
	}
}

// AddMemoryTool stores new information in the memory store.
type AddMemoryTool struct {
	tool.BaseTool
	store   MemoryStore
	userID  string
	agentID string
}

func newAddMemoryTool(store MemoryStore, userID, agentID string) *AddMemoryTool {
	return &AddMemoryTool{
		BaseTool: tool.BaseTool{
			ToolName:        "add_memory",
			ToolDescription: "Record important, durable information that may be useful in future conversations. Only store facts, preferences, or decisions -- not transient conversation details.",
			ToolSchema:      addMemorySchema,
			ConcurrencySafe: false,
			ReadOnly:        false,
		},
		store:   store,
		userID:  userID,
		agentID: agentID,
	}
}

func (t *AddMemoryTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	contentRaw, ok := input["content"]
	if !ok {
		return tool.NewErrorResponse(fmt.Errorf("content is required")), nil
	}
	contentList, ok := contentRaw.([]any)
	if !ok || len(contentList) == 0 {
		return tool.NewErrorResponse(fmt.Errorf("content must be a non-empty array")), nil
	}

	var stored int
	for _, item := range contentList {
		text, ok := item.(string)
		if !ok || text == "" {
			continue
		}
		if err := t.store.Add(ctx, text, t.userID, t.agentID); err != nil {
			return tool.NewErrorResponse(fmt.Errorf("failed to store memory: %w", err)), nil
		}
		stored++
	}

	return tool.NewTextResponse(fmt.Sprintf("Stored %d memory item(s).", stored)), nil
}

func (t *AddMemoryTool) CheckPermissions(_ map[string]any, _ *permission.Context) permission.Decision {
	return permission.Decision{
		Behavior: permission.BehaviorAllow,
		Message:  "auto-allowed: memory add tool",
	}
}

// NewMemoryTools creates the search_memory and add_memory tools for the given configuration.
func NewMemoryTools(store MemoryStore, userID, agentID string, scopeSearchByAgent bool) []tool.Tool {
	return []tool.Tool{
		newSearchMemoryTool(store, userID, agentID, scopeSearchByAgent),
		newAddMemoryTool(store, userID, agentID),
		newDeleteMemoryTool(store),
		newEditMemoryTool(store),
		newListMemoryTool(store, userID),
	}
}

// DeleteMemoryTool removes memories by ID so the agent can curate its own
// memory (RFC #315 A16). Backends that cannot delete return ErrStoreUnsupported.
type DeleteMemoryTool struct {
	tool.BaseTool
	store MemoryStore
}

func newDeleteMemoryTool(store MemoryStore) *DeleteMemoryTool {
	return &DeleteMemoryTool{
		BaseTool: tool.BaseTool{
			ToolName:        "delete_memory",
			ToolDescription: "Delete memories by ID when they are wrong or no longer relevant. Use search_memory to find the IDs first.",
			ToolSchema:      deleteMemorySchema,
			ConcurrencySafe: false,
			ReadOnly:        false,
		},
		store: store,
	}
}

func (t *DeleteMemoryTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	idsRaw, ok := input["ids"]
	if !ok {
		return tool.NewErrorResponse(fmt.Errorf("ids is required")), nil
	}
	idsList, ok := idsRaw.([]any)
	if !ok || len(idsList) == 0 {
		return tool.NewErrorResponse(fmt.Errorf("ids must be a non-empty array")), nil
	}
	var deleted int
	for _, item := range idsList {
		id, ok := item.(string)
		if !ok || id == "" {
			continue
		}
		if err := t.store.Delete(ctx, id); err != nil {
			if errors.Is(err, ErrStoreUnsupported) {
				return tool.NewErrorResponse(fmt.Errorf("this memory backend does not support deletion: %w", err)), nil
			}
			return tool.NewErrorResponse(fmt.Errorf("failed to delete memory %q: %w", id, err)), nil
		}
		deleted++
	}
	return tool.NewTextResponse(fmt.Sprintf("Deleted %d memory item(s).", deleted)), nil
}

func (t *DeleteMemoryTool) CheckPermissions(_ map[string]any, _ *permission.Context) permission.Decision {
	return permission.Decision{
		Behavior: permission.BehaviorAllow,
		Message:  "auto-allowed: memory delete tool",
	}
}

// EditMemoryTool updates a memory by ID so the agent can correct outdated or
// wrong information in place (RFC #315 A16). It requires the backend to
// implement the optional MemoryUpdater interface; backends that cannot edit
// return ErrStoreUnsupported.
type EditMemoryTool struct {
	tool.BaseTool
	store MemoryStore
}

func newEditMemoryTool(store MemoryStore) *EditMemoryTool {
	return &EditMemoryTool{
		BaseTool: tool.BaseTool{
			ToolName:        "edit_memory",
			ToolDescription: "Edit a memory by ID when it is outdated or incorrect. Use search_memory to find the ID first. The new content replaces the old memory text.",
			ToolSchema:      editMemorySchema,
			ConcurrencySafe: false,
			ReadOnly:        false,
		},
		store: store,
	}
}

func (t *EditMemoryTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	id, _ := input["id"].(string)
	if id == "" {
		return tool.NewErrorResponse(fmt.Errorf("id is required")), nil
	}
	content, _ := input["content"].(string)
	if strings.TrimSpace(content) == "" {
		return tool.NewErrorResponse(fmt.Errorf("content is required")), nil
	}
	updater, ok := t.store.(MemoryUpdater)
	if !ok {
		return tool.NewErrorResponse(fmt.Errorf("this memory backend does not support editing: %w", ErrStoreUnsupported)), nil
	}
	if err := updater.Update(ctx, id, content); err != nil {
		if errors.Is(err, ErrStoreUnsupported) {
			return tool.NewErrorResponse(fmt.Errorf("this memory backend does not support editing: %w", err)), nil
		}
		return tool.NewErrorResponse(fmt.Errorf("failed to edit memory %q: %w", id, err)), nil
	}
	return tool.NewTextResponse(fmt.Sprintf("Edited memory %s.", id)), nil
}

func (t *EditMemoryTool) CheckPermissions(_ map[string]any, _ *permission.Context) permission.Decision {
	return permission.Decision{
		Behavior: permission.BehaviorAllow,
		Message:  "auto-allowed: memory edit tool",
	}
}

// ListMemoryTool browses the stored memories with their IDs so the agent can
// review what it remembers and target edit_memory / delete_memory (RFC #315
// A16). Unlike search_memory it does not filter by topic; it is read-only.
type ListMemoryTool struct {
	tool.BaseTool
	store  MemoryStore
	userID string
}

func newListMemoryTool(store MemoryStore, userID string) *ListMemoryTool {
	return &ListMemoryTool{
		BaseTool: tool.BaseTool{
			ToolName:        "list_memory",
			ToolDescription: "List your stored memories with their IDs so you can review, edit, or delete them. Use search_memory to find memories by topic instead.",
			ToolSchema:      listMemorySchema,
			ConcurrencySafe: true,
			ReadOnly:        true,
		},
		store:  store,
		userID: userID,
	}
}

func (t *ListMemoryTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	limit := memoryToolLimit(input["limit"], 50)
	mems, err := t.store.List(ctx, t.userID)
	if err != nil {
		return tool.NewErrorResponse(fmt.Errorf("failed to list memories: %w", err)), nil
	}
	if len(mems) == 0 {
		return tool.NewTextResponse("(no memories stored)"), nil
	}
	if len(mems) > limit {
		mems = mems[:limit]
	}
	var sb strings.Builder
	for _, m := range mems {
		sb.WriteString("- ")
		sb.WriteString(m.Text)
		sb.WriteString(" (id: ")
		sb.WriteString(m.ID)
		sb.WriteString(")\n")
	}
	return tool.NewTextResponse(sb.String()), nil
}

func (t *ListMemoryTool) CheckPermissions(_ map[string]any, _ *permission.Context) permission.Decision {
	return permission.Decision{
		Behavior: permission.BehaviorAllow,
		Message:  "auto-allowed: memory list tool",
	}
}
