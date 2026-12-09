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
}

// Forward sends one MCP message to another Hutch MCP server and returns its
// reply, which is empty for a notification.
type Forward func(ctx context.Context, msg []byte) ([]byte, error)

// NewProxy is a Server that answers each message by forwarding it, so a
// client's transport (stdio, HTTP) can serve hutchd's own MCP server.
func NewProxy(f Forward) *Server {
	return &Server{forward: f}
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
		resp, err := s.forward(ctx, trimmed)
		if err != nil {
			return marshalRPCError(req.ID, errCodeInternalError, err.Error()), !isNotification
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
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	type readItem struct {
		line []byte
		err  error
	}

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
	writeLine := func(payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		buf := make([]byte, len(payload)+1)
		copy(buf, payload)
		buf[len(payload)] = '\n'
		_, err := w.Write(buf)
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case item, ok := <-lines:
			if !ok {
				return nil
			}
			if trimmed := bytes.TrimSpace(item.line); len(trimmed) > 0 {
				if resp, hasResp := s.HandleMessage(ctx, trimmed); hasResp {
					if err := writeLine(resp); err != nil {
						return err
					}
				}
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
