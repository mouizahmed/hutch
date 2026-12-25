package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// providerBody is the part of a CLI request that is its /v1 route's body, a T:
// the rest is in its path and query, and a route refuses a field it lacks.
func providerBody[T any](raw json.RawMessage) ([]byte, error) {
	var body T
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	return json.Marshal(body)
}

// providerRPC invokes the same provider handlers as /v1, preserving their
// validation, authorization and error semantics over the local RPC transport.
func (s *Server) providerRPC(handler func(http.ResponseWriter, *http.Request, *api.APIToken), pathField string, bodyOf func(json.RawMessage) ([]byte, error)) rpc.Handler {
	return func(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
		var p struct {
			Name    string `json:"name"`
			Profile string `json:"profile"`
			Agent   string `json:"agent"`
			Account string `json:"account"`
			Hint    string `json:"hint"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, rpc.Errorf(rpc.Invalid, "invalid parameters: %v", err)
		}
		body, err := bodyOf(raw)
		if err != nil {
			return nil, rpc.Errorf(rpc.Invalid, "invalid parameters: %v", err)
		}
		q := url.Values{"profile": {p.Profile}, "agent": {p.Agent}, "account": {p.Account}, "hint": {p.Hint}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/?"+q.Encode(), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.SetPathValue(pathField, p.Name)
		w := &providerResponse{header: make(http.Header)}
		handler(w, req, nil)
		if w.status >= 400 {
			var e struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			if err := json.Unmarshal(w.body.Bytes(), &e); err != nil {
				return nil, fmt.Errorf("provider request failed: %w", err)
			}
			switch rpc.Kind(e.Code) {
			case rpc.Invalid, rpc.NotFound, rpc.Conflict, rpc.Forbidden, rpc.Unavailable:
				return nil, rpc.Errorf(rpc.Kind(e.Code), "%s", e.Error)
			default:
				return nil, fmt.Errorf("%s", e.Error)
			}
		}
		return json.RawMessage(w.body.Bytes()), nil
	}
}

type providerResponse struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *providerResponse) Header() http.Header         { return w.header }
func (w *providerResponse) WriteHeader(status int)      { w.status = status }
func (w *providerResponse) Write(p []byte) (int, error) { return w.body.Write(p) }
