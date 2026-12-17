package server

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// registerProfileRoutes serves credential profiles, and the auth endpoints
// scoped to one: /v1/credential-profiles/{name}/auth/... is /v1/auth/... in
// that profile, as /v1/auth/... with ?profile= or "profile" is.
func (s *Server) registerProfileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/credential-profiles", s.withMachineAuth("admin", s.httpProfileList))
	mux.HandleFunc("POST /v1/credential-profiles", s.withMachineAuth("admin", s.httpProfileCreate))
	mux.HandleFunc("PATCH /v1/credential-profiles/{name}", s.withMachineAuth("admin", s.httpProfileUpdate))
	mux.HandleFunc("DELETE /v1/credential-profiles/{name}", s.withMachineAuth("admin", s.httpProfileRm))
	mux.HandleFunc("POST /v1/credential-profiles/{name}/default", s.withMachineAuth("admin", s.httpProfileDefault))
	mux.HandleFunc("GET /v1/credential-profiles/{name}/auth/status", s.withMachineAuth("admin", s.httpAuthStatus))
	mux.HandleFunc("POST /v1/credential-profiles/{name}/auth", s.withMachineAuth("admin", s.httpAuthSet))
	mux.HandleFunc("DELETE /v1/credential-profiles/{name}/auth", s.withMachineAuth("admin", s.httpAuthRm))
	mux.HandleFunc("POST /v1/credential-profiles/{name}/auth/oauth", s.withMachineAuth("admin", s.httpOAuthStart))
	mux.HandleFunc("PUT /v1/projects/profile", s.withMachineAuth("admin", s.httpProjectProfile))
	mux.HandleFunc("PUT /v1/boxes/{id}/profile", s.withMachineAuth("admin", s.httpBoxProfile))
}

// pathProfile is the profile a request names: in its path, else its query.
func pathProfile(r *http.Request) string {
	return cmp.Or(r.PathValue("name"), strings.TrimSpace(r.URL.Query().Get("profile")))
}

func (s *Server) httpProfileList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.credentialProfiles()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpProfileCreate(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.ProfileParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prof, err := s.createProfile(r.Context(), p)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, prof)
}

// profileUpdateHTTPRequest is a PATCH of a profile: the fields it names change.
type profileUpdateHTTPRequest struct {
	Rename       string            `json:"rename,omitempty" doc:"A new name; boxes, projects and GitHub accounts that take the profile move with it"`
	DefaultAgent *string           `json:"default_agent,omitempty" doc:"Agent its boxes run when a thread names none; empty is claude"`
	Models       map[string]string `json:"models,omitempty" doc:"Each named agent's model when a thread names none; an empty value removes it"`
}

func (s *Server) httpProfileUpdate(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	body, err := decodeBody[profileUpdateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prof, err := s.updateProfile(r.Context(), api.ProfileParams{Name: r.PathValue("name"), Rename: body.Rename,
		DefaultAgent: body.DefaultAgent, Models: body.Models})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, prof)
}

type profileRemovedHTTPResponse struct {
	Removed string `json:"removed"`
}

func (s *Server) httpProfileRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("name")
	if err := s.removeProfile(r.Context(), name); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, profileRemovedHTTPResponse{Removed: name})
}

func (s *Server) httpProfileDefault(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.setDefaultProfile(r.PathValue("name"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type projectProfileHTTPRequest struct {
	Project string `json:"project" doc:"Project ID or slug"`
	Profile string `json:"profile" doc:"Credential profile its boxes take; empty is its GitHub account's, else the default profile"`
}

// httpProjectProfile sets the credential profile a project's boxes take.
func (s *Server) httpProjectProfile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[projectProfileHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	proj, err := s.projectProfile(r.Context(), api.ProjectParams{Project: p.Project, Profile: p.Profile}, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, proj)
}

// projectProfile sets a project's credential profile; an empty one clears it.
func (s *Server) projectProfile(_ context.Context, p api.ProjectParams, _ *rpc.Out) (any, error) {
	return s.setProjectProfile(s.resolveProjectRef(p.Project), p.Profile)
}

type boxProfileHTTPRequest struct {
	Profile string `json:"profile"`
}

// No checkNoWake: a sleeping box changes profile without waking.
func (s *Server) httpBoxProfile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[boxProfileHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.setBoxProfile(r.Context(), api.BoxProfileParams{ID: r.PathValue("id"), Profile: req.Profile}, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// setProjectProfile sets the profile a project's boxes take: "" is its GitHub
// account's, else the default one, whichever that is when a box is made.
func (s *Server) setProjectProfile(project, profile string) (api.Project, error) {
	// So the profile can't be deleted in between.
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	profile = strings.TrimSpace(profile)
	if profile != "" {
		if _, err := s.resolveProfile(profile); err != nil {
			return api.Project{}, err
		}
	}
	if err := s.store.setProjectProfile(project, profile); err != nil {
		return api.Project{}, err
	}
	return s.project(project)
}

// profileBody sets a request body's profile from its path, so the scoped
// routes and /v1/auth share handlers.
func profileBody[T any](r *http.Request, set func(*T, string)) (T, error) {
	v, err := decodeBody[T](r, false)
	if err != nil {
		return v, err
	}
	if name := r.PathValue("name"); name != "" {
		set(&v, name)
	}
	return v, nil
}

func (s *Server) httpAuthStatus(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	raw, _ := json.Marshal(api.AuthStatusParams{Profile: pathProfile(r)})
	res, err := s.authStatus(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
