package telemetry

import (
	"math"
	"sort"
	"sync"
	"time"
)

const (
	// DefaultMaxLatencySamples bounds the per-category ring buffer size.
	DefaultMaxLatencySamples = 1024

	// Minimum sample thresholds controlling when percentile fields become non-nil.
	// Note: these thresholds determine availability only and do not guarantee
	// statistical stability for skewed or bursty traffic.
	MinSamplesP50 = 1
	MinSamplesP95 = 20
	MinSamplesP99 = 100
)

// OperationMetrics captures concurrency-safe counts and nearest-rank latency
// percentiles (in milliseconds) for a single operation category.
type OperationMetrics struct {
	Total        int64    `json:"total"`
	Success      int64    `json:"success"`
	Errors       int64    `json:"errors"`
	SampleCount  int      `json:"sampleCount"`
	P50LatencyMs *float64 `json:"p50LatencyMs"`
	P95LatencyMs *float64 `json:"p95LatencyMs"`
	P99LatencyMs *float64 `json:"p99LatencyMs"`
}

// RuntimeMetricsSnapshot is an immutable point-in-time view of runtime metrics.
type RuntimeMetricsSnapshot struct {
	Requests  OperationMetrics `json:"requests"`
	Retrieval OperationMetrics `json:"retrieval"`
	Agent     OperationMetrics `json:"agent"`
	Tools     OperationMetrics `json:"tools"`
}

type latencySeries struct {
	total   int64
	success int64
	errors  int64

	samples []float64
	next    int
	full    bool
}

func newLatencySeries(maxSamples int) latencySeries {
	if maxSamples <= 0 {
		maxSamples = DefaultMaxLatencySamples
	}
	return latencySeries{
		samples: make([]float64, 0, maxSamples),
	}
}

func (s *latencySeries) record(d time.Duration, ok bool) {
	s.total++
	if ok {
		s.success++
	} else {
		s.errors++
	}
	if d < 0 {
		d = 0
	}
	ms := float64(d) / float64(time.Millisecond)
	capacity := cap(s.samples)
	if capacity == 0 {
		capacity = DefaultMaxLatencySamples
		s.samples = make([]float64, 0, capacity)
	}
	if len(s.samples) < capacity {
		s.samples = append(s.samples, ms)
		if len(s.samples) == capacity {
			s.full = true
			s.next = 0
		}
		return
	}
	s.samples[s.next] = ms
	s.next = (s.next + 1) % capacity
	s.full = true
}

func (s *latencySeries) snapshot() OperationMetrics {
	out := OperationMetrics{
		Total:       s.total,
		Success:     s.success,
		Errors:      s.errors,
		SampleCount: len(s.samples),
	}
	if len(s.samples) == 0 {
		return out
	}

	sorted := make([]float64, len(s.samples))
	copy(sorted, s.samples)
	sort.Float64s(sorted)

	n := len(sorted)
	if n >= MinSamplesP50 {
		v := nearestRankPercentile(sorted, 50)
		out.P50LatencyMs = &v
	}
	if n >= MinSamplesP95 {
		v := nearestRankPercentile(sorted, 95)
		out.P95LatencyMs = &v
	}
	if n >= MinSamplesP99 {
		v := nearestRankPercentile(sorted, 99)
		out.P99LatencyMs = &v
	}
	return out
}

// nearestRankPercentile returns the nearest-rank percentile for a non-empty,
// ascending-sorted slice.
func nearestRankPercentile(sorted []float64, p float64) float64 {
	rank := int(math.Ceil((p / 100.0) * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

// RuntimeMetrics tracks bounded, concurrency-safe runtime telemetry for HTTP
// requests, retrieval requests, agent runs, and tool invocations.
// All recording methods are safe to call on a nil receiver.
type RuntimeMetrics struct {
	mu        sync.Mutex
	requests  latencySeries
	retrieval latencySeries
	agent     latencySeries
	tools     latencySeries
}

// NewRuntimeMetrics constructs a RuntimeMetrics collector keeping at most
// maxSamples latency entries per category (defaults to DefaultMaxLatencySamples).
func NewRuntimeMetrics(maxSamples int) *RuntimeMetrics {
	if maxSamples <= 0 {
		maxSamples = DefaultMaxLatencySamples
	}
	return &RuntimeMetrics{
		requests:  newLatencySeries(maxSamples),
		retrieval: newLatencySeries(maxSamples),
		agent:     newLatencySeries(maxSamples),
		tools:     newLatencySeries(maxSamples),
	}
}

func isHTTPSuccess(statusCode int) bool {
	return statusCode >= 200 && statusCode < 400
}

// RecordHTTPRequest records an HTTP request duration and status code.
// Status codes in 200..399 are counted as successes; all others as errors.
func (m *RuntimeMetrics) RecordHTTPRequest(d time.Duration, statusCode int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.requests.record(d, isHTTPSuccess(statusCode))
	m.mu.Unlock()
}

// RecordRetrievalRequest records a retrieval request duration and status code.
// Status codes in 200..399 are counted as successes; all others as errors.
func (m *RuntimeMetrics) RecordRetrievalRequest(d time.Duration, statusCode int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.retrieval.record(d, isHTTPSuccess(statusCode))
	m.mu.Unlock()
}

// RecordAgentRun records an agent run duration and outcome (err == nil is success).
func (m *RuntimeMetrics) RecordAgentRun(d time.Duration, err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.agent.record(d, err == nil)
	m.mu.Unlock()
}

// RecordToolCall records a tool invocation duration and outcome (err == nil is success).
func (m *RuntimeMetrics) RecordToolCall(d time.Duration, err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.tools.record(d, err == nil)
	m.mu.Unlock()
}

// Snapshot returns a point-in-time copy of all runtime metrics.
func (m *RuntimeMetrics) Snapshot() RuntimeMetricsSnapshot {
	if m == nil {
		return RuntimeMetricsSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return RuntimeMetricsSnapshot{
		Requests:  m.requests.snapshot(),
		Retrieval: m.retrieval.snapshot(),
		Agent:     m.agent.snapshot(),
		Tools:     m.tools.snapshot(),
	}
}
