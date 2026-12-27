package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
	"codepilot/internal/telemetry"
)

// ErrInvalidToolInput indicates that a caller supplied an unknown tool name,
// invalid arguments, or a disallowed path/range.
var ErrInvalidToolInput = errors.New("invalid tool input")

func invalidToolInput(format string, args ...any) error {
	all := make([]any, 0, len(args)+1)
	all = append(all, ErrInvalidToolInput)
	all = append(all, args...)
	return fmt.Errorf("%w: "+format, all...)
}

const (
	defaultSearchLimit = 5
	maxSearchLimit     = 25
	maxSymbolResults   = 100
	maxReadFileBytes   = 512 * 1024
	maxReadFileLines   = 500
	maxReadOutputBytes = 64 * 1024
	maxReadLineBytes   = 1024 * 1024
)

// ToolParam describes a parameter in a tool's JSON schema.
type ToolParam struct {
	Type        string `json:"type"`
	Description string `json:"description"`
	Required    bool   `json:"required,omitempty"`
}

// ToolDefinition describes a deterministic repository intelligence tool.
type ToolDefinition struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Parameters  map[string]ToolParam `json:"parameters"`
	Handler     func(args map[string]any) (any, error)
}

// CodePilotTools exposes deterministic repository intelligence tools on top of an IndexedRepository.
type CodePilotTools struct {
	repo      *retrieval.IndexedRepository
	retriever *retrieval.HybridEvidenceRetriever
	Metrics   *telemetry.RuntimeMetrics
}

func NewCodePilotTools(repo *retrieval.IndexedRepository) *CodePilotTools {
	if repo == nil {
		return &CodePilotTools{}
	}
	return &CodePilotTools{
		repo:      repo,
		retriever: repo.Retriever(),
	}
}

func validateRepoRelativePath(relPath string) (string, error) {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" {
		return "", invalidToolInput("path must not be empty")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", invalidToolInput("invalid path %q: contains NUL byte", relPath)
	}
	if strings.ContainsRune(trimmed, '\\') {
		return "", invalidToolInput("invalid path %q: backslashes are not allowed", relPath)
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") {
		return "", invalidToolInput("invalid path %q: absolute paths are not allowed", relPath)
	}
	cleanRel := filepath.ToSlash(filepath.Clean(trimmed))
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
		return "", invalidToolInput("invalid path %q: path cannot escape repository root", relPath)
	}
	return cleanRel, nil
}

func isSensitiveRepoPath(cleanRel string) bool {
	lower := strings.ToLower(cleanRel)
	segments := strings.Split(lower, "/")
	for _, seg := range segments {
		if seg == ".git" || seg == ".ssh" {
			return true
		}
	}
	base := segments[len(segments)-1]
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	if strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") {
		return true
	}
	if strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".p12") {
		return true
	}
	return false
}

func rejectUnknownArgs(args map[string]any, allowed ...string) error {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allowedSet[k] = struct{}{}
	}
	for k := range args {
		if _, ok := allowedSet[k]; !ok {
			return invalidToolInput("unexpected argument %q", k)
		}
	}
	return nil
}

func requireStringArg(args map[string]any, key string) (string, error) {
	raw, exists := args[key]
	if !exists {
		return "", invalidToolInput("missing required argument %q", key)
	}
	val, ok := raw.(string)
	if !ok {
		return "", invalidToolInput("argument %q must be a string", key)
	}
	if strings.TrimSpace(val) == "" {
		return "", invalidToolInput("argument %q must not be empty", key)
	}
	return val, nil
}

func optionalStringArg(args map[string]any, key string) (string, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", nil
	}
	val, ok := raw.(string)
	if !ok {
		return "", invalidToolInput("argument %q must be a string", key)
	}
	return val, nil
}

func optionalIntArg(args map[string]any, key string, defaultVal, minVal, maxVal int) (int, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return defaultVal, nil
	}
	val, ok := raw.(float64)
	if !ok {
		return 0, invalidToolInput("argument %q must be an integer", key)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || math.Trunc(val) != val {
		return 0, invalidToolInput("argument %q must be a finite integer", key)
	}
	if val < math.MinInt32 || val > math.MaxInt32 {
		return 0, invalidToolInput("argument %q is out of range", key)
	}
	n := int(val)
	if n < minVal {
		return 0, invalidToolInput("argument %q must be >= %d", key, minVal)
	}
	if maxVal > 0 && n > maxVal {
		return 0, invalidToolInput("argument %q must be <= %d", key, maxVal)
	}
	return n, nil
}

// ToolSearchResult represents a search result formatted for tool consumers.
type ToolSearchResult struct {
	SourceFile string            `json:"source_file"`
	StartLine  int               `json:"start_line"`
	EndLine    int               `json:"end_line"`
	Kind       indexer.ChunkKind `json:"kind"`
	Name       string            `json:"name"`
	ParentName string            `json:"parent_name,omitempty"`
	Score      float64           `json:"score"`
	Text       string            `json:"text"`
}

// FileLineRange represents lines extracted from a file.
type FileLineRange struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Content   string `json:"content"`
}

// SymbolReference contains location and metadata of a symbol or chunk.
type SymbolReference struct {
	SourceFile string            `json:"source_file"`
	StartLine  int               `json:"start_line"`
	EndLine    int               `json:"end_line"`
	Kind       indexer.ChunkKind `json:"kind"`
	Name       string            `json:"name"`
	ParentName string            `json:"parent_name,omitempty"`
}

// SearchCode performs hybrid (semantic + lexical + RRF) search for relevant code.
func (t *CodePilotTools) SearchCode(query string, limit int) ([]ToolSearchResult, error) {
	if t == nil || t.retriever == nil {
		return nil, fmt.Errorf("search tool is not initialized")
	}
	if strings.TrimSpace(query) == "" {
		return nil, invalidToolInput("search query must not be empty")
	}
	if limit < 0 {
		return nil, invalidToolInput("limit must be >= 0")
	}
	if limit == 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	candidates, err := t.retriever.Retrieve(query)
	if err != nil {
		return nil, fmt.Errorf("retrieve code: %w", err)
	}
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	results := make([]ToolSearchResult, len(candidates))
	for i, c := range candidates {
		results[i] = ToolSearchResult{
			SourceFile: c.Chunk.SourceFile,
			StartLine:  c.Chunk.StartLine,
			EndLine:    c.Chunk.EndLine,
			Kind:       c.Chunk.Kind,
			Name:       c.Chunk.Name,
			ParentName: c.Chunk.ParentName,
			Score:      c.Score,
			Text:       c.Chunk.Text,
		}
	}
	return results, nil
}

// ReadFile reads lines from an indexed, non-sensitive regular repository file
// safely using os.OpenRoot to prevent path traversal and symlink escapes.
// When no lines are returned (for example, startLine is beyond EOF), EndLine is 0.
func (t *CodePilotTools) ReadFile(relPath string, startLine, endLine int) (*FileLineRange, error) {
	if t == nil || t.repo == nil {
		return nil, fmt.Errorf("read_file tool is not initialized")
	}
	cleanRel, err := validateRepoRelativePath(relPath)
	if err != nil {
		return nil, err
	}
	if isSensitiveRepoPath(cleanRel) {
		return nil, invalidToolInput("access to sensitive path %q is denied", cleanRel)
	}
	if _, indexed := t.repo.Manifest.Files[cleanRel]; !indexed {
		return nil, invalidToolInput("file %q is not in the repository index", cleanRel)
	}
	if startLine < 0 {
		return nil, invalidToolInput("start_line must be >= 1")
	}
	if startLine == 0 {
		startLine = 1
	}
	if endLine < 0 {
		return nil, invalidToolInput("end_line must be >= 0")
	}
	if endLine > 0 && endLine < startLine {
		return nil, invalidToolInput("end_line (%d) must be >= start_line (%d)", endLine, startLine)
	}

	rootFS, err := os.OpenRoot(t.repo.Root)
	if err != nil {
		return nil, fmt.Errorf("open repository root: %w", err)
	}
	defer rootFS.Close()

	// Stat before Open so FIFOs/devices/sockets are rejected without blocking in open(2).
	preInfo, err := rootFS.Stat(filepath.FromSlash(cleanRel))
	if err != nil {
		return nil, fmt.Errorf("stat file %q: %w", cleanRel, err)
	}
	if !preInfo.Mode().IsRegular() {
		return nil, invalidToolInput("path %q is not a regular file", cleanRel)
	}

	file, err := rootFS.Open(filepath.FromSlash(cleanRel))
	if err != nil {
		return nil, fmt.Errorf("open file %q: %w", cleanRel, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat file %q: %w", cleanRel, err)
	}
	if !info.Mode().IsRegular() {
		return nil, invalidToolInput("path %q is not a regular file", cleanRel)
	}
	if info.Size() > maxReadFileBytes {
		return nil, invalidToolInput("file %q exceeds maximum readable size of %d bytes", cleanRel, maxReadFileBytes)
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), maxReadLineBytes)
	var lines []string
	currentLine := 0
	outputBytes := 0
	for scanner.Scan() {
		currentLine++
		if currentLine < startLine {
			continue
		}
		if endLine > 0 && currentLine > endLine {
			currentLine--
			break
		}
		formatted := fmt.Sprintf("%4d | %s", currentLine, scanner.Text())
		if len(lines) >= maxReadFileLines || outputBytes+len(formatted)+1 > maxReadOutputBytes {
			break
		}
		lines = append(lines, formatted)
		outputBytes += len(formatted) + 1
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read file %q: %w", cleanRel, err)
	}

	actualEnd := 0
	if len(lines) > 0 {
		actualEnd = startLine - 1 + len(lines)
	}
	return &FileLineRange{
		Path:      cleanRel,
		StartLine: startLine,
		EndLine:   actualEnd,
		Content:   strings.Join(lines, "\n"),
	}, nil
}

// ListFiles lists indexed files in the repository.
func (t *CodePilotTools) ListFiles(prefix string) ([]string, error) {
	if t == nil || t.repo == nil {
		return nil, fmt.Errorf("list_files tool is not initialized")
	}
	var matches []string
	cleanPrefix := ""
	if strings.TrimSpace(prefix) != "" {
		validated, err := validateRepoRelativePath(prefix)
		if err != nil {
			if strings.TrimSpace(prefix) != "." {
				return nil, err
			}
		} else {
			cleanPrefix = validated
		}
	}
	for path := range t.repo.Manifest.Files {
		if cleanPrefix == "" || strings.HasPrefix(path, cleanPrefix) {
			matches = append(matches, path)
		}
	}
	sort.Strings(matches)
	return matches, nil
}

// FindSymbol finds functions, methods, or structs matching the given symbol name.
// Results are capped at maxSymbolResults.
func (t *CodePilotTools) FindSymbol(name string) ([]SymbolReference, error) {
	if t == nil || t.repo == nil {
		return nil, fmt.Errorf("find_symbol tool is not initialized")
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, invalidToolInput("symbol name must not be empty")
	}
	var exact []SymbolReference
	var fuzzy []SymbolReference
	lower := strings.ToLower(trimmed)
	for _, chunk := range t.repo.Chunks {
		ref := SymbolReference{
			SourceFile: chunk.SourceFile,
			StartLine:  chunk.StartLine,
			EndLine:    chunk.EndLine,
			Kind:       chunk.Kind,
			Name:       chunk.Name,
			ParentName: chunk.ParentName,
		}
		if chunk.Name == trimmed {
			exact = append(exact, ref)
		} else if strings.EqualFold(chunk.Name, trimmed) || strings.Contains(strings.ToLower(chunk.Name), lower) {
			fuzzy = append(fuzzy, ref)
		}
	}
	if len(exact) > 0 {
		if len(exact) > maxSymbolResults {
			exact = exact[:maxSymbolResults]
		}
		return exact, nil
	}
	if len(fuzzy) > maxSymbolResults {
		fuzzy = fuzzy[:maxSymbolResults]
	}
	return fuzzy, nil
}

// FindCallers finds functions or methods that call the specified function.
// Results are capped at maxSymbolResults.
func (t *CodePilotTools) FindCallers(functionName string) ([]SymbolReference, error) {
	if t == nil || t.repo == nil || t.repo.Graph == nil {
		return nil, fmt.Errorf("find_callers tool is not initialized")
	}
	trimmed := strings.TrimSpace(functionName)
	if trimmed == "" {
		return nil, invalidToolInput("function name must not be empty")
	}
	var targetChunkIDs []int
	for _, chunk := range t.repo.Chunks {
		if chunk.Name == trimmed && (chunk.Kind == indexer.ChunkKindFunction || chunk.Kind == indexer.ChunkKindMethod) {
			targetChunkIDs = append(targetChunkIDs, chunk.ID)
		}
	}
	if len(targetChunkIDs) == 0 {
		return nil, nil
	}

	seen := make(map[int]bool)
	var callers []SymbolReference
	for _, targetID := range targetChunkIDs {
		callerChunks := t.repo.Graph.FindCallers(targetID)
		for _, callerChunk := range callerChunks {
			if seen[callerChunk.ID] {
				continue
			}
			seen[callerChunk.ID] = true
			callers = append(callers, SymbolReference{
				SourceFile: callerChunk.SourceFile,
				StartLine:  callerChunk.StartLine,
				EndLine:    callerChunk.EndLine,
				Kind:       callerChunk.Kind,
				Name:       callerChunk.Name,
				ParentName: callerChunk.ParentName,
			})
			if len(callers) >= maxSymbolResults {
				return callers, nil
			}
		}
	}
	return callers, nil
}

// FindCallees finds functions or methods called by the specified function.
// Results are capped at maxSymbolResults.
func (t *CodePilotTools) FindCallees(functionName string) ([]SymbolReference, error) {
	if t == nil || t.repo == nil || t.repo.Graph == nil {
		return nil, fmt.Errorf("find_callees tool is not initialized")
	}
	trimmed := strings.TrimSpace(functionName)
	if trimmed == "" {
		return nil, invalidToolInput("function name must not be empty")
	}
	var sourceChunkIDs []int
	for _, chunk := range t.repo.Chunks {
		if chunk.Name == trimmed && (chunk.Kind == indexer.ChunkKindFunction || chunk.Kind == indexer.ChunkKindMethod) {
			sourceChunkIDs = append(sourceChunkIDs, chunk.ID)
		}
	}
	if len(sourceChunkIDs) == 0 {
		return nil, nil
	}

	seen := make(map[int]bool)
	var callees []SymbolReference
	for _, sourceID := range sourceChunkIDs {
		calleeChunks := t.repo.Graph.FindCallees(sourceID)
		for _, calleeChunk := range calleeChunks {
			if seen[calleeChunk.ID] {
				continue
			}
			seen[calleeChunk.ID] = true
			callees = append(callees, SymbolReference{
				SourceFile: calleeChunk.SourceFile,
				StartLine:  calleeChunk.StartLine,
				EndLine:    calleeChunk.EndLine,
				Kind:       calleeChunk.Kind,
				Name:       calleeChunk.Name,
				ParentName: calleeChunk.ParentName,
			})
			if len(callees) >= maxSymbolResults {
				return callees, nil
			}
		}
	}
	return callees, nil
}

// GetFileOutline returns all structs, methods, and functions declared in a source file.
func (t *CodePilotTools) GetFileOutline(relPath string) ([]SymbolReference, error) {
	if t == nil || t.repo == nil {
		return nil, fmt.Errorf("get_file_outline tool is not initialized")
	}
	cleanRel, err := validateRepoRelativePath(relPath)
	if err != nil {
		return nil, err
	}
	var symbols []SymbolReference
	for _, chunk := range t.repo.Chunks {
		if chunk.SourceFile == cleanRel {
			symbols = append(symbols, SymbolReference{
				SourceFile: chunk.SourceFile,
				StartLine:  chunk.StartLine,
				EndLine:    chunk.EndLine,
				Kind:       chunk.Kind,
				Name:       chunk.Name,
				ParentName: chunk.ParentName,
			})
		}
	}
	sort.Slice(symbols, func(i, j int) bool {
		return symbols[i].StartLine < symbols[j].StartLine
	})
	return symbols, nil
}

// Definitions returns the schema definitions for all tools supported by CodePilot.
func (t *CodePilotTools) Definitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "search_code",
			Description: "Search code semantically and lexically using hybrid retrieval and RRF ranking.",
			Parameters: map[string]ToolParam{
				"query": {Type: "string", Description: "Natural language query or code symbol to find.", Required: true},
				"limit": {Type: "integer", Description: "Maximum number of results to return (default 5, min 1, max 25)."},
			},
			Handler: func(args map[string]any) (any, error) {
				if err := rejectUnknownArgs(args, "query", "limit"); err != nil {
					return nil, err
				}
				q, err := requireStringArg(args, "query")
				if err != nil {
					return nil, err
				}
				limit, err := optionalIntArg(args, "limit", defaultSearchLimit, 1, maxSearchLimit)
				if err != nil {
					return nil, err
				}
				return t.SearchCode(q, limit)
			},
		},
		{
			Name:        "read_file",
			Description: "Read lines from an indexed file in the repository.",
			Parameters: map[string]ToolParam{
				"path":       {Type: "string", Description: "Relative path of the file to read.", Required: true},
				"start_line": {Type: "integer", Description: "1-indexed starting line number (default 1, min 1)."},
				"end_line":   {Type: "integer", Description: "1-indexed ending line number (default 0 for EOF)."},
			},
			Handler: func(args map[string]any) (any, error) {
				if err := rejectUnknownArgs(args, "path", "start_line", "end_line"); err != nil {
					return nil, err
				}
				p, err := requireStringArg(args, "path")
				if err != nil {
					return nil, err
				}
				start, err := optionalIntArg(args, "start_line", 1, 1, 0)
				if err != nil {
					return nil, err
				}
				end, err := optionalIntArg(args, "end_line", 0, 0, 0)
				if err != nil {
					return nil, err
				}
				return t.ReadFile(p, start, end)
			},
		},
		{
			Name:        "list_files",
			Description: "List files tracked in the repository index, optionally under a directory prefix.",
			Parameters: map[string]ToolParam{
				"prefix": {Type: "string", Description: "Optional directory prefix to filter files."},
			},
			Handler: func(args map[string]any) (any, error) {
				if err := rejectUnknownArgs(args, "prefix"); err != nil {
					return nil, err
				}
				prefix, err := optionalStringArg(args, "prefix")
				if err != nil {
					return nil, err
				}
				return t.ListFiles(prefix)
			},
		},
		{
			Name:        "find_symbol",
			Description: "Find declarations of a function, method, or struct by name.",
			Parameters: map[string]ToolParam{
				"name": {Type: "string", Description: "Name of the symbol to find.", Required: true},
			},
			Handler: func(args map[string]any) (any, error) {
				if err := rejectUnknownArgs(args, "name"); err != nil {
					return nil, err
				}
				name, err := requireStringArg(args, "name")
				if err != nil {
					return nil, err
				}
				return t.FindSymbol(name)
			},
		},
		{
			Name:        "find_callers",
			Description: "Find functions and methods in the repository that call the specified function.",
			Parameters: map[string]ToolParam{
				"function_name": {Type: "string", Description: "Name of the callee function.", Required: true},
			},
			Handler: func(args map[string]any) (any, error) {
				if err := rejectUnknownArgs(args, "function_name"); err != nil {
					return nil, err
				}
				fn, err := requireStringArg(args, "function_name")
				if err != nil {
					return nil, err
				}
				return t.FindCallers(fn)
			},
		},
		{
			Name:        "find_callees",
			Description: "Find functions and methods in the repository called by the specified function.",
			Parameters: map[string]ToolParam{
				"function_name": {Type: "string", Description: "Name of the caller function.", Required: true},
			},
			Handler: func(args map[string]any) (any, error) {
				if err := rejectUnknownArgs(args, "function_name"); err != nil {
					return nil, err
				}
				fn, err := requireStringArg(args, "function_name")
				if err != nil {
					return nil, err
				}
				return t.FindCallees(fn)
			},
		},
		{
			Name:        "get_file_outline",
			Description: "Get the declared structs, functions, and methods in a source file.",
			Parameters: map[string]ToolParam{
				"path": {Type: "string", Description: "Relative path of the source file.", Required: true},
			},
			Handler: func(args map[string]any) (any, error) {
				if err := rejectUnknownArgs(args, "path"); err != nil {
					return nil, err
				}
				p, err := requireStringArg(args, "path")
				if err != nil {
					return nil, err
				}
				return t.GetFileOutline(p)
			},
		},
	}
}

// ExecuteTool finds a registered tool by name and executes it with provided arguments.
func (t *CodePilotTools) ExecuteTool(name string, args map[string]any) (output string, err error) {
	if t == nil {
		return "", fmt.Errorf("tools must not be nil")
	}
	start := time.Now()
	defer func() {
		t.Metrics.RecordToolCall(time.Since(start), err)
	}()
	for _, def := range t.Definitions() {
		if def.Name == name {
			res, callErr := def.Handler(args)
			if callErr != nil {
				return "", callErr
			}
			data, marshalErr := json.MarshalIndent(res, "", "  ")
			if marshalErr != nil {
				return "", fmt.Errorf("marshal tool result for %q: %w", name, marshalErr)
			}
			return string(data), nil
		}
	}
	return "", invalidToolInput("unknown tool %q", name)
}
