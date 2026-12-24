package server

import (
	"cmp"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An isolated environment is for third-party code: its boxes get none of the
// operator's logins, user layer, GitHub account or credential profile, and
// reach nothing outward unless its hutch.toml or an admin's request says so.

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

// grantsID names environment e in the user's grants, as the CLI does.
func grantsID(e api.Environment) string { return cmp.Or(e.RootRepo(), e.ID) }

// environmentTOML is environment e's hutch.toml, nil when there's none.
func (s *Server) environmentTOML(e api.Environment) ([]byte, error) {
	r, err := s.store.recipe(e.ID, 0)
	return r.files["hutch.toml"], err
}

// setTemplateNetwork gives a build or template box of e the network its recipe
// and your settings ask for, and takes an isolated one's logins.
func (s *Server) setTemplateNetwork(e api.Environment, p *api.TemplateParams) error {
	if e.Isolated {
		p.Credentials, p.Profile = []string{}, ""
	}
	want, allow, _, err := s.settledNetwork(e, p.Recipe["hutch.toml"])
	p.Egress, p.Domains, p.Allow = want.Mode, want.Domains, allow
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
