package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"codepilot/internal/indexer"
)

type funcHTTPClient struct {
	do func(req *http.Request) (*http.Response, error)
}

func (c funcHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return c.do(req)
}

func jsonChatResponse(content string) *http.Response {
	body, _ := json.Marshal(ChatResponse{Message: Message{Role: "assistant", Content: content}})
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestAgentCoverage_ObservationTruncation(t *testing.T) {
	repo, tools := setupTestRepositoryForTools(t)

	// Write a 50 KiB indexed file so read_file produces > maxObservationBytes (32 KiB).
	var buf strings.Builder
	buf.WriteString("package main\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&buf, "// line %03d %s\n", i, strings.Repeat("x", 110))
	}
	rel := "large.go"
	if err := os.WriteFile(filepath.Join(repo.Root, rel), []byte(buf.String()), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	repo.Manifest.Files[rel] = indexer.ManifestFile{SHA256: strings.Repeat("d", 64)}

	calls := 0
	var seenObservation string
	llm := &LLMClient{
		BaseURL: "http://test",
		HTTPClient: funcHTTPClient{do: func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return jsonChatResponse(`Thought: read large file` + "\n" + `Action: read_file({"path":"large.go"})`), nil
			}
			var chatReq ChatRequest
			_ = json.NewDecoder(req.Body).Decode(&chatReq)
			seenObservation = chatReq.Messages[len(chatReq.Messages)-1].Content
			return jsonChatResponse("Final Answer: Done."), nil
		}},
	}

	res, err := NewCodePilotAgent(tools, llm).Run(context.Background(), "Inspect large.go")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	const marker = "\n...[observation truncated]"
	if !strings.HasSuffix(res.Steps[0].Observation, marker) {
		t.Fatalf("expected truncated observation marker, got tail %q", res.Steps[0].Observation[len(res.Steps[0].Observation)-40:])
	}
	if len(res.Steps[0].Observation) != maxObservationBytes+len(marker) {
		t.Fatalf("truncated observation len = %d, want %d", len(res.Steps[0].Observation), maxObservationBytes+len(marker))
	}
	if !strings.Contains(seenObservation, marker) {
		t.Fatal("truncated marker missing from message sent to LLM")
	}
}

func TestAgentCoverage_MaxStepsClamping(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)

	for _, tc := range []struct {
		name     string
		maxSteps int
		want     int
	}{
		{"zero uses default", 0, defaultAgentMaxSteps},
		{"negative uses default", -5, defaultAgentMaxSteps},
		{"above limit clamped to max", 99, maxAgentStepsLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			llm := &LLMClient{
				BaseURL: "http://test",
				HTTPClient: funcHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
					calls++
					// Distinct args so loop detection does not fire early.
					return jsonChatResponse(fmt.Sprintf("Thought: step %d\nAction: find_symbol({\"name\":\"Missing%d\"})", calls, calls)), nil
				}},
			}
			ag := &CodePilotAgent{Tools: tools, LLM: llm, MaxSteps: tc.maxSteps}
			res, err := ag.Run(context.Background(), "Search repeatedly")
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if res.Completed || len(res.Steps) != tc.want || calls != tc.want {
				t.Fatalf("got (completed=%v steps=%d calls=%d), want (false, %d, %d)", res.Completed, len(res.Steps), calls, tc.want, tc.want)
			}
		})
	}
}

func TestAgentCoverage_InFlightCancellation(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	var once sync.Once
	llm := &LLMClient{
		BaseURL: "http://test",
		HTTPClient: funcHTTPClient{do: func(req *http.Request) (*http.Response, error) {
			once.Do(func() { close(started) })
			<-req.Context().Done()
			return nil, req.Context().Err()
		}},
	}

	done := make(chan error, 1)
	go func() {
		_, err := NewCodePilotAgent(tools, llm).Run(ctx, "Cancel while waiting on LLM")
		done <- err
	}()

	<-started
	cancel()

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
}

func TestAgentCoverage_CanonicalLoopDetectionInRunLoop(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	scripted := []string{
		`Thought: first` + "\n" + `Action: search_code({"query":"auth","limit":5})`,
		`Thought: second` + "\n" + `Action: search_code({"limit":5,"query":"auth"})`,
		`Thought: third` + "\n" + `Action: search_code({ "limit": 5, "query": "auth" })`,
		"Final Answer: Stopped after loop intervention.",
	}
	step := 0
	llm := &LLMClient{
		BaseURL: "http://test",
		HTTPClient: funcHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
			reply := scripted[step]
			step++
			return jsonChatResponse(reply), nil
		}},
	}

	res, err := NewCodePilotAgent(tools, llm).Run(context.Background(), "Find auth")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !res.Completed || len(res.Steps) != 4 {
		t.Fatalf("got (completed=%v steps=%d), want (true, 4)", res.Completed, len(res.Steps))
	}
	if !strings.Contains(res.Steps[2].Observation, "Repeated action detected") {
		t.Fatalf("expected loop intervention on step 3, got %q", res.Steps[2].Observation)
	}
}
