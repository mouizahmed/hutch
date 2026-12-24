package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// registerProfileRoutes serves profiles and the resources that use them.
func (s *Server) registerProfileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/credential-profiles", s.withMachineAuth("admin", s.httpProfileList))
	mux.HandleFunc("POST /v1/credential-profiles", s.withMachineAuth("admin", s.httpProfileCreate))
	mux.HandleFunc("PATCH /v1/credential-profiles/{name}", s.withMachineAuth("admin", s.httpProfileUpdate))
	mux.HandleFunc("DELETE /v1/credential-profiles/{name}", s.withMachineAuth("admin", s.httpProfileRm))
	mux.HandleFunc("POST /v1/credential-profiles/{name}/default", s.withMachineAuth("admin", s.httpProfileDefault))
	mux.HandleFunc("PUT /v1/boxes/{id}/profile", s.withMachineAuth("admin", s.httpBoxProfile))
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
	Rename       string            `json:"rename,omitempty" doc:"A new name; boxes, environments and GitHub accounts that take the profile move with it"`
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

// environmentProfile sets an environment's credential profile; an empty one clears it.
func (s *Server) environmentProfile(_ context.Context, p api.EnvironmentParams, _ *rpc.Out) (any, error) {
	id, err := s.resolveEnvironmentRef(p.Environment)
	if err != nil {
		return nil, err
	}
	return s.setEnvironmentProfile(id, p.Profile)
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

// setEnvironmentProfile sets the profile an environment's boxes take: "" is its GitHub
// account's, else the default one, whichever that is when a box is made.
func (s *Server) setEnvironmentProfile(environment, profile string) (api.Environment, error) {
	// So the profile can't be deleted in between.
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	profile = strings.TrimSpace(profile)
	if profile != "" {
		if s.isolatedEnvironment(environment) {
			return api.Environment{}, errIsolatedAccounts
		}
		if _, err := s.resolveProfile(profile); err != nil {
			return api.Environment{}, err
		}
	}
	if err := s.store.setEnvironmentProfile(environment, profile); err != nil {
		return api.Environment{}, err
	}
	return s.environment(environment)
}
