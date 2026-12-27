package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestMCPProtocol_SyntaxVsInvalidRequest(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	cases := []struct {
		name     string
		input    string
		wantCode int
	}{
		{"malformed json", `{bad json`, mcpErrParseError},
		{"trailing tokens", `{"jsonrpc":"2.0","id":1,"method":"ping"} 123`, mcpErrParseError},
		{"unknown envelope field", `{"jsonrpc":"2.0","id":1,"method":"ping","extra":1}`, mcpErrInvalidRequest},
		{"wrong method type", `{"jsonrpc":"2.0","id":1,"method":123}`, mcpErrInvalidRequest},
		{"wrong jsonrpc type", `{"jsonrpc":2.0,"id":1,"method":"ping"}`, mcpErrInvalidRequest},
		{"wrong jsonrpc version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, mcpErrInvalidRequest},
		{"json primitive null", `null`, mcpErrInvalidRequest},
		{"json primitive number", `42`, mcpErrInvalidRequest},
		{"json batch array", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, mcpErrInvalidRequest},
		{"malformed batch array", `[bad`, mcpErrParseError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := srv.Serve(context.Background(), strings.NewReader(tc.input+"\n"), &out); err != nil {
				t.Fatalf("Serve() error = %v", err)
			}
			var resp jsonRPCResponse
			if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
				t.Fatalf("unmarshal response %q: %v", out.String(), err)
			}
			if resp.Error == nil || resp.Error.Code != tc.wantCode {
				t.Fatalf("got error %+v, want code %d (raw=%s)", resp.Error, tc.wantCode, out.String())
			}
		})
	}
}

func TestMCPProtocol_IDPrecisionLossless(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	// 9007199254740993 = 2^53 + 1 (loses precision if converted through float64).
	const largeID = "9007199254740993"
	const largeNegID = "-9007199254740993"
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":` + largeID + `,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":` + largeNegID + `,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":"req-abc","method":"ping"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d responses, want 3:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"id":`+largeID) {
		t.Errorf("large positive integer ID lost precision: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"id":`+largeNegID) {
		t.Errorf("large negative integer ID lost precision: %s", lines[1])
	}
	if !strings.Contains(lines[2], `"id":"req-abc"`) {
		t.Errorf("string ID not preserved: %s", lines[2])
	}
}

func TestMCPProtocol_InitializeParamsMustBeObject(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	invalid := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":null}`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":[]}`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":"str"}`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":123}`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":true}`,
	}
	for _, line := range invalid {
		var out bytes.Buffer
		if err := srv.Serve(context.Background(), strings.NewReader(line+"\n"), &out); err != nil {
			t.Fatalf("Serve(%s) error = %v", line, err)
		}
		var resp jsonRPCResponse
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
			t.Fatalf("unmarshal %q: %v", out.String(), err)
		}
		if resp.Error == nil || resp.Error.Code != mcpErrInvalidRequest {
			t.Errorf("initialize %s got %+v, want -32600", line, resp.Error)
		}
	}

	// Valid initialize with empty object still succeeds.
	var okOut bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n"), &okOut); err != nil {
		t.Fatalf("valid initialize error = %v", err)
	}
	var okResp jsonRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(okOut.Bytes()), &okResp); err != nil || okResp.Error != nil {
		t.Fatalf("valid initialize failed: %s (%v)", okOut.String(), err)
	}
}

func TestMCPProtocol_ToolsListDeterministicOrder(t *testing.T) {
	_, tools := setupTestRepositoryForTools(t)
	srv := NewMCPServer(tools)

	req := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	var first string
	for i := 0; i < 10; i++ {
		var out bytes.Buffer
		if err := srv.Serve(context.Background(), strings.NewReader(req), &out); err != nil {
			t.Fatalf("Serve() iteration %d error = %v", i, err)
		}
		if i == 0 {
			first = out.String()
		} else if out.String() != first {
			t.Fatalf("tools/list output changed on iteration %d:\nfirst: %s\ngot:   %s", i, first, out.String())
		}
	}
}

func TestMCPProtocol_SanitizeRepositoryRootErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"open root path leak", errors.New("open repository root: open /Users/alice/secret-repo: not a directory"), "repository access failed"},
		{"open root permission", errors.New("open repository root: open /Users/alice/secret-repo: permission denied"), "repository access failed"},
		{"file permission", errors.New(`open file "auth.go": permission denied`), "permission denied"},
		{"file not found", errors.New(`open file "missing.go": no such file or directory`), "file not found"},
		{"generic file io error", errors.New(`open file "x.go": /Users/alice/secret: input/output error`), "file access failed"},
		{"directory error", errors.New(`stat file "dir": is a directory`), "path is a directory"},
		{"safe validation message", errors.New(`unknown tool "bogus"`), `unknown tool "bogus"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeToolError(tc.err)
			if got != tc.want {
				t.Errorf("sanitizeToolError(%q) = %q, want %q", tc.err, got, tc.want)
			}
			if strings.Contains(got, "/Users/alice") {
				t.Errorf("sanitized error leaked absolute host path: %q", got)
			}
		})
	}
}
