package benchmarks

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
)

// deterministicMockEmbedder returns normalized vectors of configured dimension
// derived from text length and byte sum so cosine similarity exercises real math
// without external Ollama calls.
type deterministicMockEmbedder struct {
	dim   int
	calls atomic.Int64
}

func (e *deterministicMockEmbedder) Embed(text string) ([]float64, error) {
	e.calls.Add(1)
	vec := make([]float64, e.dim)
	var sum int
	for i := 0; i < len(text); i++ {
		sum += int(text[i])
	}
	norm := 0.0
	for i := range vec {
		v := float64(((sum + i*31 + len(text)*7) % 97) - 48)
		vec[i] = v
		norm += v * v
	}
	if norm == 0 {
		vec[0] = 1
		return vec, nil
	}
	inv := 1.0 / math.Sqrt(norm)
	for i := range vec {
		vec[i] *= inv
	}
	return vec, nil
}

func generateSizedRepo(tb testing.TB, rootDir string, fileCount int) {
	tb.Helper()
	const filesPerPkg = 10
	for i := 0; i < fileCount; i++ {
		pkg := fmt.Sprintf("pkg%02d", i/filesPerPkg)
		dir := filepath.Join(rootDir, pkg)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			tb.Fatalf("MkdirAll(%s) error = %v", dir, err)
		}
		path := filepath.Join(dir, fmt.Sprintf("service_%03d.go", i))
		content := fmt.Sprintf(`package %s

type Service%03d struct {
	ID   int
	Name string
}

func (s *Service%03d) HandleRequest%03d(query string) bool {
	return len(query) > 0 && s.ID >= 0
}

func (s *Service%03d) Validate%03d() error {
	return nil
}

func Helper%03d(input string) string {
	return input
}
`, pkg, i, i, i, i, i, i)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			tb.Fatalf("WriteFile(%s) error = %v", path, err)
		}
	}
}

func findRepoRoot(tb testing.TB) string {
	tb.Helper()
	wd, err := os.Getwd()
	if err != nil {
		tb.Fatalf("Getwd() error = %v", err)
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			tb.Fatalf("could not locate repository root from %q", wd)
		}
		dir = parent
	}
}

func measureIndexDiskBytes(repoDir string) (totalBytes, metaBytes int64) {
	if fi, err := os.Stat(filepath.Join(repoDir, "index.json")); err == nil {
		metaBytes = fi.Size()
		totalBytes += fi.Size()
	}
	if matches, err := filepath.Glob(filepath.Join(repoDir, "vectors.*.bin")); err == nil {
		for _, path := range matches {
			if fi, statErr := os.Stat(path); statErr == nil {
				totalBytes += fi.Size()
			}
		}
	}
	return totalBytes, metaBytes
}

// BenchmarkG34_ColdVsIncrementalIndexing measures cold indexing, zero-work
// incremental indexing, and 1-file-modified incremental indexing across
// synthetic Go repository sizes (mock embedder, dim=4096 matching default config).
func BenchmarkG34_ColdVsIncrementalIndexing(b *testing.B) {
	ctx := context.Background()
	sizes := []int{50, 200, 500}

	for _, fileCount := range sizes {
		b.Run(fmt.Sprintf("files=%d/cold", fileCount), func(b *testing.B) {
			rootDir := b.TempDir()
			generateSizedRepo(b, rootDir, fileCount)
			embedder := &deterministicMockEmbedder{dim: 4096}
			cfg := indexer.DefaultIndexConfig()
			b.ReportAllocs()

			var totalChunks int64
			var lastDiskBytes, lastMetaBytes int64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				storeDir := b.TempDir()
				store, err := indexer.NewFilesystemIndexStore(storeDir)
				if err != nil {
					b.Fatalf("NewFilesystemIndexStore() error = %v", err)
				}
				idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: embedder, Store: store}
				state, err := idx.Index(ctx, rootDir)
				if err != nil {
					b.Fatalf("cold Index() error = %v", err)
				}
				totalChunks += int64(len(state.Chunks))
				if repoID, idErr := indexer.CanonicalRepositoryID(rootDir); idErr == nil {
					lastDiskBytes, lastMetaBytes = measureIndexDiskBytes(filepath.Join(storeDir, repoID))
				}
			}
			b.StopTimer()
			sec := b.Elapsed().Seconds()
			if sec > 0 {
				b.ReportMetric(float64(fileCount*b.N)/sec, "files/s")
				b.ReportMetric(float64(totalChunks)/sec, "chunks/s")
			}
			b.ReportMetric(float64(lastDiskBytes)/(1024*1024), "index_MiB")
			b.ReportMetric(float64(lastMetaBytes)/(1024*1024), "meta_MiB")
		})

		b.Run(fmt.Sprintf("files=%d/incremental_unchanged", fileCount), func(b *testing.B) {
			rootDir := b.TempDir()
			generateSizedRepo(b, rootDir, fileCount)
			storeDir := b.TempDir()
			store, err := indexer.NewFilesystemIndexStore(storeDir)
			if err != nil {
				b.Fatalf("NewFilesystemIndexStore() error = %v", err)
			}
			embedder := &deterministicMockEmbedder{dim: 4096}
			idx := &indexer.IncrementalIndexer{Config: indexer.DefaultIndexConfig(), Embedder: embedder, Store: store}
			if _, err := idx.Index(ctx, rootDir); err != nil {
				b.Fatalf("setup Index() error = %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := idx.Index(ctx, rootDir); err != nil {
					b.Fatalf("unchanged Index() error = %v", err)
				}
			}
		})

		b.Run(fmt.Sprintf("files=%d/incremental_1_file_modified", fileCount), func(b *testing.B) {
			rootDir := b.TempDir()
			generateSizedRepo(b, rootDir, fileCount)
			storeDir := b.TempDir()
			store, err := indexer.NewFilesystemIndexStore(storeDir)
			if err != nil {
				b.Fatalf("NewFilesystemIndexStore() error = %v", err)
			}
			embedder := &deterministicMockEmbedder{dim: 4096}
			idx := &indexer.IncrementalIndexer{Config: indexer.DefaultIndexConfig(), Embedder: embedder, Store: store}
			if _, err := idx.Index(ctx, rootDir); err != nil {
				b.Fatalf("setup Index() error = %v", err)
			}
			target := filepath.Join(rootDir, "pkg00", "service_000.go")
			baseTime := time.Now().Add(time.Minute)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				content := fmt.Sprintf(`package pkg00

type Service000 struct {
	ID   int
	Name string
}

func (s *Service000) HandleRequest000(query string) bool {
	return len(query) > %d && s.ID >= 0
}

func (s *Service000) Validate000() error {
	return nil
}

func Helper000(input string) string {
	return input
}
`, i)
				if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
					b.Fatalf("WriteFile() error = %v", err)
				}
				mt := baseTime.Add(time.Duration(i+1) * time.Second)
				if err := os.Chtimes(target, mt, mt); err != nil {
					b.Fatalf("Chtimes() error = %v", err)
				}
				if _, err := idx.Index(ctx, rootDir); err != nil {
					b.Fatalf("incremental Index() error = %v", err)
				}
			}
		})
	}
}

// BenchmarkG34_RealRepoColdIndex indexes the CodePilot repository itself using
// a deterministic mock embedder (dim=4096) to capture real Go AST/source sizes.
func BenchmarkG34_RealRepoColdIndex(b *testing.B) {
	ctx := context.Background()
	repoRoot := findRepoRoot(b)
	cfg := indexer.DefaultIndexConfig()
	cfg.ExcludedDirectories = []string{".git", "vendor", "web"}
	embedder := &deterministicMockEmbedder{dim: 4096}

	b.ReportAllocs()
	var files, chunks int
	var indexBytes, metaBytes int64
	var heapLive uint64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		storeDir := b.TempDir()
		store, err := indexer.NewFilesystemIndexStore(storeDir)
		if err != nil {
			b.Fatalf("NewFilesystemIndexStore() error = %v", err)
		}
		idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: embedder, Store: store}
		state, err := idx.Index(ctx, repoRoot)
		if err != nil {
			b.Fatalf("real repo Index() error = %v", err)
		}
		files = state.Stats.FilesScanned
		chunks = len(state.Chunks)
		if repoID, idErr := indexer.CanonicalRepositoryID(repoRoot); idErr == nil {
			indexBytes, metaBytes = measureIndexDiskBytes(filepath.Join(storeDir, repoID))
		}
		var ms runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&ms)
		heapLive = ms.HeapAlloc
	}
	b.StopTimer()
	b.ReportMetric(float64(files), "files")
	b.ReportMetric(float64(chunks), "chunks")
	b.ReportMetric(float64(indexBytes)/(1024*1024), "index_MiB")
	b.ReportMetric(float64(metaBytes)/(1024*1024), "meta_MiB")
	b.ReportMetric(float64(heapLive)/(1024*1024), "heap_MiB")
}

// BenchmarkG34_Retrieval measures semantic, lexical, and hybrid retrieval
// separately on a 200-file (800-chunk) synthetic repository (mock embedder, dim=4096).
func BenchmarkG34_Retrieval(b *testing.B) {
	ctx := context.Background()
	rootDir := b.TempDir()
	generateSizedRepo(b, rootDir, 200)
	storeDir := b.TempDir()
	store, err := indexer.NewFilesystemIndexStore(storeDir)
	if err != nil {
		b.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	embedder := &deterministicMockEmbedder{dim: 4096}
	idx := &indexer.IncrementalIndexer{Config: indexer.DefaultIndexConfig(), Embedder: embedder, Store: store}
	state, err := idx.Index(ctx, rootDir)
	if err != nil {
		b.Fatalf("Index() error = %v", err)
	}
	repo, err := retrieval.NewIndexedRepository(state, embedder)
	if err != nil {
		b.Fatalf("NewIndexedRepository() error = %v", err)
	}
	retriever := repo.Retriever()
	lexScorer := &retrieval.LexicalScorer{Tokenizer: retrieval.CodeAwareTokenizer{}, Index: repo.Lexical}
	queries := []string{"HandleRequest042 query", "Service125 Validate125", "Helper007 input", "Service099 ID Name"}

	b.Run("semantic_top5", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := retrieval.VectorSearch(repo.Engine, queries[i%len(queries)], 5); err != nil {
				b.Fatalf("VectorSearch() error = %v", err)
			}
		}
	})

	b.Run("lexical_top5", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := lexScorer.Rank(queries[i%len(queries)], repo.Chunks, 5); err != nil {
				b.Fatalf("LexicalScorer.Rank() error = %v", err)
			}
		}
	})

	b.Run("hybrid_top5", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := retriever.Retrieve(queries[i%len(queries)]); err != nil {
				b.Fatalf("Retrieve() error = %v", err)
			}
		}
	})
}

type benchMockLLMClient struct {
	step atomic.Int64
}

func (c *benchMockLLMClient) Do(_ *http.Request) (*http.Response, error) {
	n := c.step.Add(1)
	var body string
	if n%2 == 1 {
		body = `{"message":{"role":"assistant","content":"Thought: locate symbol\nAction: find_symbol({\"name\":\"Helper007\"})"},"done":true}`
	} else {
		body = `{"message":{"role":"assistant","content":"Thought: done\nFinal Answer: found Helper007"},"done":true}`
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

// BenchmarkG34_AgentAndToolOverhead measures direct tool execution and a 2-step
// ReAct agent loop using deterministic mock LLM and embedder clients.
func BenchmarkG34_AgentAndToolOverhead(b *testing.B) {
	ctx := context.Background()
	rootDir := b.TempDir()
	generateSizedRepo(b, rootDir, 50)
	storeDir := b.TempDir()
	store, err := indexer.NewFilesystemIndexStore(storeDir)
	if err != nil {
		b.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	embedder := &deterministicMockEmbedder{dim: 4096}
	idx := &indexer.IncrementalIndexer{Config: indexer.DefaultIndexConfig(), Embedder: embedder, Store: store}
	state, err := idx.Index(ctx, rootDir)
	if err != nil {
		b.Fatalf("Index() error = %v", err)
	}
	repo, err := retrieval.NewIndexedRepository(state, embedder)
	if err != nil {
		b.Fatalf("NewIndexedRepository() error = %v", err)
	}
	tools := agent.NewCodePilotTools(repo)

	b.Run("tool_find_symbol", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := tools.ExecuteTool("find_symbol", map[string]any{"name": "Helper007"}); err != nil {
				b.Fatalf("ExecuteTool(find_symbol) error = %v", err)
			}
		}
	})

	b.Run("tool_search_code", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := tools.ExecuteTool("search_code", map[string]any{"query": "HandleRequest010", "limit": float64(5)}); err != nil {
				b.Fatalf("ExecuteTool(search_code) error = %v", err)
			}
		}
	})

	b.Run("agent_2step_mock_llm", func(b *testing.B) {
		llm := &agent.LLMClient{BaseURL: "http://mock-llm.test", HTTPClient: &benchMockLLMClient{}}
		ag := agent.NewCodePilotAgent(tools, llm)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := ag.Run(ctx, "find Helper007")
			if err != nil || !res.Completed {
				b.Fatalf("agent.Run() = (%+v, %v), want completed", res, err)
			}
		}
	})
}
