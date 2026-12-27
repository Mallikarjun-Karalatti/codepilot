package retrieval

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type stubHTTPClient struct {
	do func(req *http.Request) (*http.Response, error)
}

func (s stubHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return s.do(req)
}

type trackingReadCloser struct {
	remaining int64
	readBytes int64
	closed    bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.remaining {
		n = r.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = 'x'
	}
	r.remaining -= n
	r.readBytes += n
	return int(n), nil
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

type repeatByteReader struct {
	b byte
}

func (r repeatByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

func TestRetrievalLLMClient(t *testing.T) {
	t.Run("successful response decoding", func(t *testing.T) {
		var gotPath, gotCT string
		client := &LLMClient{
			BaseURL: "http://upstream.test",
			Model:   "test-model",
			HTTPClient: stubHTTPClient{do: func(req *http.Request) (*http.Response, error) {
				gotPath = req.URL.Path
				gotCT = req.Header.Get("Content-Type")
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"model":"test-model","message":{"role":"assistant","content":"hello"},"done":true}`)),
				}, nil
			}},
		}
		got, err := client.ChatContext(context.Background(), []Message{{Role: "user", Content: "hi"}})
		if err != nil {
			t.Fatalf("ChatContext() error = %v", err)
		}
		if got != "hello" || gotPath != "/api/chat" || gotCT != "application/json" {
			t.Fatalf("got=(%q path=%q ct=%q), want (hello, /api/chat, application/json)", got, gotPath, gotCT)
		}
	})

	t.Run("context cancellation and deadline propagation", func(t *testing.T) {
		client := &LLMClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}},
		}

		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := client.ChatContext(cancelCtx, []Message{{Role: "user", Content: "hi"}}); !errors.Is(err, context.Canceled) {
			t.Errorf("ChatContext(canceled) error = %v, want context.Canceled", err)
		}

		deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), pastTime())
		defer cancelDeadline()
		if _, err := client.ChatContext(deadlineCtx, []Message{{Role: "user", Content: "hi"}}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ChatContext(deadline) error = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("timeout default and nil HTTPClient fallback", func(t *testing.T) {
		constructed := NewLLMClient("http://upstream.test", "m")
		hc, ok := constructed.HTTPClient.(*http.Client)
		if !ok || hc == nil {
			t.Fatalf("NewLLMClient().HTTPClient = %T, want non-nil *http.Client", constructed.HTTPClient)
		}
		if hc.Timeout != defaultHTTPTimeout {
			t.Fatalf("NewLLMClient() timeout = %v, want %v", hc.Timeout, defaultHTTPTimeout)
		}

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message":{"role":"assistant","content":"fallback-ok"},"done":true}`)
		}))
		defer ts.Close()

		client := &LLMClient{BaseURL: ts.URL, Model: "m", HTTPClient: nil}
		got, err := client.Chat(nil)
		if err != nil || got != "fallback-ok" {
			t.Fatalf("Chat() with nil HTTPClient = (%q, %v), want (fallback-ok, nil)", got, err)
		}
	})

	t.Run("response body exceeding 16 MiB rejected", func(t *testing.T) {
		client := &LLMClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(io.LimitReader(repeatByteReader{b: 'a'}, maxUpstreamResponseBytes+10)),
				}, nil
			}},
		}
		if _, err := client.ChatContext(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("ChatContext(oversized) error = %v, want size limit error", err)
		}
	})

	t.Run("non-2xx response drains at most maxErrorDrainBytes and closes body", func(t *testing.T) {
		body := &trackingReadCloser{remaining: maxErrorDrainBytes * 4}
		client := &LLMClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadGateway, Body: body}, nil
			}},
		}
		_, err := client.ChatContext(context.Background(), nil)
		if err == nil || !strings.Contains(err.Error(), "502") {
			t.Fatalf("ChatContext(502) error = %v, want status 502 error", err)
		}
		if !body.closed {
			t.Error("expected response body to be closed")
		}
		if body.readBytes > maxErrorDrainBytes {
			t.Errorf("drained %d bytes on non-2xx response, want <= %d", body.readBytes, maxErrorDrainBytes)
		}
	})

	t.Run("nil receiver returns error", func(t *testing.T) {
		var client *LLMClient
		if _, err := client.ChatContext(context.Background(), nil); err == nil {
			t.Fatal("expected error on nil LLMClient")
		}
	})

	t.Run("network error and malformed JSON", func(t *testing.T) {
		netErr := errors.New("connection refused")
		client := &LLMClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return nil, netErr
			}},
		}
		if _, err := client.ChatContext(context.Background(), nil); !errors.Is(err, netErr) {
			t.Errorf("ChatContext(network err) = %v, want %v", err, netErr)
		}

		badJSON := &LLMClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{not-json`)),
				}, nil
			}},
		}
		if _, err := badJSON.ChatContext(context.Background(), nil); err == nil {
			t.Error("expected error on malformed JSON response")
		}
	})
}

func TestRetrievalEmbeddingClient(t *testing.T) {
	t.Run("successful response decoding with eval count", func(t *testing.T) {
		var gotPath, gotCT string
		client := &EmbeddingClient{
			BaseURL: "http://upstream.test",
			Model:   "embed-model",
			HTTPClient: stubHTTPClient{do: func(req *http.Request) (*http.Response, error) {
				gotPath = req.URL.Path
				gotCT = req.Header.Get("Content-Type")
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"embeddings":[[0.25,0.75]],"prompt_eval_count":12}`)),
				}, nil
			}},
		}
		emb, count, err := client.EmbedWithEvalCountContext(context.Background(), "hello")
		if err != nil {
			t.Fatalf("EmbedWithEvalCountContext() error = %v", err)
		}
		if len(emb) != 2 || emb[0] != 0.25 || emb[1] != 0.75 || count == nil || *count != 12 {
			t.Fatalf("unexpected embedding result: emb=%v count=%v", emb, count)
		}
		if gotPath != "/api/embed" || gotCT != "application/json" {
			t.Fatalf("path=%q ct=%q, want (/api/embed, application/json)", gotPath, gotCT)
		}
	})

	t.Run("context cancellation and deadline propagation", func(t *testing.T) {
		client := &EmbeddingClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}},
		}

		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := client.EmbedContext(cancelCtx, "hi"); !errors.Is(err, context.Canceled) {
			t.Errorf("EmbedContext(canceled) error = %v, want context.Canceled", err)
		}

		deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), pastTime())
		defer cancelDeadline()
		if _, err := client.EmbedContext(deadlineCtx, "hi"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("EmbedContext(deadline) error = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("timeout default and nil HTTPClient fallback", func(t *testing.T) {
		constructed := NewEmbeddingClient("http://upstream.test", "m")
		hc, ok := constructed.HTTPClient.(*http.Client)
		if !ok || hc == nil {
			t.Fatalf("NewEmbeddingClient().HTTPClient = %T, want non-nil *http.Client", constructed.HTTPClient)
		}
		if hc.Timeout != defaultHTTPTimeout {
			t.Fatalf("NewEmbeddingClient() timeout = %v, want %v", hc.Timeout, defaultHTTPTimeout)
		}

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"embeddings":[[1,0]]}`)
		}))
		defer ts.Close()

		client := &EmbeddingClient{BaseURL: ts.URL, Model: "m", HTTPClient: nil}
		emb, err := client.Embed("hello")
		if err != nil || len(emb) != 2 || emb[0] != 1 {
			t.Fatalf("Embed() with nil HTTPClient = (%v, %v), want ([1 0], nil)", emb, err)
		}
	})

	t.Run("response body exceeding 16 MiB rejected", func(t *testing.T) {
		client := &EmbeddingClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(io.LimitReader(repeatByteReader{b: 'a'}, maxUpstreamResponseBytes+10)),
				}, nil
			}},
		}
		if _, err := client.EmbedContext(context.Background(), "hi"); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("EmbedContext(oversized) error = %v, want size limit error", err)
		}
	})

	t.Run("non-2xx response drains at most maxErrorDrainBytes and closes body", func(t *testing.T) {
		body := &trackingReadCloser{remaining: maxErrorDrainBytes * 4}
		client := &EmbeddingClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: body}, nil
			}},
		}
		_, err := client.EmbedContext(context.Background(), "hi")
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("EmbedContext(503) error = %v, want status 503 error", err)
		}
		if !body.closed {
			t.Error("expected response body to be closed")
		}
		if body.readBytes > maxErrorDrainBytes {
			t.Errorf("drained %d bytes on non-2xx response, want <= %d", body.readBytes, maxErrorDrainBytes)
		}
	})

	t.Run("nil receiver returns error", func(t *testing.T) {
		var client *EmbeddingClient
		if _, err := client.EmbedContext(context.Background(), "hi"); err == nil {
			t.Fatal("expected error on nil EmbeddingClient")
		}
	})

	t.Run("network error, malformed JSON, and invalid embedding count", func(t *testing.T) {
		netErr := errors.New("dial tcp timeout")
		client := &EmbeddingClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return nil, netErr
			}},
		}
		if _, err := client.EmbedContext(context.Background(), "hi"); !errors.Is(err, netErr) {
			t.Errorf("EmbedContext(network err) = %v, want %v", err, netErr)
		}

		badJSON := &EmbeddingClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{broken`)),
				}, nil
			}},
		}
		if _, err := badJSON.EmbedContext(context.Background(), "hi"); err == nil {
			t.Error("expected error on malformed JSON response")
		}

		wrongCount := &EmbeddingClient{
			BaseURL: "http://upstream.test",
			HTTPClient: stubHTTPClient{do: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"embeddings":[[1],[2]]}`)),
				}, nil
			}},
		}
		if _, err := wrongCount.EmbedContext(context.Background(), "hi"); err == nil || !strings.Contains(err.Error(), "expected 1 embedding") {
			t.Errorf("EmbedContext(2 embeddings) = %v, want count error", err)
		}
	})
}

func pastTime() time.Time {
	return time.Now().Add(-time.Second)
}
