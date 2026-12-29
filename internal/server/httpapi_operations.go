package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) registerOperationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/operations", s.withAuth("boxes:read", s.httpOperations))
	mux.HandleFunc("GET /v1/operations/{id}", s.withAuth("boxes:read", s.httpOperation))
	mux.HandleFunc("POST /v1/operations/{id}/cancel", s.withAuth("boxes:write", s.httpOperationCancel(false)))
	mux.HandleFunc("POST /v1/operations/{id}/give-up", s.withAuth("boxes:write", s.httpOperationCancel(true)))
}

// detachable is r's context, marked when it asks with Prefer: respond-async
// (RFC 7240) for the operation's ID rather than its result.
func detachable(r *http.Request) context.Context {
	if respondAsync(r) {
		return detach(r.Context())
	}
	return r.Context()
}

func respondAsync(r *http.Request) bool {
	for _, header := range r.Header.Values("Prefer") {
		for _, p := range strings.Split(header, ",") {
			p, _, _ = strings.Cut(p, ";")
			if strings.EqualFold(strings.TrimSpace(p), "respond-async") {
				return true
			}
		}
	}
	return false
}

func writeAccepted(w http.ResponseWriter, body any) {
	w.Header().Set("Preference-Applied", "respond-async")
	writeJSON(w, http.StatusAccepted, body)
}

// writeStarted answers a detached create, and says whether err was that.
func writeStarted(w http.ResponseWriter, err error) bool {
	var started *opStarted
	if !errors.As(err, &started) {
		return false
	}
	if started.replayed {
		w.Header().Set(idempotentReplayHeader, "true")
	}
	writeAccepted(w, api.OperationStarted{Operation: started.id})
	return true
}

func ownsOp(tok *api.APIToken, o api.Operation) bool { return o.Owner != "" && o.Owner == tok.ID }

func opVisible(tok *api.APIToken, o api.Operation) bool {
	if ownsOp(tok, o) {
		return true
	}
	if o.Box != "" {
		return tok.AllowsBox(o.Box)
	}
	return len(tok.Boxes) == 0
}

func (s *Server) opVisibleForToken(tok *api.APIToken, o api.Operation) bool {
	if !opVisible(tok, o) {
		return false
	}
	if tok.Environment == "" || ownsOp(tok, o) {
		return true
	}
	if o.Environment != "" {
		return tok.AllowsEnvironment(o.Environment)
	}
	if o.Box != "" {
		return s.boxEnvironmentAllowed(tok, o.Box)
	}
	return false
}

// visibleOp is operation id as the token may see it; one it may not is as good as none.
func (s *Server) visibleOp(tok *api.APIToken, id string) (*operation, api.Operation, error) {
	op, info, err := s.findOp(id)
	if err == nil && !s.opVisibleForToken(tok, info) {
		err = rpc.Errorf(rpc.NotFound, "no operation %q", id)
	}
	return op, info, err
}

func (s *Server) httpOperations(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	all := r.URL.Query().Get("all")
	ops, err := s.listOps(all == "1" || strings.EqualFold(all, "true"), r.URL.Query().Get("environment"))
	if err != nil {
		writeErr(w, err)
		return
	}
	out := make([]api.Operation, 0, len(ops))
	for _, o := range ops {
		if s.opVisibleForToken(tok, o) {
			out = append(out, o)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) httpOperation(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	op, info, err := s.visibleOp(tok, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !wantsSSE(r) {
		writeJSON(w, http.StatusOK, info)
		return
	}
	stream := newSSEOpStream(w, r)
	stream.Operation(info.ID)
	if op != nil {
		if !stream.follow(r.Context(), op) {
			return
		}
		info = op.snapshot()
	} else {
		chunks, err := s.store.opOutput(info.ID)
		if err != nil {
			log.Printf("operation %s: read its output: %v", info.ID, err)
		}
		for _, c := range chunks {
			stream.emitLog(c)
		}
	}
	switch info.State {
	case api.OperationDone:
		stream.DoneRaw(info.Result)
	case api.OperationRunning: // recorded as running by a hutchd that has since stopped
		stream.Error(errors.New(opInterrupted))
	default:
		msg := info.Error
		if msg == "" {
			msg = string(info.State)
		}
		stream.Error(errors.New(msg))
	}
}

func (s *Server) httpOperationCancel(waitingOnly bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
		id := r.PathValue("id")
		if _, _, err := s.visibleOp(tok, id); err != nil {
			writeErr(w, err)
			return
		}
		info, err := s.cancelOp(r.Context(), id, waitingOnly)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
}
