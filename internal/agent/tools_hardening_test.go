package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
)

func TestToolsHardening_ManifestAllowlistUnconditional(t *testing.T) {
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "unindexed.txt"), []byte("secret notes"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "indexed.go"), []byte("package main\nfunc Ok() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// Empty manifest (nil and initialized empty map) must authorize zero files.
	for _, tc := range []struct {
		name  string
		files map[string]indexer.ManifestFile
	}{
		{"nil manifest map", nil},
		{"empty manifest map", map[string]indexer.ManifestFile{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := &CodePilotTools{
				repo: &retrieval.IndexedRepository{
					Root:     rootDir,
					Manifest: indexer.RepositoryManifest{Files: tc.files},
				},
			}
			if _, err := tools.ReadFile("unindexed.txt", 1, 10); err == nil {
				t.Errorf("ReadFile() allowed unindexed.txt under %s", tc.name)
			}
			if _, err := tools.ReadFile("indexed.go", 1, 10); err == nil {
				t.Errorf("ReadFile() allowed indexed.go under %s", tc.name)
			}
		})
	}

	// Populated manifest allows indexed.go and rejects unindexed.txt.
	tools := &CodePilotTools{
		repo: &retrieval.IndexedRepository{
			Root: rootDir,
			Manifest: indexer.RepositoryManifest{
				Files: map[string]indexer.ManifestFile{
					"indexed.go": {SHA256: strings.Repeat("a", 64)},
				},
			},
		},
	}
	if _, err := tools.ReadFile("indexed.go", 1, 5); err != nil {
		t.Errorf("ReadFile(indexed.go) error = %v, want nil", err)
	}
	if _, err := tools.ReadFile("unindexed.txt", 1, 5); err == nil {
		t.Errorf("ReadFile(unindexed.txt) error = nil, want denial")
	}
}

func TestToolsHardening_FindNilGuardsAndResultCaps(t *testing.T) {
	var nilTools *CodePilotTools
	zeroTools := &CodePilotTools{}
	noGraphTools := &CodePilotTools{
		repo: &retrieval.IndexedRepository{
			Chunks: []indexer.CodeChunk{{ID: 1, Name: "Foo", Kind: indexer.ChunkKindFunction}},
		},
	}

	for _, tc := range []struct {
		name  string
		tools *CodePilotTools
	}{
		{"nil receiver", nilTools},
		{"zero value", zeroTools},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.tools.FindSymbol("Foo"); err == nil {
				t.Error("FindSymbol() expected error")
			}
			if _, err := tc.tools.FindCallers("Foo"); err == nil {
				t.Error("FindCallers() expected error")
			}
			if _, err := tc.tools.FindCallees("Foo"); err == nil {
				t.Error("FindCallees() expected error")
			}
		})
	}

	if _, err := noGraphTools.FindCallers("Foo"); err == nil {
		t.Error("FindCallers() with nil Graph expected error")
	}
	if _, err := noGraphTools.FindCallees("Foo"); err == nil {
		t.Error("FindCallees() with nil Graph expected error")
	}

	// Build a repo with > maxSymbolResults symbols matching "Handler".
	total := maxSymbolResults + 25
	chunks := make([]indexer.CodeChunk, total)
	for i := range chunks {
		chunks[i] = indexer.CodeChunk{
			ID:         i + 1,
			SourceFile: fmt.Sprintf("f_%d.go", i),
			Kind:       indexer.ChunkKindFunction,
			Name:       fmt.Sprintf("Handler%03d", i),
		}
	}
	capTools := &CodePilotTools{repo: &retrieval.IndexedRepository{Chunks: chunks}}
	syms, err := capTools.FindSymbol("Handler")
	if err != nil {
		t.Fatalf("FindSymbol() error = %v", err)
	}
	if len(syms) != maxSymbolResults {
		t.Fatalf("FindSymbol() returned %d results, want cap %d", len(syms), maxSymbolResults)
	}

	// Direct truncation + deduplication tests for FindCallers and FindCallees.
	graphDir := t.TempDir()
	const count = maxSymbolResults + 20
	var src strings.Builder
	src.WriteString("package main\n\nfunc Target() {}\n")
	for i := 0; i < count; i++ {
		fmt.Fprintf(&src, "func Caller%03d() { Target(); Target() }\n", i)
		fmt.Fprintf(&src, "func Callee%03d() {}\n", i)
	}
	src.WriteString("func Hub() {\n")
	for i := 0; i < count; i++ {
		fmt.Fprintf(&src, "\tCallee%03d()\n\tCallee%03d()\n", i, i)
	}
	src.WriteString("}\n")

	graphFile := filepath.Join(graphDir, "graph.go")
	if err := os.WriteFile(graphFile, []byte(src.String()), 0o600); err != nil {
		t.Fatalf("WriteFile(graph.go) error = %v", err)
	}
	parsedChunks, err := (&indexer.CodeChunker{}).Chunk("graph.go", src.String())
	if err != nil {
		t.Fatalf("Chunk(graph.go) error = %v", err)
	}
	graph, err := retrieval.BuildCodeRelationshipGraph(graphDir, parsedChunks)
	if err != nil {
		t.Fatalf("BuildCodeRelationshipGraph() error = %v", err)
	}
	graphTools := &CodePilotTools{
		repo: &retrieval.IndexedRepository{
			Root:   graphDir,
			Chunks: parsedChunks,
			Graph:  graph,
		},
	}

	callers, err := graphTools.FindCallers("Target")
	if err != nil {
		t.Fatalf("FindCallers() error = %v", err)
	}
	if len(callers) != maxSymbolResults {
		t.Fatalf("FindCallers() returned %d results, want cap %d", len(callers), maxSymbolResults)
	}
	seenCaller := make(map[string]bool)
	for _, ref := range callers {
		if seenCaller[ref.Name] {
			t.Fatalf("duplicate caller %q returned", ref.Name)
		}
		seenCaller[ref.Name] = true
	}

	callees, err := graphTools.FindCallees("Hub")
	if err != nil {
		t.Fatalf("FindCallees() error = %v", err)
	}
	if len(callees) != maxSymbolResults {
		t.Fatalf("FindCallees() returned %d results, want cap %d", len(callees), maxSymbolResults)
	}
	seenCallee := make(map[string]bool)
	for _, ref := range callees {
		if seenCallee[ref.Name] {
			t.Fatalf("duplicate callee %q returned", ref.Name)
		}
		seenCallee[ref.Name] = true
	}
}

func TestToolsHardening_IntegerBoundariesAndEmptyReadRange(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)

	// Boundary checks via ExecuteTool JSON argument handlers.
	cases := []struct {
		name    string
		tool    string
		args    map[string]any
		wantErr bool
	}{
		{"limit omitted uses default", "search_code", map[string]any{"query": "auth"}, false},
		{"limit zero rejected", "search_code", map[string]any{"query": "auth", "limit": float64(0)}, true},
		{"limit negative rejected", "search_code", map[string]any{"query": "auth", "limit": float64(-1)}, true},
		{"limit min=1 accepted", "search_code", map[string]any{"query": "auth", "limit": float64(1)}, false},
		{"limit max accepted", "search_code", map[string]any{"query": "auth", "limit": float64(maxSearchLimit)}, false},
		{"limit above max rejected", "search_code", map[string]any{"query": "auth", "limit": float64(maxSearchLimit + 1)}, true},
		{"start_line omitted uses default", "read_file", map[string]any{"path": "auth.go"}, false},
		{"start_line zero rejected", "read_file", map[string]any{"path": "auth.go", "start_line": float64(0)}, true},
		{"start_line negative rejected", "read_file", map[string]any{"path": "auth.go", "start_line": float64(-3)}, true},
		{"start_line min=1 accepted", "read_file", map[string]any{"path": "auth.go", "start_line": float64(1)}, false},
		{"end_line zero (EOF) accepted", "read_file", map[string]any{"path": "auth.go", "end_line": float64(0)}, false},
		{"end_line negative rejected", "read_file", map[string]any{"path": "auth.go", "end_line": float64(-1)}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tools.ExecuteTool(tc.tool, tc.args)
			if tc.wantErr && err == nil {
				t.Errorf("ExecuteTool(%s, %v) error = nil, want error", tc.tool, tc.args)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("ExecuteTool(%s, %v) unexpected error = %v", tc.tool, tc.args, err)
			}
		})
	}

	// Direct Go call with negative start_line / limit must error.
	if _, err := tools.ReadFile("auth.go", -1, 0); err == nil {
		t.Error("ReadFile() accepted negative startLine")
	}
	if _, err := tools.SearchCode("auth", -5); err == nil {
		t.Error("SearchCode() accepted negative limit")
	}

	// start_line beyond EOF must return consistent empty range (EndLine = 0, Content = "").
	got, err := tools.ReadFile("auth.go", 100, 0)
	if err != nil {
		t.Fatalf("ReadFile(beyond EOF) error = %v", err)
	}
	if got.StartLine != 100 || got.EndLine != 0 || got.Content != "" {
		t.Fatalf("ReadFile(beyond EOF) = %+v, want StartLine=100 EndLine=0 Content=''", got)
	}
}
