package telemetry

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func almostEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

func TestRuntimeMetrics_ZeroStateAndNilSafety(t *testing.T) {
	var nilMetrics *RuntimeMetrics
	nilMetrics.RecordHTTPRequest(5*time.Millisecond, 200)
	nilMetrics.RecordRetrievalRequest(5*time.Millisecond, 200)
	nilMetrics.RecordAgentRun(5*time.Millisecond, nil)
	nilMetrics.RecordToolCall(5*time.Millisecond, errors.New("boom"))
	_ = nilMetrics.Snapshot()

	m := NewRuntimeMetrics(0)
	snap := m.Snapshot()
	for name, op := range map[string]OperationMetrics{
		"requests":  snap.Requests,
		"retrieval": snap.Retrieval,
		"agent":     snap.Agent,
		"tools":     snap.Tools,
	} {
		if op.Total != 0 || op.Success != 0 || op.Errors != 0 || op.SampleCount != 0 {
			t.Errorf("%s expected all zeros, got %+v", name, op)
		}
		if op.P50LatencyMs != nil || op.P95LatencyMs != nil || op.P99LatencyMs != nil {
			t.Errorf("%s expected nil percentiles at 0 samples, got %+v", name, op)
		}
	}
}

func TestRuntimeMetrics_PercentileThresholdsAndAccuracy(t *testing.T) {
	m := NewRuntimeMetrics(200)

	// 1 sample -> only p50 available.
	m.RecordRetrievalRequest(10*time.Millisecond, 200)
	s1 := m.Snapshot().Retrieval
	if s1.SampleCount != 1 || s1.P50LatencyMs == nil || !almostEqual(*s1.P50LatencyMs, 10) {
		t.Fatalf("at 1 sample expected p50=10, got %+v", s1)
	}
	if s1.P95LatencyMs != nil || s1.P99LatencyMs != nil {
		t.Fatalf("at 1 sample expected p95/p99 nil, got %+v", s1)
	}

	// Bring total to 19 -> p95 still nil.
	for i := 2; i <= 19; i++ {
		m.RecordRetrievalRequest(time.Duration(i*10)*time.Millisecond, 200)
	}
	s19 := m.Snapshot().Retrieval
	if s19.SampleCount != 19 || s19.P95LatencyMs != nil || s19.P99LatencyMs != nil {
		t.Fatalf("at 19 samples expected p95/p99 nil, got %+v", s19)
	}

	// 20th sample -> p95 becomes available (nearest rank ceil(0.95*20)=19 -> 190ms).
	m.RecordRetrievalRequest(200*time.Millisecond, 200)
	s20 := m.Snapshot().Retrieval
	if s20.SampleCount != 20 || s20.P50LatencyMs == nil || s20.P95LatencyMs == nil || s20.P99LatencyMs != nil {
		t.Fatalf("at 20 samples expected p50/p95 set and p99 nil, got %+v", s20)
	}
	if !almostEqual(*s20.P50LatencyMs, 100) || !almostEqual(*s20.P95LatencyMs, 190) {
		t.Fatalf("at 20 samples got p50=%v p95=%v, want 100 / 190", *s20.P50LatencyMs, *s20.P95LatencyMs)
	}

	// Bring total to 99 -> p99 still nil.
	for i := 21; i <= 99; i++ {
		m.RecordRetrievalRequest(time.Duration(i*10)*time.Millisecond, 200)
	}
	s99 := m.Snapshot().Retrieval
	if s99.SampleCount != 99 || s99.P99LatencyMs != nil {
		t.Fatalf("at 99 samples expected p99 nil, got %+v", s99)
	}

	// 100th sample -> p99 becomes available (nearest rank ceil(0.99*100)=99 -> 990ms).
	m.RecordRetrievalRequest(1000*time.Millisecond, 200)
	s100 := m.Snapshot().Retrieval
	if s100.SampleCount != 100 || s100.P99LatencyMs == nil {
		t.Fatalf("at 100 samples expected p99 set, got %+v", s100)
	}
	if !almostEqual(*s100.P50LatencyMs, 500) || !almostEqual(*s100.P95LatencyMs, 950) || !almostEqual(*s100.P99LatencyMs, 990) {
		t.Fatalf("at 100 samples got p50=%v p95=%v p99=%v, want 500 / 950 / 990",
			*s100.P50LatencyMs, *s100.P95LatencyMs, *s100.P99LatencyMs)
	}
}

func TestRuntimeMetrics_RingBufferBoundsAndStatusSemantics(t *testing.T) {
	m := NewRuntimeMetrics(5)

	// Record 8 samples: oldest 3 (1000ms) should be evicted deterministically.
	for i := 0; i < 3; i++ {
		m.RecordHTTPRequest(1000*time.Millisecond, 500)
	}
	for i := 1; i <= 5; i++ {
		status := 200
		if i == 2 {
			status = 302 // 3xx is success
		}
		if i == 4 {
			status = 404 // 4xx is error
		}
		m.RecordHTTPRequest(time.Duration(i)*time.Millisecond, status)
	}

	s := m.Snapshot().Requests
	if s.Total != 8 || s.Success != 4 || s.Errors != 4 {
		t.Fatalf("counts = total:%d success:%d errors:%d, want 8/4/4", s.Total, s.Success, s.Errors)
	}
	if s.SampleCount != 5 {
		t.Fatalf("sampleCount = %d, want bounded capacity 5", s.SampleCount)
	}
	if s.P50LatencyMs == nil || !almostEqual(*s.P50LatencyMs, 3) {
		t.Fatalf("expected evicted oldest samples so p50=3ms, got %v", s.P50LatencyMs)
	}

	// Negative duration clamped to 0.
	m.RecordAgentRun(-5*time.Millisecond, nil)
	m.RecordAgentRun(25*time.Millisecond, errors.New("agent fail"))
	m.RecordToolCall(3*time.Millisecond, nil)
	m.RecordToolCall(7*time.Millisecond, errors.New("tool fail"))

	snap := m.Snapshot()
	if snap.Agent.Total != 2 || snap.Agent.Success != 1 || snap.Agent.Errors != 1 {
		t.Fatalf("unexpected agent counts: %+v", snap.Agent)
	}
	if snap.Agent.P50LatencyMs == nil || !almostEqual(*snap.Agent.P50LatencyMs, 0) {
		t.Fatalf("expected negative agent duration clamped to 0ms, got %v", snap.Agent.P50LatencyMs)
	}
	if snap.Tools.Total != 2 || snap.Tools.Success != 1 || snap.Tools.Errors != 1 {
		t.Fatalf("unexpected tool counts: %+v", snap.Tools)
	}
}

func TestRuntimeMetrics_ConcurrentUpdatesAndSnapshots(t *testing.T) {
	m := NewRuntimeMetrics(128)
	const workers = 16
	const iters = 100

	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				d := time.Duration((i%20)+1) * time.Millisecond
				if i%4 == 0 {
					m.RecordHTTPRequest(d, 500)
					m.RecordRetrievalRequest(d, 500)
					m.RecordAgentRun(d, errors.New("err"))
					m.RecordToolCall(d, errors.New("err"))
				} else {
					m.RecordHTTPRequest(d, 200)
					m.RecordRetrievalRequest(d, 200)
					m.RecordAgentRun(d, nil)
					m.RecordToolCall(d, nil)
				}
			}
		}(w)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				_ = m.Snapshot()
			}
		}()
	}
	wg.Wait()

	snap := m.Snapshot()
	wantTotal := int64(workers * iters)
	wantErrors := int64(workers * (iters / 4))
	wantSuccess := wantTotal - wantErrors
	for name, op := range map[string]OperationMetrics{
		"requests":  snap.Requests,
		"retrieval": snap.Retrieval,
		"agent":     snap.Agent,
		"tools":     snap.Tools,
	} {
		if op.Total != wantTotal || op.Success != wantSuccess || op.Errors != wantErrors {
			t.Errorf("%s counts = %d/%d/%d, want %d/%d/%d",
				name, op.Total, op.Success, op.Errors, wantTotal, wantSuccess, wantErrors)
		}
		if op.SampleCount != 128 {
			t.Errorf("%s sampleCount = %d, want 128", name, op.SampleCount)
		}
		if op.P50LatencyMs == nil || op.P95LatencyMs == nil || op.P99LatencyMs == nil {
			t.Errorf("%s expected all percentiles set at 128 samples, got %+v", name, op)
		}
	}
}
