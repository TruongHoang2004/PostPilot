// Package mcp implements a minimal Model Context Protocol server (JSON-RPC 2.0 over stdio)
// that exposes PostPilot's REST API as tools. It is a thin client: tenant isolation and RBAC
// stay enforced by the PostPilot API. Standard library only.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
)

const (
	serverName    = "postpilot-mcp"
	serverVersion = "0.2.0"
	latestProto   = "2025-11-25"
)

var supportedProtocols = map[string]bool{
	"2025-11-25": true,
	"2025-06-18": true,
	"2025-03-26": true,
	"2024-11-05": true,
}

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// Server dispatches MCP requests to the registered tools.
type Server struct {
	tools  []Tool
	byName map[string]Tool
	client *Client
	logger *slog.Logger
	mu     sync.Mutex // serialises writes to the output stream
}

// Options configures which tools a server registers.
type Options struct {
	ReadOnly bool // register no write tools
	// MediaRoots enables upload_media for files inside these directories. Empty: not registered.
	MediaRoots MediaRoots
	// UploadTickets registers request_upload, for servers that cannot read the user's disk.
	UploadTickets bool
}

// NewServer builds a server. With readOnly set, write tools are not registered at all.
func NewServer(client *Client, readOnly bool, logger *slog.Logger) *Server {
	return NewServerWithOptions(client, Options{ReadOnly: readOnly}, logger)
}

// NewServerWithOptions builds a server from opts.
func NewServerWithOptions(client *Client, opts Options, logger *slog.Logger) *Server {
	s := &Server{client: client, logger: logger, byName: map[string]Tool{}}
	tools := allTools()
	if len(opts.MediaRoots) > 0 {
		tools = append(tools, uploadMediaTool(opts.MediaRoots))
	}
	if opts.UploadTickets {
		tools = append(tools, requestUploadTool())
	}
	for _, t := range tools {
		if opts.ReadOnly && t.Write {
			continue
		}
		s.tools = append(s.tools, t)
		s.byName[t.Name] = t
	}
	return s
}

// Serve reads newline-delimited JSON-RPC messages from in and writes responses to out
// until in is closed or ctx is cancelled. Nothing but protocol messages may go to out.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	r := bufio.NewReaderSize(in, 1<<20)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			s.handleLine(ctx, line, out)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *Server) handleLine(ctx context.Context, line []byte, out io.Writer) {
	if resp, ok := s.handleMessage(ctx, line); ok {
		s.write(out, resp)
	}
}

// HandleMessage processes one JSON-RPC message (as received in an HTTP POST body) and returns the
// encoded response. ok is false when the message needs no response (a notification, or a response
// from the client).
func (s *Server) HandleMessage(ctx context.Context, msg []byte) (out []byte, ok bool) {
	resp, ok := s.handleMessage(ctx, msg)
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(resp)
	if err != nil {
		s.logger.Error("marshal response failed", "error", err)
		b = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal error"}}`)
	}
	return b, true
}

func (s *Server) handleMessage(ctx context.Context, line []byte) (response, bool) {
	trimmed := trimSpace(line)
	if len(trimmed) == 0 {
		return response{}, false
	}
	var req request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{codeParse, "parse error"}}, true
	}
	isNotification := len(req.ID) == 0
	if req.Method == "" {
		if !isNotification {
			return response{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{codeInvalidRequest, "missing method"}}, true
		}
		return response{}, false
	}
	result, rerr := s.dispatch(ctx, req)
	if isNotification {
		return response{}, false
	}
	resp := response{JSONRPC: "2.0", ID: req.ID}
	if rerr != nil {
		resp.Error = rerr
	} else {
		if result == nil {
			result = map[string]any{}
		}
		resp.Result = result
	}
	return resp, true
}

// SupportsProtocol reports whether version is a protocol revision this server speaks.
func SupportsProtocol(version string) bool { return supportedProtocols[version] }

func (s *Server) dispatch(ctx context.Context, req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := latestProto
		if supportedProtocols[p.ProtocolVersion] {
			version = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": serverName, "version": serverVersion},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			list = append(list, map[string]any{
				"name":        t.Name,
				"title":       t.title(),
				"description": t.Description,
				"inputSchema": t.schema(),
				"annotations": t.annotations(),
			})
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return nil, &rpcError{codeInvalidParams, "tools/call requires a tool name"}
		}
		tool, ok := s.byName[p.Name]
		if !ok {
			return nil, &rpcError{codeInvalidParams, "unknown tool: " + p.Name}
		}
		return s.callTool(ctx, tool, p.Arguments), nil
	default:
		return nil, &rpcError{codeMethodNotFound, "method not found: " + req.Method}
	}
}

func (s *Server) callTool(ctx context.Context, t Tool, raw json.RawMessage) toolResult {
	args := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return errResult("arguments must be a JSON object")
		}
	}
	text, err := t.run(ctx, s.client, args)
	if err != nil {
		return errResult(err.Error())
	}
	return toolResult{Content: []textContent{{Type: "text", Text: text}}}
}

func errResult(msg string) toolResult {
	return toolResult{Content: []textContent{{Type: "text", Text: msg}}, IsError: true}
}

func (s *Server) write(out io.Writer, resp response) {
	b, err := json.Marshal(resp)
	if err != nil {
		s.logger.Error("marshal response failed", "error", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := out.Write(append(b, '\n')); err != nil {
		s.logger.Error("write response failed", "error", err)
	}
}

func trimSpace(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r' || b[start] == '\n') {
		start++
	}
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r' || b[end-1] == '\n') {
		end--
	}
	return b[start:end]
}
