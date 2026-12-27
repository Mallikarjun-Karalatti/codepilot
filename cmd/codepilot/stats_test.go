package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codepilot/internal/agent"
	"codepilot/internal/indexer"
	"codepilot/internal/retrieval"
	"codepilot/internal/telemetry"
)

func TestUIStats_RealMetricsAndNoLeak(t *testing.T) {
	handler := setupTestUIHandler(t)

	readStats := func() (map[string]any, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
		req.Host = "127.0.0.1:8080"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/stats status = %d, want 200", rec.Code)
		}
		raw := rec.Body.String()
		var parsed map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal stats: %v", err)
		}
		return parsed, raw
	}

	s0, raw0 := readStats()
	if strings.Contains(raw0, "2.01") || strings.Contains(raw0, "2.25") {
		t.Fatalf("UI /api/stats contains hardcoded latencies: %s", raw0)
	}
	repoID, _ := s0["repositoryId"].(string)
	if strings.Contains(repoID, "/") || strings.Contains(repoID, "\\") || repoID == "" {
		t.Fatalf("UI repositoryId leaked path or was empty: %q", repoID)
	}
	if s0["p50LatencyMs"] != nil || s0["p95LatencyMs"] != nil || s0["p99LatencyMs"] != nil {
		t.Fatalf("expected nil latencies before any retrieval requests, got %v", s0)
	}

	// Drive one retrieval request and confirm stats update without counting /api/stats itself.
	rReq := httptest.NewRequest(http.MethodGet, "/api/retrieve?q=App&k=3", nil)
	rReq.Host = "127.0.0.1:8080"
	rRec := httptest.NewRecorder()
	handler.ServeHTTP(rRec, rReq)
	if rRec.Code != http.StatusOK {
		t.Fatalf("GET /api/retrieve status = %d, want 200", rRec.Code)
	}

	_, raw1 := readStats()
	var snap struct {
		Requests    telemetry.OperationMetrics `json:"requests"`
		Retrieval   telemetry.OperationMetrics `json:"retrieval"`
		SampleCount int                        `json:"sampleCount"`
	}
	if err := json.Unmarshal([]byte(raw1), &snap); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if snap.Requests.Total != 1 || snap.Retrieval.Total != 1 || snap.SampleCount != 1 {
		t.Fatalf("unexpected UI stats after 1 retrieve: %+v", snap)
	}
}

func TestUIRetrieve_TruthfulScoreContract(t *testing.T) {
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
	idx := &indexer.IncrementalIndexer{Config: cfg, Embedder: uiTestEmbedder{}, Store: store}
	state, err := idx.Index(context.Background(), rootDir)
	if err != nil {
		t.Fatalf("Index() error = %v", err)
	}
	repo, err := retrieval.NewIndexedRepository(state, uiTestEmbedder{})
	if err != nil {
		t.Fatalf("NewIndexedRepository() error = %v", err)
	}
	tools := agent.NewCodePilotTools(repo)
	wantResults, err := tools.SearchCode("Alpha", 5)
	if err != nil || len(wantResults) == 0 {
		t.Fatalf("SearchCode() = (%+v, %v), want non-empty", wantResults, err)
	}
	handler := newUIHandler(rootDir, repo, tools, "127.0.0.1", "8080")

	req := httptest.NewRequest(http.MethodGet, "/api/retrieve?q=Alpha&k=5", nil)
	req.Host = "127.0.0.1:8080"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/retrieve status = %d, want 200", rec.Code)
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
			t.Errorf("result[%d] name = %v, want %q", i, chunk["name"], wantResults[i].Name)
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
