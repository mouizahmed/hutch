package mcpserver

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

const (
	errCodeParseError     = -32700
	errCodeInvalidRequest = -32600
	errCodeMethodNotFound = -32601
	errCodeInvalidParams  = -32602
	errCodeInternalError  = -32603
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type initializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    serverCapabilities `json:"capabilities"`
	ServerInfo      serverInfo         `json:"serverInfo"`
}

type serverCapabilities struct {
	Tools     map[string]any `json:"tools"`
	Resources map[string]any `json:"resources"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type resourceDefinition struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

type resourceTemplateDefinition struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

type resourceContents struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text"`
}

// Server is a transport-agnostic MCP JSON-RPC 2.0 server for Hutch.
type Server struct {
	backend       Backend
	serverVersion string
	forward       Forward
	local         []LocalTool
}

// LocalTool is a tool a proxy serves itself instead of forwarding: one that
// works on the computer the proxy runs on, such as moving its checkout into a
// box. Call's result becomes the tool's JSON result; its error, the tool's error.
type LocalTool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Call        func(ctx context.Context, args json.RawMessage) (any, error)
}

// Forward sends one MCP message to another Hutch MCP server and returns its
// reply, which is empty for a notification.
type Forward func(ctx context.Context, msg []byte) ([]byte, error)

// NewProxy is a Server that answers each message by forwarding it, so a
// client's transport (stdio, HTTP) can serve hutchd's own MCP server, adding
// the local tools to it.
func NewProxy(f Forward, local ...LocalTool) *Server {
	return &Server{forward: f, local: local}
}

// New constructs a new MCP Server backed by backend.
func New(backend Backend, serverVersion string) *Server {
	if strings.TrimSpace(serverVersion) == "" {
		serverVersion = "dev"
	}
	return &Server{
		backend:       backend,
		serverVersion: serverVersion,
	}
}

// HandleMessage processes a single JSON-RPC 2.0 request or notification.
// For notifications (no id), it returns (nil, false).
// For requests or protocol errors, it returns the serialized JSON-RPC response and true.
func (s *Server) HandleMessage(ctx context.Context, raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return marshalRPCError(nil, errCodeParseError, "empty JSON-RPC message"), true
	}

	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return marshalRPCError(nil, errCodeParseError, "parse error: "+err.Error()), true
	}

	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	if s.forward != nil {
		if req.Method == "tools/call" {
			if resp, ok := s.callLocal(ctx, req); ok {
				return resp, !isNotification
			}
		}
		resp, err := s.forward(ctx, trimmed)
		if err != nil {
			return marshalRPCError(req.ID, errCodeInternalError, err.Error()), !isNotification
		}
		if req.Method == "tools/list" {
			resp = s.withLocalTools(resp)
		}
		return resp, len(bytes.TrimSpace(resp)) > 0
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		return marshalRPCError(req.ID, errCodeInvalidRequest, "invalid JSON-RPC 2.0 request"), true
	}

	switch req.Method {
	case "notifications/initialized", "notifications/cancelled":
		if isNotification {
			return nil, false
		}
		return marshalRPCResult(req.ID, map[string]any{}), true

	case "initialize":
		res := initializeResult{
			ProtocolVersion: ProtocolVersion,
			Capabilities: serverCapabilities{
				Tools:     map[string]any{},
				Resources: map[string]any{},
			},
			ServerInfo: serverInfo{
				Name:    "hutch",
				Version: s.serverVersion,
			},
		}
		if isNotification {
			return nil, false
		}
		return marshalRPCResult(req.ID, res), true

	case "ping":
		if isNotification {
			return nil, false
		}
		return marshalRPCResult(req.ID, map[string]any{}), true

	case "tools/list":
		if isNotification {
			return nil, false
		}
		return marshalRPCResult(req.ID, map[string]any{
			"tools": toolDefinitions(),
		}), true

	case "tools/call":
		res, rpcErr := s.handleToolCall(ctx, req.Params)
		if isNotification {
			return nil, false
		}
		if rpcErr != nil {
			return marshalRPCError(req.ID, rpcErr.Code, rpcErr.Message), true
		}
		return marshalRPCResult(req.ID, res), true

	case "resources/list":
		if isNotification {
			return nil, false
		}
		return marshalRPCResult(req.ID, map[string]any{
			"resources": []resourceDefinition{
				{
					URI:         "hutch://boxes",
					Name:        "boxes",
					Description: "List of all Hutch sandboxes.",
					MimeType:    "application/json",
				},
			},
		}), true

	case "resources/templates/list":
		if isNotification {
			return nil, false
		}
		return marshalRPCResult(req.ID, map[string]any{
			"resourceTemplates": []resourceTemplateDefinition{
				{
					URITemplate: "hutch://boxes/{id}",
					Name:        "box",
					Description: "Details for a specific Hutch sandbox by ID.",
					MimeType:    "application/json",
				},
			},
		}), true

	case "resources/read":
		res, rpcErr := s.handleResourceRead(ctx, req.Params)
		if isNotification {
			return nil, false
		}
		if rpcErr != nil {
			return marshalRPCError(req.ID, rpcErr.Code, rpcErr.Message), true
		}
		return marshalRPCResult(req.ID, res), true

	default:
		if isNotification {
			return nil, false
		}
		return marshalRPCError(req.ID, errCodeMethodNotFound, fmt.Sprintf("method not found: %s", req.Method)), true
	}
}

// callLocal answers a tools/call for one of the local tools; ok is false for
// any other tool.
func (s *Server) callLocal(ctx context.Context, req rpcRequest) (resp []byte, ok bool) {
	var params toolCallParams
	if json.Unmarshal(req.Params, &params) != nil {
		return nil, false
	}
	for _, t := range s.local {
		if t.Name != params.Name {
			continue
		}
		args := params.Arguments
		if len(bytes.TrimSpace(args)) == 0 || bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
			args = json.RawMessage(`{}`)
		}
		out, err := t.Call(ctx, args)
		if err != nil {
			return marshalRPCResult(req.ID, toolErrorResult(err)), true
		}
		return marshalRPCResult(req.ID, toolJSONResult(out, out, false)), true
	}
	return nil, false
}

// withLocalTools adds the local tools to a forwarded tools/list reply.
func (s *Server) withLocalTools(resp []byte) []byte {
	if len(s.local) == 0 {
		return resp
	}
	var msg map[string]json.RawMessage
	if json.Unmarshal(resp, &msg) != nil || msg["result"] == nil {
		return resp
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(msg["result"], &result) != nil {
		return resp
	}
	var tools []json.RawMessage
	if json.Unmarshal(result["tools"], &tools) != nil {
		return resp
	}
	for _, t := range s.local {
		b, err := json.Marshal(toolDefinition{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
		if err != nil {
			return resp
		}
		tools = append(tools, b)
	}
	var err error
	if result["tools"], err = json.Marshal(tools); err != nil {
		return resp
	}
	if msg["result"], err = json.Marshal(result); err != nil {
		return resp
	}
	out, err := json.Marshal(msg)
	if err != nil {
		return resp
	}
	return out
}

func (s *Server) handleResourceRead(ctx context.Context, rawParams json.RawMessage) (map[string]any, *rpcError) {
	if len(bytes.TrimSpace(rawParams)) == 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "missing params for resources/read"}
	}
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "invalid resources/read params: " + err.Error()}
	}
	uri := strings.TrimSpace(params.URI)
	if uri == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "uri is required"}
	}
	if s.backend == nil {
		return nil, &rpcError{Code: errCodeInternalError, Message: "mcp backend is not configured"}
	}

	if uri == "hutch://boxes" {
		boxes, err := s.backend.ListBoxes(ctx)
		if err != nil {
			return nil, &rpcError{Code: errCodeInternalError, Message: err.Error()}
		}
		if boxes == nil {
			boxes = []BoxInfo{}
		}
		b, err := json.Marshal(boxes)
		if err != nil {
			return nil, &rpcError{Code: errCodeInternalError, Message: err.Error()}
		}
		return map[string]any{
			"contents": []resourceContents{
				{
					URI:      uri,
					MimeType: "application/json",
					Text:     string(b),
				},
			},
		}, nil
	}

	const boxPrefix = "hutch://boxes/"
	if strings.HasPrefix(uri, boxPrefix) {
		id := strings.TrimPrefix(uri, boxPrefix)
		if id == "" || strings.Contains(id, "/") {
			return nil, &rpcError{Code: errCodeInvalidParams, Message: fmt.Sprintf("invalid box resource URI: %s", uri)}
		}
		box, err := s.backend.GetBox(ctx, id)
		if err != nil {
			return nil, &rpcError{Code: errCodeInternalError, Message: err.Error()}
		}
		b, err := json.Marshal(box)
		if err != nil {
			return nil, &rpcError{Code: errCodeInternalError, Message: err.Error()}
		}
		return map[string]any{
			"contents": []resourceContents{
				{
					URI:      uri,
					MimeType: "application/json",
					Text:     string(b),
				},
			},
		}, nil
	}

	return nil, &rpcError{Code: errCodeInvalidParams, Message: fmt.Sprintf("unknown resource URI: %s", uri)}
}

// ServeStdio serves newline-delimited JSON-RPC 2.0 messages over r and w.
// It uses bufio.Reader without a fixed line length cap so large payloads work cleanly.
// Each request runs on its own, so a long call (hutch_wait) doesn't hold up the
// rest, and replies come as they finish; notifications/cancelled ends a request
// and drops its reply.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	type readItem struct {
		line []byte
		err  error
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	br := bufio.NewReader(r)
	lines := make(chan readItem, 1)
	done := make(chan struct{})
	defer close(done)

	go func() {
		defer close(lines)
		for {
			line, err := br.ReadBytes('\n')
			select {
			case lines <- readItem{line: line, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var writeMu sync.Mutex
	writeLine := func(payload []byte) {
		writeMu.Lock()
		defer writeMu.Unlock()
		buf := make([]byte, len(payload)+1)
		copy(buf, payload)
		buf[len(payload)] = '\n'
		if _, err := w.Write(buf); err != nil {
			stop(err)
		}
	}

	var (
		calls    sync.WaitGroup
		mu       sync.Mutex
		inFlight = map[string]context.CancelFunc{}
	)
	defer calls.Wait()
	handle := func(msg []byte) {
		var head struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				RequestID json.RawMessage `json:"requestId"`
			} `json:"params"`
		}
		_ = json.Unmarshal(msg, &head)
		if head.Method == "notifications/cancelled" && len(head.Params.RequestID) > 0 {
			mu.Lock()
			if cancel := inFlight[string(normalizeID(head.Params.RequestID))]; cancel != nil {
				cancel()
			}
			mu.Unlock()
		}
		cctx, cancel := context.WithCancel(ctx)
		key := ""
		if len(bytes.TrimSpace(head.ID)) > 0 {
			key = string(normalizeID(head.ID))
			mu.Lock()
			inFlight[key] = cancel
			mu.Unlock()
		}
		calls.Add(1)
		go func() {
			defer calls.Done()
			defer cancel()
			resp, hasResp := s.HandleMessage(cctx, msg)
			if key != "" {
				mu.Lock()
				delete(inFlight, key)
				mu.Unlock()
			}
			if hasResp && cctx.Err() == nil {
				writeLine(resp)
			}
		}()
	}

	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case item, ok := <-lines:
			if !ok {
				return nil
			}
			if trimmed := bytes.TrimSpace(item.line); len(trimmed) > 0 {
				handle(trimmed)
			}
			if item.err != nil {
				if errors.Is(item.err, io.EOF) {
					return nil
				}
				return item.err
			}
		}
	}
}

func normalizeID(id json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 {
		return json.RawMessage("null")
	}
	return trimmed
}

func marshalRPCResult(id json.RawMessage, result any) []byte {
	b, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      normalizeID(id),
		Result:  result,
	})
	if err != nil {
		return marshalRPCError(id, errCodeInternalError, "failed to marshal response: "+err.Error())
	}
	return b
}

func marshalRPCError(id json.RawMessage, code int, message string) []byte {
	b, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      normalizeID(id),
		Error: &rpcError{
			Code:    code,
			Message: message,
		},
	})
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal error"}}`)
	}
	return b
}
