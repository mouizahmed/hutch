package server

import (
	"errors"
	"net/http"

	"github.com/mouizahmed/hutch/internal/api"
)

func (s *Server) registerMCPRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/mcp", s.withMachineAuth("admin", s.httpMCPList))
	mux.HandleFunc("PUT /v1/mcp/{name}", s.withMachineAuth("admin", s.httpMCPPut))
	mux.HandleFunc("DELETE /v1/mcp/{name}", s.withMachineAuth("admin", s.httpMCPRm))
	mux.HandleFunc("GET /v1/mcp/found", s.withMachineAuth("admin", s.httpMCPFound))
	mux.HandleFunc("POST /v1/mcp/found/promote", s.withMachineAuth("admin", s.httpMCPPromote))
}

func (s *Server) httpMCPList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	if err != nil {
		writeErr(w, err)
		return
	}
	res, err := s.mcpSharedList(prof, r.URL.Query().Get("environment"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpMCPPut(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.MCPPutParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.allowedProfile(r, p.Profile); err != nil {
		writeErr(w, err)
		return
	}
	p.Name = r.PathValue("name")
	res, err := s.mcpSharedPut(r.Context(), p)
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

func (s *Server) httpMCPRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.mcpSharedRm(r.Context(), prof, r.PathValue("name")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) httpMCPFound(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	if err != nil {
		writeErr(w, err)
		return
	}
	res, err := s.mcpFoundList(prof, r.URL.Query().Get("agent"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpMCPPromote(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.MCPPromoteParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.allowedProfile(r, p.Profile); err != nil {
		writeErr(w, err)
		return
	}
	res, err := s.mcpPromote(r.Context(), p)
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
