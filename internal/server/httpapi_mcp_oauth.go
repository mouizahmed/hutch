package server

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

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
	if !mcpRedirectAllowed(r, p.RedirectURI) {
		writeJSONError(w, http.StatusBadRequest, "redirect_uri must be a loopback address or match this console's origin")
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

func mcpRedirectAllowed(r *http.Request, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if h := strings.ToLower(u.Hostname()); h == "127.0.0.1" || h == "localhost" || h == "::1" {
		return true
	}
	if !strings.EqualFold(u.Host, r.Host) {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		ou, err := url.Parse(origin)
		return err == nil && strings.EqualFold(ou.Scheme, u.Scheme) && strings.EqualFold(ou.Host, u.Host)
	}
	reqScheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		reqScheme = "https"
	}
	return strings.EqualFold(u.Scheme, reqScheme)
}
