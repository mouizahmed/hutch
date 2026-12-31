package server

import "database/sql"

import "github.com/mouizahmed/hutch/internal/api"

// addTestEnvironment registers an environment under a fixed ID, with the ID as
// its root repository when it is one, so tests can name it by what they know.
func (s *store) addTestEnvironment(id, slug string) (api.Environment, error) {
	if e, err := s.environment(id); err == nil {
		return e, nil
	}
	e := api.Environment{ID: id, Slug: slug}
	if repo, err := normalizeRepo(id); err == nil {
		e.Repos = []api.EnvironmentRepo{{Repo: repo, Path: api.RootPath}}
	}
	return s.addEnvironment(e, false)
}

// enrollWorker adds a linked machine without a token.
func (s *store) enrollWorker(id, name, ssh string) error {
	return s.inTx(func(tx *sql.Tx) error { return enrollIn(tx, id, name, ssh) })
}
