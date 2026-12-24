package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// changedSince is which of categories (all without any) changed after version.
func changedSince(changed map[string]int, version int, categories ...string) []string {
	if len(categories) == 0 {
		categories = slices.Collect(maps.Keys(changed))
	}
	var out []string
	for _, c := range slices.Sorted(slices.Values(categories)) {
		if changed[c] > version {
			out = append(out, c)
		}
	}
	return out
}

// workBox reports whether b is one of its environment's boxes to work in.
func workBox(e api.Environment, b api.Box) bool {
	return b.Environment == e.ID && b.ID != templateBoxID(e) && b.Kind != api.BoxTemplate && b.Kind != api.BoxVersion
}

// outdatedBox reports whether work box b was set up with older config than e's.
func outdatedBox(e api.Environment, b api.Box) bool {
	return b.ConfigVersion > 0 && b.ConfigVersion < e.ConfigVersion
}

type applyConfigHTTPRequest struct {
	Boxes []string `json:"boxes,omitempty" doc:"Boxes of the environment to update; without any, every one with older config"`
}

type appliedBoxConfig struct {
	Box     string   `json:"box"`
	Changes []string `json:"changes"`
	Error   string   `json:"error,omitempty"`
}

type applyConfigHTTPResponse struct {
	ConfigVersion int                `json:"config_version"`
	Applied       []appliedBoxConfig `json:"applied"`
	NeedsRebuild  []string           `json:"needs_rebuild,omitempty" doc:"What changed that only a rebuilt template has: repos, recipe"`
}

func (s *Server) httpEnvironmentApplyConfig(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[applyConfigHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	found, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out, err := s.applyEnvironmentConfig(r.Context(), tok, found.ID, req.Boxes)
	writeResult(w, http.StatusOK, out, err)
}

// applyEnvironmentConfig applies environment id's config to the named boxes of
// it, else to every one with older config that tok may reach.
func (s *Server) applyEnvironmentConfig(ctx context.Context, tok *api.APIToken, id string, boxes []string) (applyConfigHTTPResponse, error) {
	var none applyConfigHTTPResponse
	e, err := s.environment(id)
	if err != nil {
		return none, err
	}
	all, err := s.listBoxesForToken(ctx, tok)
	if err != nil {
		return none, err
	}
	var targets []api.Box
	for _, b := range all {
		if !workBox(e, b) {
			continue
		}
		if len(boxes) == 0 && outdatedBox(e, b) || slices.Contains(boxes, b.ID) {
			targets = append(targets, b)
		}
	}
	for _, id := range boxes {
		if !slices.ContainsFunc(targets, func(b api.Box) bool { return b.ID == id }) {
			return none, rpc.Errorf(rpc.Invalid, "%s is not a box of %s", id, e.Slug)
		}
	}
	changed, err := s.store.configChanged(e.ID)
	if err != nil {
		return none, err
	}
	latest, err := s.store.latestTemplate(e.ID)
	if err != nil {
		return none, err
	}
	oldest := e.ConfigVersion
	if latest.Version > 0 {
		oldest = latest.ConfigVersion
	}
	out := applyConfigHTTPResponse{ConfigVersion: e.ConfigVersion, Applied: []appliedBoxConfig{}}
	for _, b := range targets {
		oldest = min(oldest, b.ConfigVersion)
		changes, err := s.applyConfig(ctx, e, changed, latest.Version, b)
		res := appliedBoxConfig{Box: b.ID, Changes: append([]string{}, changes...)}
		if err != nil {
			res.Error = err.Error()
		}
		out.Applied = append(out.Applied, res)
	}
	out.NeedsRebuild = changedSince(changed, oldest, changedRepos, changedRecipe)
	return out, nil
}

// applyConfig brings a running box up to e's secrets, logins and network, and
// records that it has e's config. What is on its disk from the template stays.
func (s *Server) applyConfig(ctx context.Context, e api.Environment, changed map[string]int, latest int, b api.Box) (changes []string, err error) {
	if b.State != api.BoxRunning {
		return nil, errors.New("box is asleep; wake it to apply config")
	}
	m, err := s.store.meta(b.ID)
	if err != nil {
		return nil, err
	}
	w, err := s.worker(b.Worker)
	if err != nil {
		return nil, err
	}
	files, digest, err := s.environmentSecretFiles(e.ID)
	if err != nil {
		return nil, err
	}
	if digest != m.secrets && len(files) > 0 {
		if err := s.writeSecrets(ctx, w, b.ID, files); err != nil {
			return nil, fmt.Errorf("write secrets: %w", err)
		}
		changes = append(changes, "secrets")
	}
	settings := changed[changedSettings] > m.configVersion
	if settings {
		creds, err := s.store.boxCredentials(b.ID)
		if err != nil {
			return changes, err
		}
		switch {
		case e.Isolated:
			if len(creds) > 0 {
				changes = append(changes, "logins")
			}
			creds = []string{}
		case keys.GrantProfile(creds) != "" && keys.GrantProfile(creds) != e.BoxProfile:
			if _, _, err := s.moveGrants(b.ID, e.BoxProfile); err != nil {
				return changes, err
			}
			if creds, err = s.store.boxCredentials(b.ID); err != nil {
				return changes, err
			}
			changes = append(changes, "profile")
		}
		// Unknown grants (an adopted box's) stay unknown.
		if creds != nil {
			was, err := s.githubMark(ctx, w, b.ID)
			if err != nil {
				return changes, err
			}
			if err := s.dropOtherLogins(ctx, w, b.ID, creds); err != nil {
				return changes, err
			}
			if err := s.applyUserLayer(ctx, w, b.ID, creds); err != nil {
				return changes, err
			}
			now, err := s.githubMark(ctx, w, b.ID)
			if err != nil {
				return changes, err
			}
			if now != was {
				changes = append(changes, "github")
			}
		}
	}
	// A box's own network policy stays unless isolation decides it.
	if e.Isolated || m.isolated && settings {
		var mode keys.EgressMode
		var domains []string
		if e.Isolated {
			mode, domains, err = s.isolatedNetwork(e, latest)
		} else {
			var text []byte
			if text, err = s.environmentTOML(e, latest); err == nil {
				mode, domains, err = s.environmentEgress(text)
			}
			mode = cmp.Or(mode, keys.EgressOpen)
		}
		if err != nil {
			return changes, err
		}
		have, haveDomains, inbound := s.store.boxNetwork(b.ID)
		if have != mode || !slices.Equal(haveDomains, domains) {
			if _, err := s.applyBoxNetwork(ctx, b, mode, domains, inbound); err != nil {
				return changes, fmt.Errorf("apply network policy: %w", err)
			}
			changes = append(changes, "egress")
		}
	}
	m.configVersion, m.secrets = e.ConfigVersion, digest
	// The operator's files are on it once it has them.
	m.isolated = m.isolated && (e.Isolated || !settings)
	return changes, s.store.putMeta(b.ID, m)
}
