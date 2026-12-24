package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// resolveEnvironmentRef is the ID of the environment raw names: its ID, its
// slug, or the root repository of the only environment with it. Anything else
// comes back as it is, to be reported as not there.
func (s *Server) resolveEnvironmentRef(raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", nil
	}
	if e, err := s.store.environment(ref); err == nil {
		return e.ID, nil
	} else if rpc.KindOf(err) != rpc.NotFound {
		return ref, err
	}
	if e, err := s.store.environmentBySlug(ref); err == nil {
		return e.ID, nil
	} else if rpc.KindOf(err) != rpc.NotFound {
		return ref, err
	}
	repo, err := normalizeEnvironmentRepo(ref)
	if err != nil {
		return ref, nil
	}
	ids, err := s.store.environmentsWithRoot(repo)
	switch {
	case err != nil:
		return ref, err
	case len(ids) == 1:
		return ids[0], nil
	case len(ids) > 1:
		return ref, rpc.Errorf(rpc.Conflict, "%s is the repository of more than one environment (%s): name one of them", repo, strings.Join(s.environmentSlugs(ids), ", "))
	}
	return ref, nil
}

// environmentRefOr is resolveEnvironmentRef where an ambiguous ref just matches
// nothing.
func (s *Server) environmentRefOr(raw string) string {
	id, _ := s.resolveEnvironmentRef(raw)
	return id
}

// lookupEnvironment is the environment ref names.
func (s *Server) lookupEnvironment(ref string) (api.Environment, error) {
	id, err := s.resolveEnvironmentRef(ref)
	if err != nil {
		return api.Environment{}, err
	}
	return s.store.environment(id)
}

// environmentSlugs is how messages name the environments ids.
func (s *Server) environmentSlugs(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id
		if e, err := s.store.environment(id); err == nil {
			out[i] = e.Slug
		}
	}
	return out
}

var slugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

const maxSlug = 40

func checkSlug(slug string) error {
	if len(slug) > maxSlug || !slugPattern.MatchString(slug) {
		return rpc.Errorf(rpc.Invalid, "invalid slug %q: use up to %d lowercase letters, digits and single hyphens", slug, maxSlug)
	}
	return nil
}

// normalizeEnvironmentRepos validates an environment's repositories and puts
// the one at /workspace first. A single one without a path is checked out there.
func normalizeEnvironmentRepos(in []api.EnvironmentRepo) ([]api.EnvironmentRepo, error) {
	out := make([]api.EnvironmentRepo, len(in))
	seen := map[string]bool{}
	for i, r := range in {
		repo, err := normalizeEnvironmentRepo(r.Repo)
		if err != nil {
			return nil, rpc.Errorf(rpc.Invalid, "%w", err)
		}
		p := strings.TrimSpace(r.Path)
		if p == "" && len(in) == 1 {
			p = api.RootPath
		}
		if !validRepoPath(p) {
			return nil, rpc.Errorf(rpc.Invalid, "invalid path %q for %s: \".\" or a directory under /workspace, outside .git and .hutch", r.Path, repo)
		}
		if seen[p] {
			return nil, rpc.Errorf(rpc.Invalid, "two repositories at %q", p)
		}
		seen[p] = true
		ref := strings.TrimSpace(r.Ref)
		if strings.HasPrefix(ref, "-") {
			return nil, rpc.Errorf(rpc.Invalid, "invalid ref %q", ref)
		}
		out[i] = api.EnvironmentRepo{Repo: repo, Path: p, Ref: ref}
	}
	// Only the root repository holds others.
	for _, r := range out {
		for dir := path.Dir(r.Path); r.Path != api.RootPath && dir != "."; dir = path.Dir(dir) {
			if seen[dir] {
				return nil, rpc.Errorf(rpc.Invalid, "the repository at %q is inside the one at %q", r.Path, dir)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b api.EnvironmentRepo) int {
		switch {
		case a.Path == api.RootPath:
			return -1
		case b.Path == api.RootPath:
			return 1
		}
		return 0
	})
	return out, nil
}

// validRepoPath says p is "." or a clean directory under /workspace that a
// .git/info/exclude line can name literally.
func validRepoPath(p string) bool {
	if p == api.RootPath {
		return true
	}
	if p == "" || path.IsAbs(p) || p != path.Clean(p) || strings.ContainsAny(p, "\\*?[") || strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == ".git" || seg == ".hutch" {
			return false
		}
	}
	return true
}

// cloneOrder is repos as they are cloned: the root one, then by path, so a
// directory is there before anything goes in it.
func cloneOrder(repos []api.EnvironmentRepo) []api.EnvironmentRepo {
	out := slices.Clone(repos)
	slices.SortFunc(out, func(a, b api.EnvironmentRepo) int {
		switch {
		case a.Path == b.Path:
			return 0
		case a.Path == api.RootPath:
			return -1
		case b.Path == api.RootPath:
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	return out
}

// repoDir is where the repository at p is checked out.
func repoDir(p string) string { return path.Join(workspace, p) }

// rootRef is the ref the root repository is built from, "" for its default branch.
func rootRef(e api.Environment) string {
	for _, r := range e.Repos {
		if r.Path == api.RootPath {
			return r.Ref
		}
	}
	return ""
}

// buildable refuses an environment with nothing to check out.
func buildable(e api.Environment) error {
	if len(e.Repos) == 0 {
		return rpc.Errorf(rpc.Invalid, "%s can't be built yet: a template needs a repository", e.Slug)
	}
	return nil
}

// checkoutRepos is the repositories of environment a box with commits has
// checked out: without a record, all of them; without any, just the root one.
// skipped are those added after its template was built.
func (s *Server) checkoutRepos(environment string, commits map[string]string) (repos, skipped []api.EnvironmentRepo, err error) {
	e, err := s.store.environment(environment)
	if err != nil && rpc.KindOf(err) != rpc.NotFound {
		return nil, nil, err
	}
	for _, r := range cloneOrder(e.Repos) {
		if r.Path == api.RootPath || len(commits) == 0 || commits[r.Path] != "" {
			repos = append(repos, r)
		} else {
			skipped = append(skipped, r)
		}
	}
	if len(e.Repos) == 0 {
		repos = []api.EnvironmentRepo{{Path: api.RootPath}}
	}
	return repos, skipped, nil
}

// commitsLabel names what was built from commits in messages.
func commitsLabel(commits map[string]string) string {
	if c := commits[api.RootPath]; c != "" {
		return fmt.Sprintf("%.12s", c)
	}
	var out []string
	for _, p := range slices.Sorted(maps.Keys(commits)) {
		out = append(out, fmt.Sprintf("%s@%.12s", p, commits[p]))
	}
	return strings.Join(out, ", ")
}

// newEnvironment checks what an environment would be made with.
func (s *Server) newEnvironment(p api.EnvironmentParams) (api.Environment, error) {
	repos, err := normalizeEnvironmentRepos(p.Repos)
	if err != nil {
		return api.Environment{}, err
	}
	e := api.Environment{Slug: strings.TrimSpace(p.Slug), Name: strings.TrimSpace(p.Name), Repos: repos, RecipeSource: p.RecipeSource, Isolated: p.Isolated}
	if err := checkRecipeSource(e); err != nil {
		return e, err
	}
	if e.Slug == "" {
		base := e.Name
		if base == "" {
			base = e.RootRepo()
		}
		if base == "" && len(repos) > 0 {
			base = repos[0].Repo
		}
		if base == "" {
			return e, rpc.Errorf(rpc.Invalid, "an environment needs a repository, a name or a slug")
		}
		e.Slug = slugFor(base)
		return e, nil
	}
	if err := checkSlug(e.Slug); err != nil {
		return e, err
	}
	if _, err := s.store.environmentBySlug(e.Slug); err == nil {
		return e, rpc.Errorf(rpc.Conflict, "the slug %q is taken", e.Slug)
	} else if rpc.KindOf(err) != rpc.NotFound {
		return e, err
	}
	return e, nil
}

func checkRecipeSource(e api.Environment) error {
	switch e.RecipeSource {
	case "", api.RecipeHutch:
		return nil
	case api.RecipeRepo:
		if e.RootRepo() == "" {
			return rpc.Errorf(rpc.Invalid, "recipe_source %q needs a repository at %q", api.RecipeRepo, api.RootPath)
		}
		return nil
	}
	return rpc.Errorf(rpc.Invalid, "recipe_source must be %q or %q", api.RecipeHutch, api.RecipeRepo)
}

// initEnvironment is hutch init: the environment p names, else the one of its
// root repository, else a new one. Its GitHub account and credential profile
// are set where p has them.
func (s *Server) initEnvironment(ctx context.Context, p api.EnvironmentParams) (api.Environment, error) {
	ref := p.Environment
	if ref == "" {
		repos, err := normalizeEnvironmentRepos(p.Repos)
		if err != nil {
			return api.Environment{}, err
		}
		ref = api.Environment{Repos: repos}.RootRepo()
	}
	found, err := s.lookupEnvironment(ref)
	switch {
	case err == nil:
		return s.setUpEnvironment(ctx, found.ID, p.GitHub, p.Profile)
	case rpc.KindOf(err) != rpc.NotFound && ref != "":
		return api.Environment{}, err
	}
	if len(p.Repos) == 0 && p.Environment != "" {
		if _, err := normalizeEnvironmentRepo(p.Environment); err != nil {
			return api.Environment{}, errors.Join(rpc.Errorf(rpc.NotFound, "no environment %q on the machine", p.Environment), err)
		}
		p.Repos = []api.EnvironmentRepo{{Repo: p.Environment}}
	}
	return s.addEnvironment(ctx, p)
}
