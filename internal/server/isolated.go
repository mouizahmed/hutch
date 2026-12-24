package server

import (
	"cmp"
	"encoding/json"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An isolated environment is for third-party code: its boxes get none of the
// operator's logins, user layer, GitHub account or credential profile, and
// reach nothing outward unless its hutch.toml or the request says so.

var errIsolatedAccounts = rpc.Errorf(rpc.Invalid, "isolated environments cannot use a GitHub account or credential profile")

// isolatedEnvironment reports whether environment ID is isolated. One that
// can't be read counts as isolated.
func (s *Server) isolatedEnvironment(environment string) bool {
	if environment == "" {
		return false
	}
	e, err := s.store.environment(environment)
	if err != nil {
		return rpc.KindOf(err) != rpc.NotFound
	}
	return e.Isolated
}

// isolatedBox is isolatedEnvironment for the environment box is in.
func (s *Server) isolatedBox(box string) bool {
	b, err := s.store.box(box)
	return err == nil && s.isolatedEnvironment(b.Environment)
}

// environmentEgress is the egress mode and domains the hutch.toml text asks
// for, "" when it names no mode.
func (s *Server) environmentEgress(text []byte) (keys.EgressMode, []string, error) {
	base, err := s.settings()
	if err != nil || len(text) == 0 {
		return "", nil, err
	}
	doc, err := config.Parse(config.Environment, ".hutch/hutch.toml", text)
	if err != nil {
		return "", nil, err
	}
	cfg := config.New(base.Doc(config.Machine), base.Doc(config.User), doc)
	set, err := cfg.Get("network.egress")
	if err != nil || set.Layer != config.Environment {
		return "", nil, err
	}
	mode := keys.EgressMode(cfg.String("network.egress"))
	if mode != keys.EgressAllowlist {
		return mode, nil, nil
	}
	return mode, cfg.List("network.domains"), nil
}

// environmentTOML is environment e's hutch.toml: the one Hutch keeps, else the
// one template version was built with, nil when there's none.
func (s *Server) environmentTOML(e api.Environment, version int) ([]byte, error) {
	if e.RecipeSource == api.RecipeHutch {
		files, _, err := s.store.allRecipeFiles(e.ID)
		return files["hutch.toml"], err
	}
	raw, err := s.store.templateParams(e.ID, version)
	if err != nil || raw == "" {
		return nil, err
	}
	var p api.TemplateParams
	err = json.Unmarshal([]byte(raw), &p)
	return p.Recipe["hutch.toml"], err
}

// isolatedNetwork is the egress policy of an isolated environment's boxes.
func (s *Server) isolatedNetwork(e api.Environment, version int) (keys.EgressMode, []string, error) {
	text, err := s.environmentTOML(e, version)
	if err != nil {
		return "", nil, err
	}
	mode, domains, err := s.environmentEgress(text)
	return cmp.Or(mode, keys.EgressDeny), domains, err
}

// isolateFork gives a new box of an isolated environment its network policy,
// unless the request has its own.
func (s *Server) isolateFork(e api.Environment, version int, p *api.ForkParams) (err error) {
	if e.Isolated && p.Egress == "" {
		p.Egress, p.Domains, err = s.isolatedNetwork(e, version)
	}
	return err
}

// isolate takes the logins and, unless the recipe asks, the network from a
// build or template box of an isolated environment.
func (s *Server) isolate(e api.Environment, p *api.TemplateParams) error {
	if !e.Isolated {
		return nil
	}
	p.Credentials, p.Profile = []string{}, ""
	text := p.Recipe["hutch.toml"]
	if p.Recipe == nil {
		latest, err := s.store.latestTemplate(e.ID)
		if err != nil {
			return err
		}
		if text, err = s.environmentTOML(e, latest.Version); err != nil {
			return err
		}
	}
	mode, domains, err := s.environmentEgress(text)
	p.Egress, p.Domains = cmp.Or(mode, keys.EgressDeny), domains
	return err
}

// checkCleanDisk refuses to make a box of an isolated environment from a disk
// that may hold the operator's files.
func (s *Server) checkCleanDisk(box, what string) error {
	m, err := s.store.meta(box)
	if err != nil || m.isolated {
		return err
	}
	return rpc.Errorf(rpc.Conflict, "%s was made before its environment was isolated and may hold your logins and config: rebuild the template (hutch template snapshot)", what)
}
