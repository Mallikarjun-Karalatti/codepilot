package agent

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"codepilot/internal/telemetry"
)

type metricsLLMClient struct {
	responses []string
	idx       int
}

func (m *metricsLLMClient) Do(_ *http.Request) (*http.Response, error) {
	body := m.responses[m.idx]
	m.idx++
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"message":{"role":"assistant","content":` + body + `},"done":true}`)),
	}, nil
}

func TestAgentAndToolsMetrics_RecordedOnceAtExecutionLayer(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	metrics := telemetry.NewRuntimeMetrics(0)
	tools.Metrics = metrics

	llm := &LLMClient{
		BaseURL: "http://llm.test",
		HTTPClient: &metricsLLMClient{responses: []string{
			`"Thought: look up symbol\nAction: find_symbol({\"name\":\"Hello\"})"`,
			`"Thought: done\nFinal Answer: found Hello"`,
		}},
	}
	ag := NewCodePilotAgent(tools, llm)
	ag.Metrics = metrics

	res, err := ag.Run(context.Background(), "find Hello")
	if err != nil || !res.Completed {
		t.Fatalf("Run() = (%+v, %v), want completed run", res, err)
	}

	// Empty goal should count as an agent error.
	if _, err := ag.Run(context.Background(), "   "); err == nil {
		t.Fatal("expected error for empty goal")
	}

	// Direct MCP tools/call should also count once via ExecuteTool.
	mcpServer := NewMCPServer(tools)
	var out bytes.Buffer
	reqLine := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_symbol","arguments":{"name":"Hello"}}}` + "\n"
	badLine := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}` + "\n"
	if err := mcpServer.Serve(context.Background(), strings.NewReader(reqLine+badLine), &out); err != nil {
		t.Fatalf("mcpServer.Serve() error = %v", err)
	}

	snap := metrics.Snapshot()
	if snap.Agent.Total != 2 || snap.Agent.Success != 1 || snap.Agent.Errors != 1 {
		t.Fatalf("agent metrics = %+v, want 2/1/1", snap.Agent)
	}
	// 1 ReAct tool call + 1 MCP success + 1 MCP unknown-tool error = 3 total, 2 success, 1 error.
	if snap.Tools.Total != 3 || snap.Tools.Success != 2 || snap.Tools.Errors != 1 {
		t.Fatalf("tool metrics = %+v, want 3/2/1 (no double-counting)", snap.Tools)
	}
	if snap.Agent.P50LatencyMs == nil || snap.Tools.P50LatencyMs == nil {
		t.Fatalf("expected p50 latencies populated, got agent=%+v tools=%+v", snap.Agent, snap.Tools)
	}
}
