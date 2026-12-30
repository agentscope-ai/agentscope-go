package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool/lsp"
)

var lspSchema = json.RawMessage(`{
    "type": "object",
    "properties": {
        "operation": {
            "type": "string",
            "enum": ["goToDefinition", "findReferences", "hover", "documentSymbol", "workspaceSymbol", "diagnostics", "codeActions", "rename"],
            "description": "The LSP operation to perform"
        },
        "filePath": {
            "type": "string",
            "description": "The absolute path to the file to operate on"
        },
        "line": {
            "type": "integer",
            "description": "The line number (1-based)"
        },
        "character": {
            "type": "integer",
            "description": "The character offset (1-based)"
        },
        "query": {
            "type": "string",
            "description": "The symbol name to search for (workspaceSymbol only)"
        },
        "newName": {
            "type": "string",
            "description": "The new symbol name (rename only); returns the proposed edits without applying them"
        },
        "changedFiles": {
            "type": "array",
            "items": {"type": "string"},
            "description": "Absolute paths of files recently edited, created, or deleted on disk outside this tool. The language server is notified (workspace/didChangeWatchedFiles) before the operation so cross-file results stay fresh; deleted files that were open are closed. Paths resolve like filePath; files whose language has no configured server are ignored."
        },
        "server": {
            "type": "string",
            "description": "Optional named language server (registered via WithLSPServer) to force routing; overrides language/workspace auto-detection"
        }
    },
    "required": ["operation", "filePath"]
}`)

type lspTool struct {
	BaseTool
	mu           sync.Mutex
	servers      map[string]*lsp.Server
	rootDir      string
	configs      map[string]lsp.ServerConfig
	workspaces   []string
	namedServers map[string]lsp.ServerConfig
}

type LSPOption func(*lspTool)

func WithLSPRootDir(dir string) LSPOption {
	return func(t *lspTool) { t.rootDir = dir }
}

func WithLSPServerConfig(lang string, cfg lsp.ServerConfig) LSPOption {
	return func(t *lspTool) { t.configs[lang] = cfg }
}

// WithLSPWorkspaces registers additional workspace roots. A file is routed to
// the longest registered root that contains it (rootDir participates too);
// files outside every root fall back to rootDir. Each (root, language) pair
// gets its own server instance.
func WithLSPWorkspaces(dirs ...string) LSPOption {
	return func(t *lspTool) { t.workspaces = append(t.workspaces, dirs...) }
}

// WithLSPServer registers a named server selectable via the "server" argument,
// bypassing language/workspace auto-detection. Its RootDir defaults to rootDir
// when empty.
func WithLSPServer(name string, cfg lsp.ServerConfig) LSPOption {
	return func(t *lspTool) { t.namedServers[name] = cfg }
}

var defaultLSPConfigs = map[string]lsp.ServerConfig{
	"go":         {Command: "gopls", Args: []string{"serve"}},
	"typescript": {Command: "typescript-language-server", Args: []string{"--stdio"}},
	"python":     {Command: "pylsp"},
}

func (t *lspTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	operation, _ := args["operation"].(string)
	filePath, _ := args["filePath"].(string)
	if operation == "" {
		return NewErrorResponse(fmt.Errorf("operation is required")), nil
	}
	if filePath == "" {
		return NewErrorResponse(fmt.Errorf("filePath is required")), nil
	}
	resolvedPath, err := resolvePath(ctx, filePath)
	if err != nil {
		return NewErrorResponse(fmt.Errorf("invalid filePath: %w", err)), nil
	}
	filePath = resolvedPath

	line := 0
	if v, ok := args["line"].(float64); ok {
		line = int(v) - 1
		if line < 0 {
			line = 0
		}
	}
	char := 0
	if v, ok := args["character"].(float64); ok {
		char = int(v) - 1
		if char < 0 {
			char = 0
		}
	}
	query, _ := args["query"].(string)
	newName, _ := args["newName"].(string)
	serverName, _ := args["server"].(string)

	changedFiles, err := parseChangedFiles(ctx, args["changedFiles"])
	if err != nil {
		return NewErrorResponse(err), nil
	}

	srv, err := t.getServer(ctx, filePath, serverName)
	if err != nil {
		return NewErrorResponse(err), nil
	}
	if err := t.notifyChangedFiles(ctx, srv, filePath, serverName, changedFiles); err != nil {
		return NewErrorResponse(fmt.Errorf("notify changed files: %w", err)), nil
	}

	switch operation {
	case "goToDefinition":
		locs, err := srv.Definition(ctx, filePath, line, char)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("definition: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatLocations(locs)), nil

	case "findReferences":
		locs, err := srv.References(ctx, filePath, line, char)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("references: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatLocations(locs)), nil

	case "hover":
		hover, err := srv.Hover(ctx, filePath, line, char)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("hover: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatHover(hover)), nil

	case "documentSymbol":
		symbols, err := srv.DocumentSymbols(ctx, filePath)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("document symbols: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatDocumentSymbols(symbols)), nil

	case "workspaceSymbol":
		if query == "" {
			return NewErrorResponse(fmt.Errorf("query is required for workspaceSymbol")), nil
		}
		symbols, err := srv.WorkspaceSymbol(ctx, query)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("workspace symbol: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatWorkspaceSymbols(symbols)), nil

	case "diagnostics":
		diags, err := srv.Diagnostics(ctx, filePath)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("diagnostics: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatDiagnostics(diags)), nil

	case "codeActions":
		rng := lsp.Range{Start: lsp.Position{Line: line, Character: char}, End: lsp.Position{Line: line, Character: char}}
		actions, err := srv.CodeActions(ctx, filePath, rng, codeActionDiagnostics(ctx, srv, filePath))
		if err != nil {
			return NewErrorResponse(fmt.Errorf("code actions: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatCodeActions(actions)), nil

	case "rename":
		if newName == "" {
			return NewErrorResponse(fmt.Errorf("newName is required for rename")), nil
		}
		edit, err := srv.Rename(ctx, filePath, line, char, newName)
		if err != nil {
			return NewErrorResponse(fmt.Errorf("rename: %w", err)), nil
		}
		return NewTextResponse(lsp.FormatWorkspaceEdit(edit)), nil

	default:
		return NewErrorResponse(fmt.Errorf("unknown operation: %s", operation)), nil
	}
}

// codeActionDiagnostics fetches the file's current diagnostics for the
// codeActions operation: servers such as gopls only offer quick fixes when the
// request context carries the diagnostics to fix. A pull-diagnostics failure
// (e.g. a server without textDocument/diagnostic support) yields nil so
// non-quickfix actions are still offered.
func codeActionDiagnostics(ctx context.Context, srv *lsp.Server, filePath string) []lsp.Diagnostic {
	diags, err := srv.Diagnostics(ctx, filePath)
	if err != nil {
		return nil
	}
	return diags
}

// parseChangedFiles validates the optional changedFiles argument and resolves
// each path through the same workspace jail as filePath. Malformed entries are
// errors, not silent skips, so a mistaken hint cannot invisibly reintroduce
// stale results.
func parseChangedFiles(ctx context.Context, raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var items []string
	switch list := raw.(type) {
	case []string:
		items = list
	case []any:
		for i, entry := range list {
			text, ok := entry.(string)
			if !ok {
				return nil, fmt.Errorf("changedFiles[%d] must be a string", i)
			}
			items = append(items, text)
		}
	default:
		return nil, fmt.Errorf("changedFiles must be an array of strings")
	}
	resolved := make([]string, 0, len(items))
	for i, path := range items {
		if path == "" {
			return nil, fmt.Errorf("changedFiles[%d] must not be empty", i)
		}
		abs, err := resolvePath(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("changedFiles[%d]: %w", i, err)
		}
		resolved = append(resolved, abs)
	}
	return resolved, nil
}

// notifyChangedFiles sends workspace/didChangeWatchedFiles for the hinted
// paths, grouped by routed server. The operation's target server must be
// notified successfully or the call fails. Other running servers whose
// workspace/language matches a hinted path are notified best-effort: a server
// that is not running yet has no stale state (it reads fresh disk state when
// started), and a failed notification there is recovered by that server's own
// resync or restart on its next use. Paths that route to no server (e.g. a
// markdown file) are ignored.
func (t *lspTool) notifyChangedFiles(ctx context.Context, target *lsp.Server, filePath, serverName string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	targetKey, _, err := t.route(filePath, serverName)
	if err != nil {
		return err
	}
	groups := make(map[string][]string)
	for _, path := range paths {
		key, _, err := t.route(path, serverName)
		if err != nil {
			continue
		}
		groups[key] = append(groups[key], path)
	}
	if paths := groups[targetKey]; len(paths) > 0 {
		if err := target.NotifyFilesChanged(ctx, paths); err != nil {
			return err
		}
	}
	delete(groups, targetKey)
	if len(groups) == 0 {
		return nil
	}
	t.mu.Lock()
	others := make(map[string]*lsp.Server, len(groups))
	for key := range groups {
		if srv, ok := t.servers[key]; ok {
			others[key] = srv
		}
	}
	t.mu.Unlock()
	for key, srv := range others {
		if srv.Running() {
			_ = srv.NotifyFilesChanged(ctx, groups[key])
		}
	}
	return nil
}

// getServer returns the routed server, starting one when absent. A cached
// server whose process exited or whose connection died is discarded and
// replaced; the old server is shut down asynchronously so a wedged shutdown
// cannot stall other operations behind t.mu.
func (t *lspTool) getServer(ctx context.Context, filePath, serverName string) (*lsp.Server, error) {
	key, cfg, err := t.route(filePath, serverName)
	if err != nil {
		return nil, err
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if srv, ok := t.servers[key]; ok {
		if srv.Running() {
			return srv, nil
		}
		delete(t.servers, key)
		go func() { _ = srv.Shutdown(context.Background()) }()
	}

	srv := lsp.NewServer(cfg)
	if err := srv.Start(ctx); err != nil {
		return nil, fmt.Errorf("start LSP server (%s): %w", cfg.Command, err)
	}

	t.servers[key] = srv
	return srv, nil
}

// route selects the server key and config for a request without starting a
// server. An explicit serverName selects a named server registered via
// WithLSPServer. Otherwise the language is detected from the file and the
// workspace root is the longest configured root containing the file (falling
// back to rootDir), so files in different workspaces use distinct servers.
// configs/workspaces/namedServers/rootDir are immutable after construction, so
// route needs no lock.
func (t *lspTool) route(filePath, serverName string) (string, lsp.ServerConfig, error) {
	if serverName != "" {
		cfg, ok := t.namedServers[serverName]
		if !ok {
			return "", lsp.ServerConfig{}, fmt.Errorf("no LSP server named %q", serverName)
		}
		if cfg.RootDir == "" {
			cfg.RootDir = t.rootDir
		}
		return "server:" + serverName, cfg, nil
	}

	lang := detectLang(filePath)
	if lang == "" {
		return "", lsp.ServerConfig{}, fmt.Errorf("unsupported file type: %s", filepath.Ext(filePath))
	}
	cfg, ok := t.configs[lang]
	if !ok {
		cfg, ok = defaultLSPConfigs[lang]
	}
	if !ok {
		return "", lsp.ServerConfig{}, fmt.Errorf("no LSP server configured for language: %s", lang)
	}
	root := cfg.RootDir
	if root == "" {
		root = t.workspaceFor(filePath)
	}
	cfg.RootDir = root
	return root + "\x00" + lang, cfg, nil
}

// workspaceFor returns the longest configured workspace root that contains
// filePath, or rootDir when none matches (preserving single-root behavior).
func (t *lspTool) workspaceFor(filePath string) string {
	file := filepath.Clean(filePath)
	candidates := make([]string, 0, len(t.workspaces)+1)
	if t.rootDir != "" {
		candidates = append(candidates, t.rootDir)
	}
	candidates = append(candidates, t.workspaces...)

	best := ""
	bestLen := -1
	for _, root := range candidates {
		if root == "" {
			continue
		}
		clean := filepath.Clean(root)
		if pathWithin(file, clean) && len(clean) > bestLen {
			best, bestLen = clean, len(clean)
		}
	}
	if best == "" {
		if t.rootDir != "" {
			return filepath.Clean(t.rootDir)
		}
		return ""
	}
	return best
}

// pathWithin reports whether file is root itself or lies beneath it. The
// lexical check decides when both paths spell the root the same way; when it
// fails, sameFileWithin retries by filesystem identity so a root addressed
// through a Windows 8.3 short name, different case, or a symlink/junction alias
// still matches. The fallback only adds matches for genuinely identical
// directories, so lexical (POSIX) routing is unchanged.
func pathWithin(file, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, file)
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return true
	}
	return sameFileWithin(file, root)
}

// sameFileWithin reports whether file is root or lies beneath it when the two
// spell the same directory differently. It walks file's ancestors comparing
// os.SameFile identity against root, which resolves Windows 8.3 short vs long
// names, case and separator differences, and symlink/junction aliases on every
// platform. A root that does not exist or is not a directory never matches, so
// uncreated roots keep their purely-lexical behavior.
func sameFileWithin(file, root string) bool {
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return false
	}
	dir := filepath.Clean(file)
	for {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, rootInfo) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func (t *lspTool) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, srv := range t.servers {
		_ = srv.Shutdown(context.Background())
	}
	t.servers = make(map[string]*lsp.Server)
	return nil
}

func detectLang(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		return "go"
	case ".ts", ".tsx", ".js", ".jsx":
		return "typescript"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".c", ".h", ".cpp", ".cc", ".cxx", ".hpp":
		return "cpp"
	default:
		return ""
	}
}

// LSPTool returns a Tool backed by long-lived language-server subprocesses
// (one per workspace/language pair, plus any named servers). Servers survive
// cancellation of the context that started them and stop only on Close: a
// host that creates the tool per request must Close it when done, or every
// request leaks a server process (e.g. gopls). This is a behavior change from
// when servers died with their starting context. LSPTool returns the Tool
// interface, which has no Close method, so closing requires a type assertion:
//
//	t := LSPTool(...)
//	defer t.(interface{ Close() error }).Close()
//
// A server that exits or loses its connection is restarted transparently on
// the next call.
func LSPTool(opts ...LSPOption) Tool {
	t := &lspTool{
		BaseTool: BaseTool{
			ToolName:        "LSP",
			ToolDescription: "Interact with Language Server Protocol servers to get code intelligence (go-to-definition, find-references, hover, symbols, diagnostics, code actions, rename previews). Results reflect only files the server knows about: after editing or creating a file, run diagnostics on that file first to load its latest content and refresh cross-file results (other files' diagnostics and rename previews). For files changed on disk outside this tool, pass their paths in changedFiles so the server is notified before the operation.",
			ToolSchema:      lspSchema,
			ReadOnly:        true,
			ConcurrencySafe: true,
		},
		servers:      make(map[string]*lsp.Server),
		configs:      make(map[string]lsp.ServerConfig),
		namedServers: make(map[string]lsp.ServerConfig),
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

var _ Tool = (*lspTool)(nil)
