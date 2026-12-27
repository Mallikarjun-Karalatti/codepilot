package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// countingNoNewlineReader produces an endless stream of bytes without newlines
// while tracking total bytes read.
type countingNoNewlineReader struct {
	total int64
}

func (r *countingNoNewlineReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	r.total += int64(len(p))
	return len(p), nil
}

// cancelAfterNReadsReader cancels ctx after the specified number of Read calls.
type cancelAfterNReadsReader struct {
	reads  int
	cancel context.CancelFunc
	limit  int
}

func (r *cancelAfterNReadsReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == r.limit && r.cancel != nil {
		r.cancel()
	}
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func TestMCPFraming_OversizedLineWithNewlineRecovers(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	oversized := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"p":"` + strings.Repeat("a", maxMCPMessageBytes+64) + `"}}`
	input := oversized + "\n" + `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve() error = %v, want nil", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d responses, want 2:\n%s", len(lines), out.String())
	}
	var errResp jsonRPCResponse
	if err := json.Unmarshal([]byte(lines[0]), &errResp); err != nil {
		t.Fatalf("unmarshal error response: %v", err)
	}
	if errResp.Error == nil || errResp.Error.Code != mcpErrInvalidRequest {
		t.Fatalf("expected invalid request (-32600), got %+v", errResp.Error)
	}
	var pingResp jsonRPCResponse
	if err := json.Unmarshal([]byte(lines[1]), &pingResp); err != nil || pingResp.Error != nil {
		t.Fatalf("expected valid ping response after oversized line, got %q (%v)", lines[1], err)
	}
}

func TestMCPFraming_OversizedStreamWithoutNewlineTerminatesBoundedly(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	reader := &countingNoNewlineReader{}
	var out bytes.Buffer
	err := srv.Serve(context.Background(), reader, &out)
	if !errors.Is(err, errMCPFrameTooLarge) {
		t.Fatalf("Serve() error = %v, want errMCPFrameTooLarge", err)
	}

	// Must stop shortly after maxMCPMessageBytes + maxMCPDiscardBytes (allow one bufio chunk slack).
	maxAllowedReads := int64(maxMCPMessageBytes + maxMCPDiscardBytes + 128*1024)
	if reader.total > maxAllowedReads {
		t.Fatalf("read %d bytes from unbounded stream, want <= %d", reader.total, maxAllowedReads)
	}

	var resp jsonRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("unmarshal error response: %v (output=%q)", err, out.String())
	}
	if resp.Error == nil || resp.Error.Code != mcpErrInvalidRequest || !strings.Contains(resp.Error.Message, "closing transport") {
		t.Fatalf("unexpected error response: %+v", resp.Error)
	}
}

func TestMCPFraming_ConsecutiveValidMessages(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d responses, want 2", len(lines))
	}
	for i, line := range lines {
		var resp jsonRPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil || resp.Error != nil {
			t.Errorf("message %d failed: %q (%v)", i+1, line, err)
		}
	}
}

func TestMCPFraming_EOFDuringOversizedMessage(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	// No trailing newline; EOF arrives after exceeding maxMCPMessageBytes.
	input := strings.Repeat("b", maxMCPMessageBytes+2048)
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve() error = %v, want nil on EOF", err)
	}
	var resp jsonRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("unmarshal error response: %v", err)
	}
	if resp.Error == nil || resp.Error.Code != mcpErrInvalidRequest {
		t.Fatalf("expected invalid request (-32600), got %+v", resp.Error)
	}
}

func TestMCPFraming_ContextCancellationDuringFramingAndDiscard(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	t.Run("cancelled while accumulating", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &cancelAfterNReadsReader{limit: 3, cancel: cancel}
		err := srv.Serve(ctx, r, &bytes.Buffer{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve() error = %v, want context.Canceled", err)
		}
	})

	t.Run("cancelled while discarding oversized remainder", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// 1 MiB / 64 KiB = 16 reads to cross maxMCPMessageBytes; cancel shortly after discard begins.
		r := &cancelAfterNReadsReader{limit: 20, cancel: cancel}
		err := srv.Serve(ctx, r, &bytes.Buffer{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve() error = %v, want context.Canceled", err)
		}
	})

	t.Run("read error is sanitized without exposing reader internals", func(t *testing.T) {
		errReader := &errAfterEmptyReader{err: errors.New("/secret/internal/path: disk error")}
		err := srv.Serve(context.Background(), errReader, &bytes.Buffer{})
		if err == nil || strings.Contains(err.Error(), "/secret/internal/path") {
			t.Fatalf("Serve() error leaked internal details: %v", err)
		}
	})
}

type errAfterEmptyReader struct {
	err error
}

func (r *errAfterEmptyReader) Read([]byte) (int, error) {
	return 0, r.err
}

var _ io.Reader = (*countingNoNewlineReader)(nil)
