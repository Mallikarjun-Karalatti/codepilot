package main

import (
	"net/http"
	"testing"
	"time"
)

func TestParseLLMCLIFlags(t *testing.T) {
	t.Run("defaults preserve existing behavior", func(t *testing.T) {
		opts, rest, err := parseLLMCLIFlags("agent", []string{"/repo", "find", "foo"}, true)
		if err != nil {
			t.Fatalf("parseLLMCLIFlags() error = %v", err)
		}
		if opts.noThink || opts.llmTimeout != 120*time.Second || opts.agentTimeout != 2*time.Minute {
			t.Fatalf("unexpected defaults: %+v", opts)
		}
		if len(rest) != 3 || rest[0] != "/repo" {
			t.Fatalf("unexpected rest args: %v", rest)
		}
		llm := configureCLILLMClient(opts)
		if llm.Think != nil {
			t.Fatalf("expected Think=nil by default, got %v", *llm.Think)
		}
		hc, ok := llm.HTTPClient.(*http.Client)
		if !ok || hc.Timeout != 120*time.Second {
			t.Fatalf("unexpected HTTPClient timeout: %#v", llm.HTTPClient)
		}
	})

	t.Run("explicit flags wired through", func(t *testing.T) {
		opts, rest, err := parseLLMCLIFlags("agent", []string{"-no-think", "-llm-timeout", "5m", "-agent-timeout", "10m", "/repo", "goal"}, true)
		if err != nil {
			t.Fatalf("parseLLMCLIFlags() error = %v", err)
		}
		if !opts.noThink || opts.llmTimeout != 5*time.Minute || opts.agentTimeout != 10*time.Minute {
			t.Fatalf("unexpected opts: %+v", opts)
		}
		if len(rest) != 2 || rest[0] != "/repo" || rest[1] != "goal" {
			t.Fatalf("unexpected rest: %v", rest)
		}
		llm := configureCLILLMClient(opts)
		if llm.Think == nil || *llm.Think {
			t.Fatalf("expected Think=&false, got %v", llm.Think)
		}
		if hc := llm.HTTPClient.(*http.Client); hc.Timeout != 5*time.Minute {
			t.Fatalf("HTTPClient.Timeout = %v, want 5m", hc.Timeout)
		}
	})

	t.Run("non-positive timeouts rejected", func(t *testing.T) {
		for _, args := range [][]string{
			{"-llm-timeout", "0s", "/repo", "q"},
			{"-llm-timeout", "-1s", "/repo", "q"},
			{"-agent-timeout", "0s", "/repo", "q"},
			{"-agent-timeout", "-5s", "/repo", "q"},
		} {
			if _, _, err := parseLLMCLIFlags("agent", args, true); err == nil {
				t.Errorf("parseLLMCLIFlags(%v) expected error, got nil", args)
			}
		}
	})
}
