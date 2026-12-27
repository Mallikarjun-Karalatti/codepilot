package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
