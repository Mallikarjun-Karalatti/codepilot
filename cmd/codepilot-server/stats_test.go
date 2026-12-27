package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
	"codepilot/internal/telemetry"
)

type statsResponse struct {
	RepositoryID   string                     `json:"repositoryId"`
	FilesScanned   *int                       `json:"filesScanned"`
	ChunksEmbedded *int                       `json:"chunksEmbedded"`
	FilesUnchanged *int                       `json:"filesUnchanged"`
	FilesIndexed   *int                       `json:"filesIndexed"`
	ChunksTotal    *int                       `json:"chunksTotal"`
	IndexingTimeMs *float64                   `json:"indexingTimeMs"`
	IndexSizeBytes *int64                     `json:"indexSizeBytes"`
	SampleCount    int                        `json:"sampleCount"`
	P50LatencyMs   *float64                   `json:"p50LatencyMs"`
	P95LatencyMs   *float64                   `json:"p95LatencyMs"`
	P99LatencyMs   *float64                   `json:"p99LatencyMs"`
	Requests       telemetry.OperationMetrics `json:"requests"`
	Retrieval      telemetry.OperationMetrics `json:"retrieval"`
	Agent          telemetry.OperationMetrics `json:"agent"`
	Tools          telemetry.OperationMetrics `json:"tools"`
}

func getStats(t *testing.T, handler http.Handler) (statsResponse, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	req.Host = "127.0.0.1:8080"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/stats status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	var parsed statsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /api/stats: %v (raw=%s)", err, raw)
	}
	return parsed, raw
}

func TestSanitizeRepositoryID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "repository"},
		{".", "repository"},
		{"..", "repository"},
		{"/", "repository"},
		{"/Users/alice/secret/codepilot", "codepilot"},
		{"/tmp/TestABC/my-repo/", "my-repo"},
		{"relative/sub/project", "project"},
	}
	for _, tc := range cases {
		if got := sanitizeRepositoryID(tc.in); got != tc.want {
			t.Errorf("sanitizeRepositoryID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestServerStats_ZeroStateNoSelfObservationNoLeak(t *testing.T) {
	rootDir := filepath.Join(t.TempDir(), "my-secret-path", "sample-repo")
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "main.go"), []byte("package main\n\nfunc Hello() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	store, err := indexer.NewFilesystemIndexStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	cfg := indexer.DefaultIndexConfig()
	cfg.EmbeddingDimension = 3
	idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: testEmbedder{}, Store: store}
	state, err := idx.Index(context.Background(), rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	// Simulate Load() where FilesScanned was not measured.
	state.Stats.FilesScanned = 0
	state.Stats.ChunksEmbedded = 0
	repo, err := retrieval.NewIndexedRepository(state, testEmbedder{})
	if err != nil {
		t.Fatalf("NewIndexedRepository() error = %v", err)
	}
	handler := newServerHandler(rootDir, repo, agent.NewCodePilotTools(repo), "127.0.0.1", "8080")

	stats, raw := getStats(t, handler)
	if strings.Contains(raw, "2.01") || strings.Contains(raw, "2.25") {
		t.Fatalf("/api/stats contains hardcoded latency values: %s", raw)
	}
	if strings.Contains(raw, rootDir) || strings.Contains(raw, "my-secret-path") {
		t.Fatalf("/api/stats leaked absolute repository path: %s", raw)
	}
	if stats.RepositoryID != "sample-repo" {
		t.Fatalf("repositoryId = %q, want sample-repo", stats.RepositoryID)
	}
	if stats.FilesScanned != nil || stats.ChunksEmbedded != nil || stats.IndexingTimeMs != nil || stats.FilesUnchanged != nil {
		t.Fatalf("expected unmeasured indexing fields to be nil on loaded index, got %+v", stats)
	}
	if stats.FilesIndexed == nil || *stats.FilesIndexed != 1 || stats.ChunksTotal == nil || *stats.ChunksTotal == 0 {
		t.Fatalf("expected real filesIndexed/chunksTotal on loaded index, got %+v", stats)
	}
	if stats.IndexSizeBytes != nil {
		t.Fatalf("expected indexSizeBytes nil when unmeasured, got %v", *stats.IndexSizeBytes)
	}
	if stats.P50LatencyMs != nil || stats.P95LatencyMs != nil || stats.P99LatencyMs != nil || stats.SampleCount != 0 {
		t.Fatalf("expected nil latencies and 0 samples at zero requests, got %+v", stats)
	}

	// Second /api/stats call must not observe itself.
	stats2, _ := getStats(t, handler)
	if stats2.Requests.Total != 0 || stats2.Retrieval.Total != 0 {
		t.Fatalf("/api/stats observed itself: requests=%+v retrieval=%+v", stats2.Requests, stats2.Retrieval)
	}
}

func TestServerStats_RealMeasurementsAndConcurrency(t *testing.T) {
	handler := setupTestServerHandler(t, "127.0.0.1", "8080")

	// 1 workspace GET (200)
	wsReq := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
	wsReq.Host = "127.0.0.1:8080"
	wsRec := httptest.NewRecorder()
	handler.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusOK {
		t.Fatalf("workspace status = %d", wsRec.Code)
	}

	// 1 retrieve GET (200)
	retReq := httptest.NewRequest(http.MethodGet, "/api/retrieve?q=Hello&k=3", nil)
	retReq.Host = "127.0.0.1:8080"
	retRec := httptest.NewRecorder()
	handler.ServeHTTP(retRec, retReq)
	if retRec.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d", retRec.Code)
	}

	// 1 valid tool POST (200)
	okTool := httptest.NewRequest(http.MethodPost, "/api/tool", bytes.NewBufferString(`{"name":"find_symbol","args":{"name":"Hello"}}`))
	okTool.Host = "127.0.0.1:8080"
	okTool.Header.Set("Content-Type", "application/json")
	okToolRec := httptest.NewRecorder()
	handler.ServeHTTP(okToolRec, okTool)
	if okToolRec.Code != http.StatusOK {
		t.Fatalf("valid tool status = %d body=%s", okToolRec.Code, okToolRec.Body.String())
	}

	// 1 invalid tool POST (400) -> recorded in both HTTP errors and tool errors (once each).
	badTool := httptest.NewRequest(http.MethodPost, "/api/tool", bytes.NewBufferString(`{"name":"does_not_exist","args":{}}`))
	badTool.Host = "127.0.0.1:8080"
	badTool.Header.Set("Content-Type", "application/json")
	badToolRec := httptest.NewRecorder()
	handler.ServeHTTP(badToolRec, badTool)
	if badToolRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid tool status = %d, want 400", badToolRec.Code)
	}

	// 1 agent POST with empty goal (fails inside Agent.Run -> recorded in agent.errors).
	badAgent := httptest.NewRequest(http.MethodPost, "/api/agent", bytes.NewBufferString(`{"goal":""}`))
	badAgent.Host = "127.0.0.1:8080"
	badAgent.Header.Set("Content-Type", "application/json")
	badAgentRec := httptest.NewRecorder()
	handler.ServeHTTP(badAgentRec, badAgent)
	if badAgentRec.Code != http.StatusInternalServerError {
		t.Fatalf("empty goal agent status = %d, want 500", badAgentRec.Code)
	}

	stats, _ := getStats(t, handler)
	if stats.Requests.Total != 5 || stats.Requests.Success != 3 || stats.Requests.Errors != 2 {
		t.Fatalf("requests = %+v, want 5/3/2", stats.Requests)
	}
	if stats.Retrieval.Total != 1 || stats.Retrieval.Success != 1 || stats.Retrieval.Errors != 0 {
		t.Fatalf("retrieval = %+v, want 1/1/0", stats.Retrieval)
	}
	if stats.P50LatencyMs == nil || stats.P95LatencyMs != nil || stats.P99LatencyMs != nil {
		t.Fatalf("at 1 retrieval sample expected p50 set and p95/p99 nil, got %+v", stats)
	}
	if stats.Tools.Total != 2 || stats.Tools.Success != 1 || stats.Tools.Errors != 1 {
		t.Fatalf("tools = %+v, want 2/1/1 (no double-counting)", stats.Tools)
	}
	if stats.Agent.Total != 1 || stats.Agent.Success != 0 || stats.Agent.Errors != 1 {
		t.Fatalf("agent = %+v, want 1/0/1", stats.Agent)
	}

	// Concurrent burst across retrieve and stats under -race.
	var wg sync.WaitGroup
	const workers = 8
	const iters = 10
	wg.Add(workers * 2)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				r := httptest.NewRequest(http.MethodGet, "/api/retrieve?q=Hello&k=2", nil)
				r.Host = "127.0.0.1:8080"
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				_, _ = getStats(t, handler)
			}
		}()
	}
	wg.Wait()

	after, _ := getStats(t, handler)
	wantRetrieval := int64(1 + workers*iters)
	if after.Retrieval.Total != wantRetrieval {
		t.Fatalf("retrieval.total after burst = %d, want %d", after.Retrieval.Total, wantRetrieval)
	}
	if after.P95LatencyMs == nil {
		t.Fatalf("expected p95 populated at %d samples, got nil", after.Retrieval.SampleCount)
	}
	if after.P99LatencyMs != nil {
		t.Fatalf("expected p99 nil below 100 samples (%d), got %v", after.Retrieval.SampleCount, *after.P99LatencyMs)
	}
}

func TestStatusRecorder_Implicit200AndUnwrap(t *testing.T) {
	base := httptest.NewRecorder()
	rec := &statusRecorder{ResponseWriter: base, status: http.StatusOK}
	if _, err := rec.Write([]byte("hello")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if !rec.wroteHeader || rec.status != http.StatusOK {
		t.Fatalf("expected implicit 200 recorded, got wroteHeader=%t status=%d", rec.wroteHeader, rec.status)
	}
	// Subsequent WriteHeader must not overwrite the first recorded status.
	rec.WriteHeader(http.StatusInternalServerError)
	if rec.status != http.StatusOK {
		t.Fatalf("expected status to remain 200 after second WriteHeader, got %d", rec.status)
	}
	if rec.Unwrap() != base {
		t.Fatalf("Unwrap() did not return underlying ResponseWriter")
	}
	if err := http.NewResponseController(rec).Flush(); err != nil {
		t.Fatalf("ResponseController.Flush() error = %v", err)
	}
	if !base.Flushed {
		t.Fatalf("expected underlying ResponseWriter to be flushed through Unwrap()")
	}
}

func TestServerRetrieve_TruthfulScoreContract(t *testing.T) {
	rootDir := t.TempDir()
	src := "package main\n\nfunc Alpha() {}\n\nfunc Beta() { Alpha() }\n"
	if err := os.WriteFile(filepath.Join(rootDir, "sample.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	store, err := indexer.NewFilesystemIndexStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystemIndexStore() error = %v", err)
	}
	cfg := indexer.DefaultIndexConfig()
	cfg.EmbeddingDimension = 3
	idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: testEmbedder{}, Store: store}
	state, err := idx.Index(context.Background(), rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	repo, err := retrieval.NewIndexedRepository(state, testEmbedder{})
	if err != nil {
		t.Fatalf("NewIndexedRepository() error = %v", err)
	}
	tools := agent.NewCodePilotTools(repo)
	wantResults, err := tools.SearchCode("Alpha", 5)
	if err != nil || len(wantResults) == 0 {
		t.Fatalf("SearchCode() = (%+v, %v), want non-empty", wantResults, err)
	}
	handler := newServerHandler(rootDir, repo, tools, "127.0.0.1", "8080")

	req := httptest.NewRequest(http.MethodGet, "/api/retrieve?q=Alpha&k=5", nil)
	req.Host = "127.0.0.1:8080"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/retrieve status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	var parsed struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /api/retrieve: %v", err)
	}
	if len(parsed.Results) != len(wantResults) {
		t.Fatalf("results len = %d, want %d", len(parsed.Results), len(wantResults))
	}
	for i, item := range parsed.Results {
		chunk := item["chunk"].(map[string]any)
		if chunk["name"] != wantResults[i].Name {
			t.Errorf("result[%d] name = %v, want %q (ordering mismatch)", i, chunk["name"], wantResults[i].Name)
		}
		if gotScore, ok := item["combinedScore"].(float64); !ok || gotScore != wantResults[i].Score {
			t.Errorf("result[%d] combinedScore = %v, want %v", i, item["combinedScore"], wantResults[i].Score)
		}
		if val, present := item["semanticScore"]; !present || val != nil {
			t.Errorf("result[%d] semanticScore present=%t val=%v, want explicit null", i, present, val)
		}
		if val, present := item["lexicalScore"]; !present || val != nil {
			t.Errorf("result[%d] lexicalScore present=%t val=%v, want explicit null", i, present, val)
		}
		if _, hasRank := item["semanticRank"]; hasRank {
			t.Errorf("result[%d] unexpectedly included semanticRank", i)
		}
		if _, hasRank := item["lexicalRank"]; hasRank {
			t.Errorf("result[%d] unexpectedly included lexicalRank", i)
		}
	}
}
