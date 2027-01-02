package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const maxCheckouts = 50

// A worktree's or submodule's .git is a file, so neither is listed.
const checkoutsShell = `checkouts() {
  for r; do [ ! -e "$ws/$r/.git" ] || printf '%s\0' "$r"; done
  for d in "$ws"/*; do
    if [ ! -L "$d" ] && [ -d "$d/.git" ] && [ ! -L "$d/.git" ]; then printf '%s\0' "${d##*/}"; fi
  done
}
`

// The box says them, and each becomes a git argument and a ?repo=.
func parseCheckouts(out string) []string {
	var paths []string
	for p := range strings.SplitSeq(out, "\x00") {
		asParam, err := folderParam("repo", p)
		if err != nil || !validRepoPath(p) || p != cmp.Or(asParam, api.RootPath) || slices.Contains(paths, p) {
			continue
		}
		if paths = append(paths, p); len(paths) == maxCheckouts {
			break
		}
	}
	return paths
}

func (s *Server) knownPaths(id string) []string {
	paths := []string{api.RootPath}
	if e, err := s.boxEnvironment(id); err == nil {
		for _, r := range e.Repos {
			paths = append(paths, r.Path)
		}
	}
	return paths
}

func (s *Server) checkouts(ctx context.Context, w *workerConn, id string) ([]string, error) {
	out, msg, code, err := s.execCaptureInBox(ctx, w, id, "", append([]string{"sh", "-c",
		`cd /workspace 2>/dev/null || exit 0; ws=$(pwd -P)` + "\n" + checkoutsShell + `checkouts "$@"`, "sh"}, s.knownPaths(id)...))
	if err == nil && code != 0 {
		err = fmt.Errorf("look for repositories in %s: %s", id, strings.TrimSpace(msg))
	}
	return parseCheckouts(out), err
}

func (s *Server) withCheckout(fn authedHandler) authedHandler {
	return s.withRunningBox(func(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
		fn(w, s.inFirstCheckout(r), tok)
	})
}

func (s *Server) inFirstCheckout(r *http.Request) *http.Request {
	id, q := r.PathValue("id"), r.URL.Query()
	if q.Get("repo") != "" || q.Get("wt") != "" || len(s.boxRepos(id)) > 0 {
		return r
	}
	if b, err := s.store.box(id); err != nil || b.Base != "" {
		return r // it was made with one at /workspace
	}
	worker, err := s.awake(r.Context(), id)
	if err != nil {
		return r // the handler meets the same error, and says it
	}
	if at, err := s.checkouts(r.Context(), worker, id); err == nil && len(at) > 0 && at[0] != api.RootPath {
		return r.WithContext(context.WithValue(r.Context(), repoKey{}, at[0]))
	}
	return r
}

type boxRepoHTTPRequest struct {
	Repo             string  `json:"repo" doc:"Any remote Git URL, or host/owner/name"`
	Path             string  `json:"path,omitempty" doc:"Its directory under /workspace, . for /workspace itself. Without it: /workspace when that is empty, else a directory named after the repository. Deeper than one directory only where the environment has it"`
	Ref              string  `json:"ref,omitempty" doc:"A branch, tag or commit to start from, instead of the default branch"`
	GitHub           *string `json:"github,omitempty" doc:"For a box without an environment: the GitHub account to clone it as, by username, or none, which the box uses from then on; empty is the main account, whichever that is. Needs the logins scope. It has to see the box's other repositories too. If the repository can't be added, the box's account is as it was."`
	AddToEnvironment bool    `json:"add_to_environment,omitempty" doc:"Add it to the box's environment too, for boxes made once its template is rebuilt; needs what POST /v1/environments/{id}/repos needs"`
}

func (s *Server) httpBoxRepoAdd(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	id := r.PathValue("id")
	req, err := decodeBody[boxRepoHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.AddToEnvironment && (!tok.HasScope("admin") || tok.Environment != "" || len(tok.Boxes) > 0) {
		writeJSONError(w, http.StatusForbidden, "forbidden: changing an environment's repositories needs an admin token that isn't limited to boxes or an environment")
		return
	}
	b, err := s.store.box(id)
	if err == nil && req.GitHub != nil {
		_, err = s.boxGitHubChoice(r.Context(), tok, id, *req.GitHub)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.runOp(w, r, api.OpAddRepo, id, http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		stdout, stderr := out.Writers()
		repo, err := s.addBoxRepo(ctx, id, req, stdout, stderr)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		if req.AddToEnvironment {
			if _, err := s.changeRepos(ctx, b.Environment, addRepo(repo)); err != nil {
				return opDoneHTTPResponse{}, fmt.Errorf("%s is in %s at %s, but wasn't added to its environment: %w", repo.Repo, id, repoDir(repo.Path), err)
			}
			fmt.Fprintf(stdout, "Added to the environment too: rebuild its template for new boxes to have it.\n")
		}
		return opDoneHTTPResponse{Repo: &repo}, nil
	})
}

// A repository is cloned aside, then moved, so one cut off is never there in
// part. The directory ignores itself, for a repository at /workspace.
const (
	staging    = ".hutch-adding"
	stagedRepo = staging + "/repo"

	stageScript   = `rm -rf /workspace/` + staging + ` && mkdir /workspace/` + staging + ` && echo '*' >/workspace/` + staging + `/.gitignore`
	unstageScript = `rm -rf /workspace/` + staging + ` || { sleep 1; rm -rf /workspace/` + staging + `; }`

	addableShell = repoSpotShell + `addable() {
  if [ "$2" = . ]; then
    [ "$(ls -A /workspace)" = ` + staging + ` ] || { echo "/workspace is not empty" >&2; exit 3; }
    return
  fi
  at=$2
  while at=$(dirname "$at"); [ "$at" != . ]; do
    [ ! -L "/workspace/$at" ] || { echo "/workspace/$at is a link" >&2; exit 3; }
    [ ! -e "/workspace/$at/.git" ] || { echo "$1 is inside the repository at $at" >&2; exit 3; }
  done
  free_spot "$1" "$2"
}
`
	// mv -T onto an empty directory replaces it, and fails on any other.
	placeScript = addableShell + `addable "$1" "$2"
cd /workspace
if [ "$2" = . ]; then
  find ` + stagedRepo + ` -mindepth 1 -maxdepth 1 ! -name .git -exec mv {} . \;
  mv ` + stagedRepo + `/.git .
else
  mkdir -p "$(dirname "$1")"
  leave_out "$2"
  mv -T ` + stagedRepo + ` "$1"
fi`
)

func (s *Server) addBoxRepo(ctx context.Context, id string, req boxRepoHTTPRequest, stdout, stderr io.Writer) (r api.EnvironmentRepo, err error) {
	if err := s.refuseCreating(ctx, id); err != nil {
		return r, err
	}
	ctx, release, err := s.hold(ctx, id, holdOpen, "getting a repository", stderr)
	if err != nil {
		return r, err
	}
	defer release()
	// A sleep or delete ends it rather than wait for the clone.
	ctx, done := s.callable(ctx, id, false)
	defer done()
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	defer func() {
		if why := context.Cause(ctx); err != nil && (errors.Is(why, errSlept) || errors.Is(why, errRemoved)) {
			err = rpc.Errorf(rpc.Conflict, "the repository wasn't added to %s: %w", id, why)
		}
	}()

	b, err := s.store.box(id)
	if err != nil {
		return r, err
	}
	if !b.Kind.Yours() {
		return r, rpc.Errorf(rpc.Invalid, "%s is its environment's template box: add the repository to the environment and build it again", id)
	}
	if req.AddToEnvironment && b.Environment == "" {
		return r, rpc.Errorf(rpc.Invalid, "%s is in no environment to add the repository to", id)
	}
	w, err := s.awake(ctx, id)
	if err != nil {
		return r, err
	}
	in := func(script string, args ...string) (string, error) {
		return s.gitSetup(ctx, w, id, "", script, nil, io.Discard, args...)
	}
	if err := s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", "[ -d /workspace ] || { mkdir /workspace && chown dev:dev /workspace; }"}}, io.Discard, stderr); err != nil {
		return r, err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if cerr := s.run(ctx, w, id, api.ExecParams{Argv: []string{"sh", "-c", unstageScript}}, io.Discard, io.Discard); cerr != nil && err != nil {
			err = fmt.Errorf("%w\n  and what it had cloned is still in %s: %w", err, repoDir(staging), cerr)
		}
	}()
	if _, err := in(stageScript); err != nil {
		return r, err
	}
	if r, err = s.boxRepoSpot(b, req, func() (bool, error) {
		has, err := in(`ls -A /workspace`)
		return has == staging, err
	}); err != nil {
		return r, err
	}
	if _, err := in(addableShell+`addable "$@"`, repoDir(r.Path), r.Path); err != nil {
		return r, rpc.Errorf(rpc.Invalid, "add %s: %w", r.Repo, err)
	}

	as, _, err := s.boxGitHub(id)
	if err != nil {
		return r, err
	}
	choice := b.GitHub
	if req.GitHub != nil {
		c, err := s.githubAccounts()
		if err != nil {
			return r, err
		}
		if choice, as, err = c.choose(*req.GitHub); err != nil {
			return r, err
		}
	}
	note, err := s.boxAccountSees(ctx, w, id, as, r)
	if err != nil {
		return r, err
	}
	if note != "" {
		fmt.Fprintln(stdout, note)
	}
	if choice != b.GitHub {
		// The clone signs in as the box does, so the box has the account first.
		if err := s.useBoxGitHub(ctx, id, choice); err != nil {
			return r, err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, s.restoreBoxGitHub(ctx, id, choice, b.GitHub))
			}
		}()
	}
	staged := api.EnvironmentRepo{Repo: r.Repo, Path: stagedRepo}
	if s.boxReaches(id, r.Repo) {
		err = s.clone(ctx, w, id, r.Repo, "https://"+r.Repo+".git", repoDir(stagedRepo), stdout, stderr)
	} else {
		step(stdout, "fetch %s for the box, whose network doesn't reach it", r.Repo)
		err = s.handIn(ctx, w, b, staged)
	}
	if err != nil {
		return r, err
	}
	branch := "hutch/" + id
	base, err := s.checkoutDir(ctx, w, id, repoDir(stagedRepo), branch, r.Ref, true, stderr)
	if err != nil {
		return r, err
	}
	if _, err := in(placeScript, repoDir(r.Path), r.Path); err != nil {
		return r, rpc.Errorf(rpc.Conflict, "add %s: %w", r.Repo, err)
	}
	if r.Path == api.RootPath {
		if err := s.store.setBoxGit(id, branch, base); err != nil {
			return r, err
		}
	}
	s.store.event(id, "git", "add "+r.Repo)
	fmt.Fprintf(stdout, "%s is at %s, on %s\n", r.Repo, repoDir(r.Path), branch)
	return r, nil
}

// A box given another account meanwhile keeps that one, and one whose first account
// was signed out of has none. from and to are what was chosen.
func (s *Server) restoreBoxGitHub(ctx context.Context, id, from, to string) error {
	if b, err := s.store.box(id); err != nil || b.GitHub != from {
		return nil
	}
	err := s.useBoxGitHub(ctx, id, to)
	if rpc.KindOf(err) == rpc.NotFound {
		err = s.useBoxGitHub(ctx, id, noGitHub)
	}
	if err != nil {
		return fmt.Errorf("%s didn't get its first GitHub account back: %w", id, err)
	}
	return nil
}

// origins are the remotes of the box's checkouts. The box says them, so each is
// checked as an environment's repository is, and one that couldn't be one is left out.
func (s *Server) origins(ctx context.Context, w *workerConn, id string) ([]api.EnvironmentRepo, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	at, err := s.checkouts(ctx, w, id)
	if err != nil || len(at) == 0 {
		return nil, err
	}
	dirs := make([]string, len(at))
	for i, p := range at {
		dirs[i] = repoDir(p)
	}
	out, err := s.gitSetup(ctx, w, id, "", `for d; do git -C "$d" config --get remote.origin.url || :; done`, nil, io.Discard, dirs...)
	if err != nil {
		return nil, fmt.Errorf("read the remotes of %s: %w", id, err)
	}
	var repos []api.EnvironmentRepo
	for line := range strings.Lines(out) {
		if repo, err := normalizeRepo(line); err == nil {
			repos = append(repos, api.EnvironmentRepo{Repo: repo})
		}
	}
	return repos, nil
}

// clearCutOff removes what an add that hutchd stopped during had cloned in w's
// boxes. In one asleep, the next add does.
func (s *Server) clearCutOff(ctx context.Context, w *workerConn) {
	ops, err := s.store.ops(true, "")
	if err != nil {
		log.Printf("clear cut off clones: %v", err)
	}
	for _, o := range ops {
		if o.Kind != api.OpAddRepo || o.State != api.OperationInterrupted {
			continue
		}
		if err := func() error {
			ctx, release, err := s.hold(ctx, o.Box, holdOpen, "being cleared up", nil)
			if err != nil {
				return err
			}
			defer release()
			if b, err := s.store.box(o.Box); err != nil || b.Worker != w.id || b.State != api.BoxRunning {
				return nil
			}
			return s.run(ctx, w, o.Box, api.ExecParams{Argv: []string{"sh", "-c", unstageScript}}, io.Discard, io.Discard)
		}(); err != nil {
			log.Printf("clear a cut off clone in %s: %v", o.Box, err)
		}
	}
}

func (s *Server) boxRepoSpot(b api.Box, req boxRepoHTTPRequest, empty func() (bool, error)) (r api.EnvironmentRepo, err error) {
	r = api.EnvironmentRepo{Repo: req.Repo, Path: strings.TrimSpace(req.Path), Ref: req.Ref}
	if r.Path == "" {
		if r.Repo, err = normalizeRepo(req.Repo); err != nil {
			return r, rpc.Errorf(rpc.Invalid, "%w", err)
		}
		r.Path = path.Base(r.Repo)
		if root, err := empty(); err != nil {
			return r, err
		} else if root {
			r.Path = api.RootPath
		}
	}
	checked, err := normalizeRepos([]api.EnvironmentRepo{r})
	if err != nil {
		return r, err
	}
	r = checked[0]
	if len(parseCheckouts(r.Path)) == 0 {
		return r, rpc.Errorf(rpc.Invalid, "invalid path %q for %s: it can't start with a hyphen or a space", r.Path, r.Repo)
	}
	if strings.Contains(r.Path, "/") && !req.AddToEnvironment && !slices.Contains(s.knownPaths(b.ID), r.Path) {
		return r, rpc.Errorf(rpc.Invalid, "invalid path %q for %s: a box's own repositories are one directory below /workspace; deeper ones have to be in its environment too", r.Path, r.Repo)
	}
	if req.AddToEnvironment {
		e, err := s.store.environment(b.Environment)
		if err != nil {
			return r, err
		}
		if _, err := normalizeRepos(append(slices.Clone(e.Repos), r)); err != nil {
			return r, err
		}
	}
	return r, nil
}

// The mirror is for this alone: the repository isn't fetched for the box again.
func (s *Server) handIn(ctx context.Context, w *workerConn, b api.Box, r api.EnvironmentRepo) error {
	if _, err := s.gitSetup(ctx, w, b.ID, "", `git init -q "$1" && git -C "$1" remote add origin "$2"`, nil, io.Discard, repoDir(r.Path), "https://"+r.Repo+".git"); err != nil {
		return err
	}
	mirror := s.mirrorPath(cmp.Or(b.Environment, "_boxes"), b.ID+" "+r.Repo)
	defer os.RemoveAll(mirror)
	return s.sendMirror(ctx, w, b.ID, mirror, r)
}

// Left on the source's branch, a copy would push to it.
func (s *Server) branchOthers(ctx context.Context, w *workerConn, n *newBox, box, branch string, done []api.EnvironmentRepo) error {
	at, err := s.checkouts(ctx, w, box)
	if err != nil {
		return err
	}
	for _, p := range at {
		if slices.ContainsFunc(done, func(r api.EnvironmentRepo) bool { return r.Path == p }) {
			continue
		}
		moved, err := s.gitSetup(ctx, w, box, repoDir(p), gitShell+`case $(git symbolic-ref -q --short HEAD) in
hutch/*) git switch -q --no-track -C "$1"; echo moved ;;
esac`, nil, io.Discard, branch)
		if err != nil {
			return fmt.Errorf("branch %s in %s: %w", branch, repoDir(p), err)
		}
		if p == api.RootPath && moved != "" {
			if err := s.store.setBoxGit(box, branch, n.source.Base); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) clone(ctx context.Context, w *workerConn, id, repo, url, dir string, stdout, stderr io.Writer) error {
	step(stdout, "clone %s", url)
	var msg bytes.Buffer
	code, err := s.exec(ctx, w, api.ExecParams{ID: id, Argv: []string{"git", "clone", "-q", url, dir}}, nil, stdout, io.MultiWriter(stderr, held(&msg)))
	if err == nil && code == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("clone: %w", err)
	}
	err = withOutput(fmt.Errorf("git exited %d", code), msg.String())
	if _, ok := githubRepo(repo); ok {
		b, berr := s.store.box(id)
		// The account may have changed since the build began.
		acct, _, aerr := s.boxGitHub(id)
		switch {
		case berr != nil || aerr != nil:
		case b.Environment == "" && acct != nil:
			err = fmt.Errorf("%w; the box's GitHub account is %s: check that it can see the repository", err, acct.Login)
		case b.Environment == "":
			err = fmt.Errorf("%w; the box has no GitHub account, which a private repository needs: sign in to GitHub, or choose an account for the box", err)
		case acct != nil:
			err = fmt.Errorf("%w; the environment's GitHub account is %s: if that one can't see the repository, give the environment another account", err, acct.Login)
		default:
			err = fmt.Errorf("%w; the environment has no GitHub account, which a private repository needs: sign in to GitHub, then give the environment that account", err)
		}
	}
	return refused(fmt.Errorf("clone: %w", err), msg.String())
}
