package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLLMClient_ThinkAndTimeoutPrecedence(t *testing.T) {
	captureBody := func(client *LLMClient) (map[string]any, error) {
		var body []byte
		orig := client.HTTPClient
		client.HTTPClient = funcHTTPClient{do: func(req *http.Request) (*http.Response, error) {
			var err error
			body, err = io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			return jsonChatResponse("ok"), nil
		}}
		defer func() { client.HTTPClient = orig }()
		if _, err := client.ChatContext(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
			return nil, err
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, err
		}
		return payload, nil
	}

	t.Run("nil think omits field", func(t *testing.T) {
		payload, err := captureBody(&LLMClient{BaseURL: "http://test", Model: "m"})
		if err != nil {
			t.Fatalf("ChatContext() error = %v", err)
		}
		if _, exists := payload["think"]; exists {
			t.Fatalf("expected think field omitted when nil, got %v", payload["think"])
		}
	})

	t.Run("explicit false sends think false", func(t *testing.T) {
		v := false
		payload, err := captureBody(&LLMClient{BaseURL: "http://test", Model: "m", Think: &v})
		if err != nil {
			t.Fatalf("ChatContext() error = %v", err)
		}
		got, ok := payload["think"].(bool)
		if !ok || got {
			t.Fatalf("payload[think] = %#v, want false", payload["think"])
		}
	})

	t.Run("explicit true sends think true", func(t *testing.T) {
		v := true
		payload, err := captureBody(&LLMClient{BaseURL: "http://test", Model: "m", Think: &v})
		if err != nil {
			t.Fatalf("ChatContext() error = %v", err)
		}
		got, ok := payload["think"].(bool)
		if !ok || !got {
			t.Fatalf("payload[think] = %#v, want true", payload["think"])
		}
	})

	t.Run("negative timeout rejected", func(t *testing.T) {
		c := &LLMClient{BaseURL: "http://test", Model: "m", Timeout: -time.Second}
		if _, err := c.ChatContext(context.Background(), []Message{{Role: "user", Content: "hi"}}); err == nil {
			t.Fatal("expected error for negative Timeout")
		}
	})

	t.Run("caller HTTPClient timeout not overridden", func(t *testing.T) {
		custom := &http.Client{Timeout: 7 * time.Second}
		c := &LLMClient{
			BaseURL:    "http://test",
			Model:      "m",
			Timeout:    90 * time.Second,
			HTTPClient: custom,
		}
		// Swap Transport to avoid network I/O while keeping custom *http.Client intact.
		custom.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonChatResponse("ok"), nil
		})
		if _, err := c.ChatContext(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
			t.Fatalf("ChatContext() error = %v", err)
		}
		if custom.Timeout != 7*time.Second {
			t.Fatalf("caller HTTPClient.Timeout mutated to %v, want 7s", custom.Timeout)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCodePilotAgent_PartialTraceAndDurationConfig(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)

	t.Run("negative MaxRunDuration returns nil result", func(t *testing.T) {
		ag := &CodePilotAgent{
			Tools:          tools,
			LLM:            &LLMClient{BaseURL: "http://test"},
			MaxRunDuration: -time.Second,
		}
		res, err := ag.Run(context.Background(), "Inspect repo")
		if err == nil || res != nil {
			t.Fatalf("got (res=%v, err=%v), want (nil, error)", res, err)
		}
	})

	t.Run("preflight validation returns nil result", func(t *testing.T) {
		res, err := (&CodePilotAgent{}).Run(context.Background(), "Inspect repo")
		if err == nil || res != nil {
			t.Fatalf("got (res=%v, err=%v), want (nil, error)", res, err)
		}
	})

	t.Run("step 2 LLM error preserves step 1 trace", func(t *testing.T) {
		step := 0
		llmErr := errors.New("upstream timeout")
		llm := &LLMClient{
			BaseURL: "http://test",
			HTTPClient: funcHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				step++
				if step == 1 {
					return jsonChatResponse("Thought: search first\nAction: list_files({})"), nil
				}
				return nil, llmErr
			}},
		}
		res, err := NewCodePilotAgent(tools, llm).Run(context.Background(), "List files")
		if !errors.Is(err, llmErr) {
			t.Fatalf("Run() error = %v, want %v", err, llmErr)
		}
		if res == nil {
			t.Fatal("expected partial AgentResult, got nil")
		}
		if res.Completed {
			t.Fatal("expected Completed=false on error")
		}
		if len(res.Steps) != 1 || res.Steps[0].ToolName != "list_files" {
			t.Fatalf("unexpected partial steps: %+v", res.Steps)
		}
		if res.Duration < 0 {
			t.Fatalf("expected non-negative Duration, got %v", res.Duration)
		}
	})

	t.Run("MaxRunDuration deadline preserves partial trace", func(t *testing.T) {
		step := 0
		llm := &LLMClient{
			BaseURL: "http://test",
			HTTPClient: funcHTTPClient{do: func(req *http.Request) (*http.Response, error) {
				step++
				if step == 1 {
					return jsonChatResponse("Thought: search first\nAction: list_files({})"), nil
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			}},
		}
		ag := NewCodePilotAgent(tools, llm)
		ag.MaxRunDuration = 40 * time.Millisecond
		res, err := ag.Run(context.Background(), "List files")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run() error = %v, want DeadlineExceeded", err)
		}
		if res == nil || res.Completed || len(res.Steps) != 1 {
			t.Fatalf("unexpected partial result on timeout: %+v", res)
		}
	})

	t.Run("caller context deadline takes precedence over MaxRunDuration", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		llm := &LLMClient{
			BaseURL: "http://test",
			HTTPClient: funcHTTPClient{do: func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}},
		}
		ag := NewCodePilotAgent(tools, llm)
		ag.MaxRunDuration = 5 * time.Minute
		start := time.Now()
		res, err := ag.Run(ctx, "Wait on LLM")
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run() error = %v, want DeadlineExceeded", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected caller 30ms deadline to win, took %v", elapsed)
		}
		if res == nil || res.Completed || !strings.Contains(err.Error(), "step 1") {
			t.Fatalf("unexpected result/err: res=%+v err=%v", res, err)
		}
	})
}
