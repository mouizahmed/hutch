package server

import (
	"errors"
	"net/http"

	"github.com/mouizahmed/hutch/internal/api"
)

func (s *Server) registerMCPOAuthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/mcp/oauth", s.withMachineAuth("admin", s.httpMCPOAuthList))
	mux.HandleFunc("POST /v1/mcp/oauth/start", s.withMachineAuth("admin", s.httpMCPOAuthStart))
	mux.HandleFunc("POST /v1/mcp/oauth/{id}/complete", s.withMachineAuth("admin", s.httpMCPOAuthComplete))
	mux.HandleFunc("DELETE /v1/mcp/oauth/{name}", s.withMachineAuth("admin", s.httpMCPOAuthLogout))
}

func (s *Server) httpMCPOAuthList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	if err != nil {
		writeErr(w, err)
		return
	}
	signIns, err := s.mcpOAuthSignIns(prof)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.MCPOAuthListResult{Profile: prof, SignIns: signIns})
}

func (s *Server) httpMCPOAuthStart(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.MCPOAuthStartParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.allowedProfile(r, p.Profile); err != nil {
		writeErr(w, err)
		return
	}
	res, err := s.startMCPOAuth(r.Context(), p)
	if err != nil {
		if errors.As(err, new(oauthInputError)) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpMCPOAuthComplete(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	body, err := decodeBody[oauthCompleteHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	var out api.MCPOAuthSignIn
	err = s.completeMCPOAuthByID(r.Context(), id, body.CallbackURL, &out)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) httpMCPOAuthLogout(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.logoutMCPOAuth(r.Context(), prof, r.PathValue("name")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
