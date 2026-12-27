package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// MCP JSON-RPC 2.0 structures
type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id,omitempty"`
	Result  any           `json:"result,omitempty"`
	Error   *jsonRPCError `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	mcpErrParseError     = -32700
	mcpErrInvalidRequest = -32600
	mcpErrMethodNotFound = -32601
	mcpErrInvalidParams  = -32602
	mcpErrInternalError  = -32603

	maxMCPMessageBytes = 1 * 1024 * 1024
	maxMCPOutputBytes  = 256 * 1024
)

// MCPServer exposes CodePilot repository intelligence tools via the Model Context Protocol (MCP).
type MCPServer struct {
	tools *CodePilotTools
	mu    sync.Mutex
}

func NewMCPServer(tools *CodePilotTools) *MCPServer {
	return &MCPServer{tools: tools}
}

func parseJSONRPCID(raw json.RawMessage) (id any, present bool, valid bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, true
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, true, true
	}
	var strID string
	if err := json.Unmarshal(trimmed, &strID); err == nil {
		return strID, true, true
	}
	var numID json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&numID); err == nil && dec.More() == false {
		if f, err := numID.Float64(); err == nil {
			return f, true, true
		}
	}
	return nil, true, false
}

// readLineBounded reads a single newline-delimited message up to maxBytes.
// Returns tooLong=true if the line exceeded maxBytes; the remainder of the line is discarded.
func readLineBounded(br *bufio.Reader, maxBytes int) (line []byte, tooLong bool, err error) {
	for {
		chunk, isPrefix, readErr := br.ReadLine()
		if len(chunk) > 0 {
			if len(line)+len(chunk) > maxBytes {
				tooLong = true
				for isPrefix && readErr == nil {
					_, isPrefix, readErr = br.ReadLine()
				}
				return nil, true, readErr
			}
			line = append(line, chunk...)
		}
		if !isPrefix || readErr != nil {
			return line, false, readErr
		}
	}
}

// Serve reads JSON-RPC messages from reader and writes responses to writer until EOF, write error, or context cancellation.
func (s *MCPServer) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	if s == nil || s.tools == nil {
		return fmt.Errorf("MCP server tools must not be nil")
	}
	if r == nil || w == nil {
		return fmt.Errorf("MCP server reader and writer must not be nil")
	}

	br := bufio.NewReaderSize(r, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawLine, tooLong, readErr := readLineBounded(br, maxMCPMessageBytes)
		if tooLong {
			if err := s.sendError(w, nil, mcpErrInvalidRequest, fmt.Sprintf("request exceeds maximum size of %d bytes", maxMCPMessageBytes)); err != nil {
				return err
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				return readErr
			}
			continue
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if len(bytes.TrimSpace(rawLine)) == 0 {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		trimmed := bytes.TrimSpace(rawLine)
		if trimmed[0] == '[' {
			if err := s.sendError(w, nil, mcpErrInvalidRequest, "batch requests are not supported"); err != nil {
				return err
			}
			continue
		}

		var req jsonRPCRequest
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			if err := s.sendError(w, nil, mcpErrParseError, fmt.Sprintf("parse error: %v", err)); err != nil {
				return err
			}
			continue
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			if err := s.sendError(w, nil, mcpErrParseError, "trailing data after JSON-RPC object"); err != nil {
				return err
			}
			continue
		}

		idVal, hasID, validID := parseJSONRPCID(req.ID)
		if !validID || req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
			respID := any(nil)
			if validID && hasID {
				respID = idVal
			}
			if err := s.sendError(w, respID, mcpErrInvalidRequest, "invalid JSON-RPC 2.0 request"); err != nil {
				return err
			}
			continue
		}

		// Per JSON-RPC 2.0, notifications (requests without id) must not receive a response.
		if !hasID {
			_ = s.handleRequest(ctx, &req, nil)
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			continue
		}

		resp := s.handleRequest(ctx, &req, idVal)
		if resp != nil {
			data, err := json.Marshal(resp)
			if err != nil {
				if err := s.sendError(w, idVal, mcpErrInternalError, "failed to encode response"); err != nil {
					return err
				}
				continue
			}
			if err := s.writeFrame(w, data); err != nil {
				return err
			}
		}

		if errors.Is(readErr, io.EOF) {
			return nil
		}
	}
}

func (s *MCPServer) handleRequest(ctx context.Context, req *jsonRPCRequest, id any) *jsonRPCResponse {
	if err := ctx.Err(); err != nil {
		return &jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &jsonRPCError{Code: mcpErrInternalError, Message: "request cancelled"},
		}
	}
	if s.tools == nil {
		return &jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &jsonRPCError{Code: mcpErrInternalError, Message: "MCP server tools are not initialized"},
		}
	}

	switch req.Method {
	case "initialize":
		if len(bytes.TrimSpace(req.Params)) > 0 {
			var initParams map[string]any
			if err := json.Unmarshal(req.Params, &initParams); err != nil {
				return &jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      id,
					Error:   &jsonRPCError{Code: mcpErrInvalidParams, Message: "initialize params must be a JSON object"},
				}
			}
		}
		return &jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "codepilot-mcp",
					"version": "1.0.0",
				},
			},
		}

	case "notifications/initialized":
		return nil

	case "ping":
		return &jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  map[string]any{},
		}

	case "tools/list":
		defs := s.tools.Definitions()
		toolList := make([]map[string]any, len(defs))
		for i, def := range defs {
			properties := make(map[string]any)
			required := make([]string, 0)
			for pName, pDef := range def.Parameters {
				properties[pName] = map[string]any{
					"type":        pDef.Type,
					"description": pDef.Description,
				}
				if pDef.Required {
					required = append(required, pName)
				}
			}

			toolList[i] = map[string]any{
				"name":        def.Name,
				"description": def.Description,
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": properties,
					"required":   required,
				},
			}
		}
		return &jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"tools": toolList,
			},
		}

	case "tools/call":
		trimmedParams := bytes.TrimSpace(req.Params)
		if len(trimmedParams) == 0 || trimmedParams[0] != '{' {
			return &jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &jsonRPCError{Code: mcpErrInvalidParams, Message: "tools/call params must be a JSON object"},
			}
		}
		var callParams struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		dec := json.NewDecoder(bytes.NewReader(trimmedParams))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&callParams); err != nil {
			return &jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error: &jsonRPCError{
					Code:    mcpErrInvalidParams,
					Message: fmt.Sprintf("invalid tools/call params: %v", err),
				},
			}
		}
		if strings.TrimSpace(callParams.Name) == "" {
			return &jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &jsonRPCError{Code: mcpErrInvalidParams, Message: "tools/call name must not be empty"},
			}
		}

		resultText, err := s.tools.ExecuteTool(callParams.Name, callParams.Arguments)
		if err != nil {
			return &jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Result: map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("Error: %s", sanitizeToolError(err))},
					},
					"isError": true,
				},
			}
		}
		if len(resultText) > maxMCPOutputBytes {
			resultText = resultText[:maxMCPOutputBytes] + "\n...[truncated]"
		}

		return &jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": resultText},
				},
			},
		}

	default:
		return &jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error: &jsonRPCError{
				Code:    mcpErrMethodNotFound,
				Message: fmt.Sprintf("method %q not found", req.Method),
			},
		}
	}
}

func sanitizeToolError(err error) string {
	msg := err.Error()
	if strings.Contains(msg, "open ") || strings.Contains(msg, "stat ") {
		if strings.Contains(msg, "permission denied") {
			return "permission denied"
		}
		if strings.Contains(msg, "no such file") {
			return "file not found"
		}
	}
	return msg
}

func (s *MCPServer) sendError(w io.Writer, id any, code int, msg string) error {
	resp := jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &jsonRPCError{
			Code:    code,
			Message: msg,
		},
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("marshal JSON-RPC error response: %w", err)
	}
	return s.writeFrame(w, data)
}

func (s *MCPServer) writeFrame(w io.Writer, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := w.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write JSON-RPC response: %w", err)
	}
	return nil
}
