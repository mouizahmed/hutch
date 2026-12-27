package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The root repository lives at /workspace in every box, others under it; the
// recipe is in recipeDir (recipe.go).
const workspace = "/workspace"

// Give an environment hook the same default time budget as a template build.
const onCreateTimeout = time.Hour

var errNoTemplate = errors.New("this environment has no template yet: hutch template publish, or hutch new --image base for a bare box without the checkout")

// addEnvironment makes an environment with its credential profile and GitHub
// account, the main one when none is named.
func (s *Server) addEnvironment(ctx context.Context, p api.EnvironmentParams) (api.Environment, error) {
	add, err := s.newEnvironment(p)
	if err != nil {
		return api.Environment{}, err
	}
	login, note := strings.TrimSpace(p.GitHub), ""
	if login == "" && !p.Isolated {
		c, err := s.githubAccounts()
		if err != nil {
			return api.Environment{}, err
		}
		if login = c.Main; login != "" {
			note = "uses the main GitHub account, " + login
		} else if len(githubReposOf(add.Repos)) > 0 {
			note = "has no GitHub login, so its boxes can only read public repositories: hutch login gh"
		}
	}
	limits, err := s.accountSees(ctx, add.Repos, login)
	if err != nil {
		return api.Environment{}, err
	}
	environment, err := s.store.addEnvironment(add, p.Slug != "")
	if err != nil {
		return environment, err
	}
	if login != "" {
		if _, err := s.useGitHub(ctx, environment.ID, login); err != nil {
			return environment, err
		}
	}
	if profile := strings.TrimSpace(p.Profile); profile != "" {
		if _, err := s.setEnvironmentProfile(environment.ID, profile); err != nil {
			return environment, err
		}
	}
	// What it's made with is its first config.
	if err := s.store.resetConfigVersion(environment.ID); err != nil {
		return environment, err
	}
	environment, err = s.environment(environment.ID)
	environment.GitHubNote = strings.Join(slices.DeleteFunc([]string{note, limits}, func(n string) bool { return n == "" }), "; ")
	return environment, err
}

// environment is an environment with the credential profile its boxes take.
func (s *Server) environment(id string) (api.Environment, error) {
	p, err := s.store.environment(id)
	if err == nil {
		p.BoxProfile, p.ProfileFrom, err = s.environmentBoxProfile(p.ID)
	}
	return p, err
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slugFor makes a slug of a name, or of a repository's last part: github.com/me/My_App → my-app.
func slugFor(name string) string {
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(path.Base(name)), "-"), "-")
	if len(slug) > maxSlug {
		slug = strings.TrimRight(slug[:maxSlug], "-")
	}
	if slug == "" {
		slug = "environment"
	}
	return slug
}

func templateBoxID(p api.Environment) string { return p.Slug + "-template" }

// environmentBoxName matches the names of the boxes Hutch makes for an
// environment, the slug first: its template box, the box that resolves its
// commits, those that try its builds, its versions and what builds them.
var environmentBoxName = regexp.MustCompile(`^(.+)-(?:template|resolve|try-[0-9a-f]{6}|v[0-9]+(?:-refresh|-[0-9a-f]{6}(?:-build)?)?)$`)

// slugTaking is the slug of the environment that would name a box name, or "".
func slugTaking(name string) string {
	if m := environmentBoxName.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return ""
}

// checkBoxName is whether someone may give a new box this name.
func (s *Server) checkBoxName(name string) error {
	if !names.Valid(name) {
		return rpc.Errorf(rpc.Invalid, "invalid box name %q: use up to %d lowercase letters, digits and hyphens, starting with a letter or digit", name, names.Max)
	}
	slug := slugTaking(name)
	if slug == "" {
		return nil
	}
	if _, err := s.store.environmentBySlug(slug); rpc.KindOf(err) == rpc.NotFound {
		return nil
	} else if err != nil {
		return err
	}
	return errNameReserved(name, slug)
}

// checkNewName is whether someone may make a box or a snapshot called name.
func (s *Server) checkNewName(name string) error {
	if b, err := s.store.box(name); err == nil && b.Kind == api.BoxSnapshot {
		return rpc.Errorf(rpc.Conflict, "a snapshot called %q already exists", name)
	} else if err == nil {
		return rpc.Errorf(rpc.Conflict, "box %q already exists", name)
	}
	return s.checkBoxName(name)
}

func errNameReserved(name, slug string) error {
	return rpc.Errorf(rpc.Conflict, "the box name %q is reserved for the templates of environment %s: choose another name", name, slug)
}

// checkSlugFree refuses a slug whose environment would name a box there is.
func (s *Server) checkSlugFree(slug string) error {
	taken, err := takenSlugs(s.store.writeDB)
	if box := taken[slug]; err == nil && box != "" {
		return errSlugTaken(slug, box)
	}
	return err
}

func errSlugTaken(slug, box string) error {
	return rpc.Errorf(rpc.Conflict, "the slug %q would take the name of box %s for its templates: remove that box (hutch rm %s) or choose another slug", slug, box, box)
}

// step prints a heading for one build step.
func step(out io.Writer, format string, args ...any) {
	fmt.Fprintf(out, "\n==> "+format+"\n", args...)
}

// stepStall is how long a step that prints as it goes may say nothing before
// it counts as stuck.
var stepStall = 5 * time.Minute

// setupStall is stepStall for the setup of a box as a whole, much of which
// prints nothing. It leaves a silent fetch its whole fetchTimeout.
var setupStall = fetchTimeout + 5*time.Minute

// errStalled is what ends a step that made no progress.
var errStalled = errors.New("so it was stopped")

// bounded runs one step of making a box, and stops it once it has written
// nothing to stdout or stderr for limit.
func bounded(ctx context.Context, limit time.Duration, stdout, stderr io.Writer, do func(ctx context.Context, stdout, stderr io.Writer) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stalled := fmt.Errorf("no progress for %s, %w", limit, errStalled)
	t := time.AfterFunc(limit, func() { cancel(stalled) })
	defer t.Stop()
	heard := func(w io.Writer) io.Writer {
		return writerFunc(func(b []byte) (int, error) {
			t.Reset(limit)
			return w.Write(b)
		})
	}
	err := do(ctx, heard(stdout), heard(stderr))
	if err != nil && errors.Is(context.Cause(ctx), stalled) {
		return stalled
	}
	return err
}

// runStep is run, limited by stepStall.
func (s *Server) runStep(ctx context.Context, w *workerConn, box string, e api.ExecParams, stdout, stderr io.Writer) error {
	return bounded(ctx, stepStall, stdout, stderr, func(ctx context.Context, stdout, stderr io.Writer) error {
		return s.run(ctx, w, box, e, stdout, stderr)
	})
}

// run runs argv in a box, streaming its output, and fails on a non-zero exit.
func (s *Server) run(ctx context.Context, w *workerConn, box string, e api.ExecParams, stdout, stderr io.Writer) error {
	e.ID = box
	code, err := s.exec(ctx, w, e, nil, stdout, stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		what := e.Argv[len(e.Argv)-1]
		if len(e.Argv) > 2 && e.Argv[0] == "sh" {
			what = e.Argv[0] + " " + e.Argv[1] + " …"
		}
		return fmt.Errorf("%s exited %d", what, code)
	}
	return nil
}

func (s *Server) templateBuild(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	environment, p, err := s.templateParams(params)
	if err != nil {
		return nil, err
	}
	stdout, stderr := out.Writers()
	id := templateBoxID(environment)
	unlock, err := s.lockBuild(ctx, id, stdout)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.buildBox(ctx, environment, p, id, stdout, stderr, false)
}

// templateParams is the environment a template call names, and what it asks for.
func (s *Server) templateParams(params json.RawMessage) (environment api.Environment, p api.TemplateParams, err error) {
	if err := rpc.Decode(params, &p); err != nil {
		return environment, p, err
	}
	if environment, err = s.lookupEnvironment(p.Environment); err != nil {
		return environment, p, err
	}
	p.Environment = environment.ID
	return environment, p, nil
}

// writeRecipe makes p's recipe the one in box. dev owns it, so an agent in the
// template box can change it there.
func (s *Server) writeRecipe(ctx context.Context, w *workerConn, box string, p api.TemplateParams) error {
	script := "rm -rf " + recipeDir + " && mkdir -p " + recipeDir + " && chown dev:dev " + recipeDir
	if err := s.run(ctx, w, box, api.ExecParams{User: "root", Dir: workspace, Argv: []string{"sh", "-c", script}}, io.Discard, io.Discard); err != nil {
		return err
	}
	var files []guestproto.File
	for name, data := range p.Recipe {
		files = append(files, guestproto.File{Path: recipeDir + "/" + name, Mode: 0o644, Data: data})
	}
	if len(files) == 0 {
		return nil
	}
	return rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{Files: files}}, nil)
}

// buildBox runs the recipe at p's commits in a fresh VM, the environment's template box
// (or a diagnostic box when diagnostic is true), replacing any template box there
// was. A failed build leaves the box to inspect.
func (s *Server) buildBox(ctx context.Context, environment api.Environment, p api.TemplateParams, id string, stdout, stderr io.Writer, diagnostic bool) (api.Box, error) {
	ctx, cancel := context.WithTimeout(ctx, p.BuildTimeout)
	defer cancel()
	if err := s.setTemplateNetwork(environment, &p); err != nil {
		return api.Box{}, err
	}
	// No one is asked to grant here, so the build says what it goes without.
	if cfg, err := s.settingsWith(environment, p.Recipe["hutch.toml"]); err == nil {
		for _, w := range withheld(cfg, environment) {
			fmt.Fprintf(stderr, "warning: hutch.toml asks for more than you've granted: %s %s\n", w.Key, config.Display(w.Withheld))
		}
	}
	// A build the token may not make leaves the template box there was.
	if _, err := s.grantsFor(ctx, p.Credentials, p.Profile, "", environment.ID); err != nil {
		return api.Box{}, err
	}
	if existing, err := s.store.box(id); err == nil {
		if diagnostic {
			return api.Box{}, rpc.Errorf(rpc.Conflict, "diagnostic box %s already exists", id)
		}
		if existing.Kind != api.BoxTemplate {
			return api.Box{}, rpc.Errorf(rpc.Conflict, "box %s already exists and is not a template box", id)
		}
		fmt.Fprintf(stdout, "Replacing the template box %s; changes made in it by hand are discarded.\n", id)
		if err := s.removeBox(ctx, id); err != nil {
			return api.Box{}, err
		}
	}
	// Resolving commits in the new box can fail before checkout, leaving nothing to inspect.
	unresolved := len(p.Commits) == 0 && len(environment.Repos) > 0
	discard := func(err error) (api.Box, error) {
		if _, gone := s.store.box(id); gone == nil {
			err = errors.Join(err, s.removeBox(context.WithoutCancel(ctx), id))
		}
		return api.Box{}, err
	}
	b, w, err := s.bootTemplateBuild(ctx, environment, p, id, stdout, stderr, diagnostic)
	// However far the build gets, its box is left locked down.
	lock := func() error { return s.lockDown(context.WithoutCancel(ctx), b, p) }
	limited := false // the recipe's own scripts run under the limit
	if err != nil {
		if unresolved {
			return discard(err)
		}
		return b, errors.Join(err, lock())
	}
	fail := func(err error) (api.Box, error) {
		if limited {
			err = fmt.Errorf("%w%s", err, limitNote(p.Egress))
		}
		err = errors.Join(err, lock())
		if diagnostic {
			return b, err
		}
		return b, fmt.Errorf("%w\n  the template box is left running: hutch template shell", err)
	}

	if p.Commits, err = s.resolveCommits(ctx, w, id, environment.Repos, p.Refs, p.Commits, false, stdout); err != nil {
		if unresolved {
			return discard(err)
		}
		return fail(err)
	}
	// They were cloned before the root repository's commit was known.
	if root := p.RootCommit(); unresolved && root != "" {
		for _, r := range environment.Repos {
			if r.Path == api.RootPath {
				continue
			}
			tracked, msg, code, err := s.execCaptureInBox(ctx, w, id, workspace, []string{"git", "ls-tree", "--name-only", root, "--", r.Path})
			if err == nil && code != 0 {
				err = fmt.Errorf("git ls-tree: %s", strings.TrimSpace(msg))
			} else if err == nil && tracked != "" {
				err = rpc.Errorf(rpc.Invalid, "clone %s into %s: the repository at . tracks %s: another one there would overwrite its files", r.Repo, repoDir(r.Path), r.Path)
			}
			if err != nil {
				return discard(err)
			}
		}
	}
	for _, r := range cloneOrder(environment.Repos) {
		commit := p.Commits[r.Path]
		step(stdout, "checkout %.12s (%s)", commit, r.Path)
		if err := s.run(ctx, w, id, api.ExecParams{Dir: repoDir(r.Path), Argv: []string{"git", "-c", "core.hooksPath=/dev/null", "checkout", "-q", "--detach", commit}}, stdout, stderr); err != nil {
			return fail(fmt.Errorf("commit %.12s of %s is not on the remote (push it first): %w", commit, r.Repo, err))
		}
	}

	sampleCtx, stopSampling := context.WithCancel(ctx)
	peaks := make(chan api.Peaks, 1)
	go func() { peaks <- s.samplePeaks(sampleCtx, w, id) }()
	defer stopSampling()

	agents, err := s.agentSetKey(p.Recipe["hutch.toml"])
	if err != nil {
		return fail(err)
	}
	if err := s.installAgents(ctx, w, id, p.Recipe["hutch.toml"], stdout, stderr); err != nil {
		return fail(err)
	}
	// Hutch's own setup is done: the environment's secrets and code come after.
	if err := lock(); err != nil {
		return fail(err)
	}
	// Under the limit: a submodule's address is the repository's to choose.
	if err := s.initSubmodules(ctx, w, id, environment.Repos, stderr); err != nil {
		return fail(err)
	}
	limited = p.Egress.Restricted()
	if _, err := s.bringSecrets(ctx, w, id, environment.ID, false, false, stdout); err != nil {
		return fail(err)
	}
	if _, ok := p.Recipe["services"]; ok {
		step(stdout, "services")
		if err := s.run(ctx, w, id, api.ExecParams{User: "root", Dir: workspace, Argv: []string{"sh", "-c",
			"install -m644 " + recipeDir + "/services" + " " + guestproto.ServicesPath + " && kill -HUP 1"}}, stdout, stderr); err != nil {
			return fail(err)
		}
	}
	if _, ok := p.Recipe["on-create.sh"]; ok {
		step(stdout, "on-create.sh (as dev)")
		if err := s.run(ctx, w, id, api.ExecParams{Dir: workspace, Argv: []string{"bash", "-eo", "pipefail", recipeDir + "/on-create.sh"}}, stdout, stderr); err != nil {
			return fail(err)
		}
	}

	_, verify := p.Recipe["verify.sh"]
	if verify {
		step(stdout, "verify.sh (as dev)")
		if err := s.run(ctx, w, id, api.ExecParams{Dir: workspace, Argv: []string{"bash", "-eo", "pipefail", recipeDir + "/verify.sh"}}, stdout, stderr); err != nil {
			return fail(err)
		}
	}
	stopSampling()
	pk := <-peaks
	pk.OfVCPUs, pk.OfMiB, pk.At = p.VCPUs, p.MemMiB, time.Now().UTC()
	if !diagnostic {
		s.store.setPeaks(environment.ID, pk)
	}
	fmt.Fprintf(stdout, "\nPeak use: %.1f GB memory, %.1f vCPUs (of %d vCPU, %.0f GB)\n", float64(pk.MemMiB)/1024, pk.CPUs, p.VCPUs, float64(p.MemMiB)/1024)

	// Whatever verify.sh left running would be running in every box; the services
	// (each in its own session, started by init) stay.
	s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", stopLeftovers}}, io.Discard, io.Discard)

	// Verified, it's published as it is, also after a power cut.
	if err := s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sync"}}, io.Discard, stderr); err != nil {
		return fail(err)
	}

	kind := api.BoxTemplate
	if diagnostic {
		kind = ""
	}
	if err := s.store.putMeta(id, boxMeta{environment: environment.ID, kind: kind, commits: p.Commits, recipeDigest: p.RecipeDigest, configVersion: environment.ConfigVersion, verified: true, isolated: environment.Isolated}); err != nil {
		return b, err
	}
	if err := s.store.setAgents(id, agents); err != nil {
		return b, err
	}
	if verify {
		fmt.Fprintf(stdout, "\nBuilt and verified %s in %s.\n", commitsLabel(p.Commits), id)
	} else {
		fmt.Fprintf(stdout, "\nBuilt %s in %s. The recipe has no verify.sh, so nothing checked that the environment builds or runs here.\n", commitsLabel(p.Commits), id)
	}
	return b, nil
}

// limitNote explains a failure of a recipe script that the box's network may
// have caused.
func limitNote(egress keys.EgressMode) string {
	return fmt.Sprintf("\n  it ran with network.egress = %s, which refuses a download from any host that isn't allowed (curl and git report 403): add the host to network.domains in hutch.toml, or download it in the Dockerfile", egress)
}

// servicePIDs prints the process of each running service of the recipe.
const servicePIDs = `sed 's/},{/}\n{/g' ` + guestproto.InitStatusPath + ` 2>/dev/null | grep '"uid":1000' | sed 's/.*"pid":\([0-9]*\).*/\1/' | grep -vx 0`

// stopLeftovers kills dev's processes outside the sessions of init's services.
const stopLeftovers = `keep=" $(` + servicePIDs + ` | tr '\n' ' ') "
for p in $(pgrep -u dev); do s=$(ps -o sid= -p $p | tr -d ' '); case "$keep" in *" $s "*) ;; *) kill -KILL $p 2>/dev/null;; esac; done; true`

// bootTemplateBuild cold boots the environment's template box from its image (built
// first when the recipe changed) with its repositories cloned under /workspace
// and its recipe in recipeDir.
func (s *Server) bootTemplateBuild(ctx context.Context, environment api.Environment, p api.TemplateParams, id string, stdout, stderr io.Writer, diagnostic bool) (api.Box, *workerConn, error) {
	n := templateBoxFrom(buildingTemplate, environment, &p, id)
	n.meta = boxMeta{environment: environment.ID, kind: api.BoxTemplate, configVersion: environment.ConfigVersion, isolated: environment.Isolated}
	// A diagnostic build is never the environment's template box, even while it
	// builds.
	if diagnostic {
		n.meta.kind, n.imageID = api.BoxWork, id
	}
	return s.makeBox(ctx, n, stdout, stderr)
}

// lockDown gives freshly booted box b the limit on its network that p asks for,
// on the running VM: anything less is an error.
func (s *Server) lockDown(ctx context.Context, b api.Box, p api.TemplateParams) error {
	if !p.Egress.Restricted() || b.State != api.BoxRunning {
		return nil
	}
	applied, err := s.applyBoxNetwork(ctx, b, p.Egress, p.Domains, api.InboundProxy)
	if err == nil && applied != "live" {
		err = errors.New("its machine can't be reached")
	}
	if err != nil {
		return fmt.Errorf("lock down the network of %s: %w", b.ID, err)
	}
	return nil
}

// prepareRepoScript readies $1 for the clone of the repository at path $2,
// which the root one (when there is one) is told to leave out. It prints
// "checkout <origin>" when there is one already, and refuses to clone over files,
// including those commit $3 of the root repository tracks there.
const prepareRepoScript = `if [ "$2" != . ] && [ -d /workspace/.git ]; then
  mkdir -p /workspace/.git/info
  grep -qxF "/$2/" /workspace/.git/info/exclude 2>/dev/null || echo "/$2/" >> /workspace/.git/info/exclude
fi
if [ -e "$1/.git" ]; then echo "checkout $(git -C "$1" config --get remote.origin.url)"; exit 0; fi
[ "$2" != . ] || exit 0
if [ -d /workspace/.git ] && [ -n "$(git -C /workspace ls-tree --name-only "${3:-HEAD}" -- "$2" 2>/dev/null)" ]; then
  echo "the repository at . tracks $2: another one there would overwrite its files" >&2; exit 2
fi
if [ -L "$1" ] || { [ -e "$1" ] && { [ ! -d "$1" ] || [ -n "$(ls -A "$1")" ]; }; }; then
  echo "$1 already exists and is not empty" >&2; exit 2
fi
mkdir -p "$1" || exit
case "$(cd "$1" && pwd -P)/" in "$(cd /workspace && pwd -P)"/?*) ;; *) echo "$1 is outside /workspace" >&2; exit 2 ;; esac`

// cloneRepo clones r into box id unless it is there. rootURL, when set, is where
// the root repository is cloned from.
func (s *Server) cloneRepo(ctx context.Context, w *workerConn, id string, r api.EnvironmentRepo, rootURL, rootCommit string, stdout, stderr io.Writer) error {
	dir, url := repoDir(r.Path), "https://"+r.Repo+".git"
	if r.Path == api.RootPath && rootURL != "" {
		url = rootURL
	}
	var found, msg bytes.Buffer
	if err := s.run(ctx, w, id, api.ExecParams{Argv: []string{"sh", "-c", prepareRepoScript, "sh", dir, r.Path, rootCommit}}, &found, &msg); err != nil {
		if why := strings.TrimSpace(msg.String()); why != "" {
			return rpc.Errorf(rpc.Invalid, "clone %s into %s: %s", r.Repo, dir, why)
		}
		return fmt.Errorf("clone %s into %s: %w", r.Repo, dir, err)
	}
	if origin, ok := strings.CutPrefix(strings.TrimSpace(found.String()), "checkout "); ok {
		if have, err := normalizeRepo(origin); err == nil && !strings.EqualFold(have, r.Repo) {
			return rpc.Errorf(rpc.Conflict, "%s has %s at %s, not %s: remove it (hutch rm %s) and build again", id, have, dir, r.Repo, id)
		}
		return nil
	}
	step(stdout, "clone %s", url)
	if err := s.run(ctx, w, id, api.ExecParams{Argv: []string{"git", "clone", "-q", url, dir}}, stdout, io.MultiWriter(stderr, &msg)); err != nil {
		if _, ok := githubRepo(r.Repo); ok {
			// The account may have changed since the build began.
			if acct, _, aerr := s.boxGitHub(id); aerr == nil && acct != nil {
				err = fmt.Errorf("%w; the environment's GitHub account is %s: if that one can't see the repository, hutch env github <account>", err, acct.Login)
			} else if aerr == nil {
				err = fmt.Errorf("%w; the environment has no GitHub account, which a private repository needs: hutch login gh, then hutch env github <account>", err)
			}
		}
		return refused(fmt.Errorf("clone: %w", err), msg.String())
	}
	return nil
}

// nonImageRecipeFiles are recipe files that run inside the VM or configure Hutch
// rather than affecting the Dockerfile image build.
var nonImageRecipeFiles = map[string]bool{
	"on-create.sh":   true,
	"verify.sh":      true,
	"services":       true,
	"hutch.toml":     true,
	"fingerprint.sh": true,
}

func recipeImageName(slug string, recipe map[string][]byte) string {
	h := sha256.New()
	names := make([]string, 0, len(recipe))
	for n := range recipe {
		if nonImageRecipeFiles[n] {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", n, len(recipe[n]))
		h.Write(recipe[n])
	}
	return fmt.Sprintf("%s-%x", slug, h.Sum(nil))[:len(slug)+13]
}

func templateImageName(slug string, p api.TemplateParams) string {
	switch {
	case p.Image != "":
		return fmt.Sprintf("%s-%x", slug, sha256.Sum256([]byte(p.Image)))[:len(slug)+13]
	case p.Recipe["Dockerfile"] != nil:
		return recipeImageName(slug, p.Recipe)
	default:
		return api.DefaultImage
	}
}

// buildImage builds the template's image on w: the recipe's Dockerfile, the
// published image the environment names, or neither, the default image. An image is
// named after what it's built from, so an unchanged recipe reuses it.
func (s *Server) buildImage(ctx context.Context, w *workerConn, name string, p api.TemplateParams, out io.Writer, diagnostic bool) (image, from string, err error) {
	cfg, err := s.settingsOn(w.id)
	if err != nil {
		return "", "", err
	}
	bp := api.ImageBuildParams{Name: name, CacheBytes: cfg.Size("machine.build_cache"), Reuse: true, Pins: p.Pins}
	switch {
	case p.Image != "":
		bp.Ref = p.Image
		step(out, "image %s", p.Image)
	case p.Recipe["Dockerfile"] != nil:
		bp.Files = p.Recipe
		step(out, "image from the recipe's Dockerfile")
	}
	if diagnostic {
		bp.Reuse, bp.NoCache = false, true
	}
	ctx, cancel := context.WithTimeout(ctx, p.BuildTimeout)
	defer cancel()
	var img api.Image
	if err := rpc.CallOutput(ctx, w.sess, api.ImageBuild, bp, &img, out, out); err != nil {
		return "", "", fmt.Errorf("image: %w", err)
	}
	from = strings.Join(img.Sources, ", ")
	if from != "" && bp.Name != api.DefaultImage {
		fmt.Fprintf(out, "%s, from %s\n", img.Name, from)
	}
	return img.Name, from, nil
}

func (s *Server) templatePublish(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	environment, p, err := s.templateParams(params)
	if err != nil {
		return nil, err
	}
	stdout, stderr := out.Writers()
	id := templateBoxID(environment)
	unlock, err := s.lockBuild(ctx, id, stdout)
	if err != nil {
		return nil, err
	}
	defer unlock()
	m, err := s.store.meta(id)
	if err != nil {
		return nil, err
	}
	b, _ := s.store.box(id)
	secrets, _, err := s.environmentSecretFiles(environment.ID)
	if err != nil {
		return nil, err
	}
	agents, err := s.agentSetKey(p.Recipe["hutch.toml"])
	if err != nil {
		return nil, err
	}
	reuse := m.verified && m.agents == agents && m.secrets.equal(recordOf(secrets)) && m.recipeDigest == p.RecipeDigest &&
		b.State == api.BoxRunning &&
		m.isolated == environment.Isolated && m.commits[api.RootPath] == p.RootCommit()
	if reuse {
		// The other repositories are compared with what a build would take now.
		want := p.Commits
		if len(environment.Repos) > 0 {
			w, err := s.workerFor(id)
			if err != nil {
				return nil, err
			}
			// One the box lacks can't be resolved in it, which means a build.
			want, err = s.resolveCommits(ctx, w, id, environment.Repos, p.Refs, p.Commits, true, stdout)
			if err != nil {
				want = nil
			}
		}
		reuse = maps.Equal(want, m.commits)
	}
	if reuse {
		// The version takes the box's logins.
		logins, err := s.store.boxCredentials(id)
		if err != nil {
			return nil, err
		}
		if prof := keys.GrantProfile(logins); prof != "" {
			if err := s.allowGrant(ctx, prof); err != nil {
				return nil, err
			}
		}
		fmt.Fprintf(stdout, "Using the build of %s in %s.\n", commitsLabel(m.commits), id)
	} else if _, err := s.buildBox(ctx, environment, p, id, stdout, stderr, false); err != nil {
		return nil, err
	}
	w, err := s.workerFor(id)
	if err != nil {
		return nil, err
	}
	t, err := s.publishVersion(ctx, w, environment, id, p, publishing{}, 0, stdout)
	if err == nil {
		s.pruneVersions(ctx, environment.ID)
	}
	return t, err
}

var errSuperseded = rpc.Errorf(rpc.Conflict, "another template version was put in use meanwhile")

// lockBuild is held while box id is built and published, so that nobody replaces a
// build another operation is making.
func (s *Server) lockBuild(ctx context.Context, id string, out io.Writer) (unlock func(), err error) {
	soon, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if unlock, err = s.building.lockContext(soon, id); err == nil {
		return unlock, nil
	}
	fmt.Fprintf(out, "%s is being built or published already: waiting until that's done\n", id)
	return s.building.lockContext(ctx, id)
}

// publishVersion saves box id, a build of the environment at p's commits with its
// services up, tries it, and makes it v: the environment's next template version, or
// with v.Class a version's build for that class. With after set, it's a refresh of
// v<after>, published only while that one is still in use (errSuperseded).
func (s *Server) publishVersion(ctx context.Context, w *workerConn, environment api.Environment, id string, p api.TemplateParams, v publishing, after int, stdout io.Writer) (api.Template, error) {
	if err := s.refuseCreating(ctx, id); err != nil {
		return api.Template{}, err
	}
	ctx, release, err := s.hold(ctx, id, holdOpen, "being published", stdout)
	if err != nil {
		return api.Template{}, err
	}
	// Given up before the caller prunes versions: that takes templateRemoval,
	// which comes before a box.
	defer release()
	step(stdout, "wait for services")
	if err := s.waitQuiet(ctx, w, id, p.QuietTimeout); err != nil {
		return api.Template{}, err
	}
	s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", "sync; echo 3 > /proc/sys/vm/drop_caches"}}, io.Discard, io.Discard)

	step(stdout, "publish")
	defer s.setKind(ctx, id, holdSleep)()
	b, err := s.store.box(id)
	if err != nil {
		return api.Template{}, err
	}
	if err := bounded(ctx, saveLimit(b.MemMiB), io.Discard, io.Discard, func(ctx context.Context, _, _ io.Writer) (err error) {
		b, err = s.callForBox(ctx, w, api.BoxSleep, api.IDParams{ID: id})
		return err
	}); err != nil {
		return api.Template{}, fmt.Errorf("save %s: %w", id, err)
	}
	if err := s.tryBuild(ctx, w, environment, b, after > 0, stdout); err != nil {
		return api.Template{}, err
	}
	in, err := s.beginPublish(ctx, w, environment, b, p, v, after)
	if err != nil {
		return api.Template{}, err
	}
	// Decided: whether or not the caller waits, it ends as a version or as nothing.
	for {
		_, err := s.finishPublish(context.WithoutCancel(ctx), w, in)
		if err == nil {
			break
		}
		if _, pending, perr := s.store.intent(in.id); perr != nil || !pending {
			return api.Template{}, errors.Join(err, perr)
		}
		// Its machine may have dialed in again before there was anything to settle.
		now, werr := s.worker(w.id)
		if werr != nil || now == w {
			return api.Template{}, fmt.Errorf("%w; v%d is finished once %s can be reached", err, in.Publish.Version, w.info.Name)
		}
		w = now
	}
	go s.sweepImages()
	fmt.Fprintf(stdout, "\nTemplate v%d = recipe @ %s\n", in.Publish.Version, commitsLabel(in.Publish.Commits))
	return in.Publish.Template, nil
}

// tryBuild makes a box from the saved build, as a user's would be, and removes
// it: a version that no box can start from is never published. The lead records only
// that the box was begun, so it's in no list, and one that was cut off goes.
func (s *Server) tryBuild(ctx context.Context, w *workerConn, environment api.Environment, build api.Box, yield bool, stdout io.Writer) (err error) {
	step(stdout, "start a box from it, to try it")
	n := need{memMiB: build.MemMiB, vcpus: build.VCPUs, yield: yield}
	var release func()
	if yield {
		_, release, err = s.place(n, w.id)
	} else {
		_, release, err = s.placeWait(ctx, n, w.id, build.ID, stdout)
	}
	if err != nil {
		return err
	}
	defer release()
	in := intent{id: "create " + randomHex(8), kind: intentCreate, target: environment.Slug + "-try-" + randomHex(3), worker: w.id,
		intentData: intentData{Environment: environment.ID}}
	if ctx, err = s.live.begin(ctx, in.id, "the trial of "+build.ID, environment.ID); err != nil {
		return err
	}
	defer s.live.end(in.id)
	if err := s.store.putCreate(in, false); err != nil {
		return err
	}
	defer s.giveUp(context.WithoutCancel(ctx), in)
	err = bounded(ctx, bootLimit, io.Discard, io.Discard, func(ctx context.Context, _, _ io.Writer) error {
		// Its services run, and reach nothing.
		if err := rpc.Call(ctx, w.sess, api.BoxFork, api.ForkParams{Source: build.ID, ID: in.target, Creating: true, FreshGuest: true, Egress: keys.EgressDeny}, nil); err != nil {
			return err
		}
		code, err := guestproto.RunCommand(ctx, func(ctx context.Context) (net.Conn, error) {
			return rpc.OpenStream(ctx, w.sess, api.BoxGuest, api.IDParams{ID: in.target})
		}, guestproto.Exec{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
		if err == nil && code != 0 {
			err = fmt.Errorf("true exited %d in it", code)
		}
		return err
	})
	if err == nil || ctx.Err() != nil {
		return cmp.Or(err, context.Cause(ctx))
	}
	// So the next publish builds again, rather than take this build as it is.
	_, uerr := s.store.exec(`UPDATE box_meta SET verified = 0 WHERE box_id = ?`, build.ID)
	return errors.Join(fmt.Errorf("not published: a box made from %s doesn't start: %w\n  the build is kept to look at until the next one replaces it", build.ID, err), uerr)
}

var errVersionRemoved = rpc.Errorf(rpc.Conflict, "the template version was removed while it was being built")

// beginPublish settles what build b on w becomes, and records that it's becoming that.
func (s *Server) beginPublish(ctx context.Context, w *workerConn, environment api.Environment, b api.Box, p api.TemplateParams, v publishing, after int) (intent, error) {
	defer s.templateNumber.lock(environment.ID)()
	built, err := s.store.meta(b.ID)
	if err != nil {
		return intent{}, err
	}
	versions, err := s.store.templates(environment.ID)
	if err != nil {
		return intent{}, err
	}
	if v.Class != "" && !slices.ContainsFunc(versions, func(t api.Template) bool { return t.Version == v.Version }) {
		return intent{}, errVersionRemoved
	}
	if v.Class == "" {
		// One that was cut off keeps its number until its machine is back.
		pending, err := s.store.intents(intentPublish)
		if err != nil {
			return intent{}, err
		}
		var last int
		if err := s.store.readDB.QueryRow(`SELECT last_version FROM environments WHERE id = ?`, environment.ID).Scan(&last); err != nil {
			return intent{}, err
		}
		n := last
		for _, in := range pending {
			if in.Environment == environment.ID {
				n = max(n, in.Publish.Version)
			}
		}
		// A publish still waiting is newer than a refresh would be.
		if after > 0 && (n != last || versionInUse(versions).Version != after) {
			return intent{}, errSuperseded
		}
		// A lead restored from an older backup may have a later version as a box.
		name := func() string { return fmt.Sprintf("%s-v%d", environment.Slug, n) }
		for err = nil; err == nil; _, err = s.store.box(name()) {
			n++
		}
		if rpc.KindOf(err) != rpc.NotFound {
			return intent{}, err
		}
		if p.Agents == nil {
			p.Agents = s.agentNames(p.Recipe["hutch.toml"])
		}
		// What the build checked out, which p may name only some of.
		if built.commits != nil {
			p.Commits = built.commits
		}
		params, err := json.Marshal(p)
		if err != nil {
			return intent{}, err
		}
		v = publishing{Agents: built.agents, Params: string(params), Refreshes: after, Template: api.Template{Environment: environment.ID, Version: n, Commits: p.Commits,
			RecipeDigest: p.RecipeDigest, ConfigVersion: environment.ConfigVersion, Box: name(), Created: time.Now().UTC(), Image: built.image}}
	}
	v.Built = b.Created
	uid := "b-" + randomHex(8)
	in := intent{id: "publish " + randomHex(8), kind: intentPublish, target: b.ID, worker: w.id,
		intentData: intentData{Environment: environment.ID, UID: uid, Gen: b.Generation, Prefix: s.versionStore(environment.ID, uid).Prefix, Publish: &v}}
	s.hostEnvironment(ctx, w, environment.ID)
	if err := s.clearName(ctx, w, v.Box); err != nil {
		return intent{}, err
	}
	return in, s.store.putIntent(in)
}

// finishPublish has w rename the build, which does nothing when it has, and records
// the version. If w refuses, or the version can't be recorded, it's given up and the
// build stays; if w is lost first, settlePublishes or finishRemovals does this again.
func (s *Server) finishPublish(ctx context.Context, w *workerConn, in intent) (b api.Box, err error) {
	v := in.Publish
	err = rpc.Call(ctx, w.sess, api.BoxRename, api.RenameParams{ID: in.target, NewID: v.Box, Created: v.Built, Generation: in.Gen,
		Store: &api.Store{Environment: in.Environment, Prefix: in.Prefix}}, &b)
	if err == nil {
		v.renamed = true
		b.Worker, b.Environment, b.Creating = w.id, in.Environment, ""
		err = s.store.recordVersion(in, b)
	}
	if err != nil {
		// Whoever else was finishing it may have.
		if b, berr := s.store.box(v.Box); berr == nil && b.UID == in.UID {
			return b, nil
		}
		if rpc.Answered(err) || rpc.KindOf(err) != "" {
			s.carryOut(ctx, s.undo(in), w)
		}
	}
	return b, err
}

// refreshTemplate starts making a fresh version of an environment's template v<version>,
// whose saved memory holds an older guest than this machine's, so its forks stop
// cold booting. At most one runs per environment; forks never wait on it. It waits
// in the background for room, up to an hour.
func (s *Server) refreshTemplate(ctx context.Context, environment string, version int) {
	id := "refresh " + environment
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Hour)
	ctx, err := s.live.begin(ctx, id, fmt.Sprintf("the refresh of template v%d", version), environment)
	if err != nil {
		cancel()
		return
	}
	go func() {
		defer cancel()
		defer s.live.end(id)
		t, err := s.refreshVersion(ctx, environment, version)
		if err != nil {
			log.Printf("refresh template %s v%d: %v", environment, version, err)
			return
		}
		log.Printf("refreshed template %s v%d as v%d, with this machine's guest", environment, version, t.Version)
	}()
}

// agentsOutdated says v was installed with other agents than there are now (a
// version from before this was recorded counts, once): its forks lack some. One
// with a limited network keeps its agents until it's rebuilt, as an isolated one
// does: installing others in a fork would take the network, with the
// environment's services running in it.
func (s *Server) agentsOutdated(v api.Template) bool {
	if m, err := s.store.meta(v.Box); err != nil || m.isolated {
		return false
	}
	var p api.TemplateParams
	if raw, err := s.store.templateParams(v.Environment, v.Version); err == nil && json.Unmarshal([]byte(raw), &p) == nil && p.Egress.Restricted() {
		return false
	}
	key, err := s.agentSetKey(p.Recipe["hutch.toml"])
	return err == nil && key != v.Agents
}

// refreshVersion saves a box forked from v<version>, the version in use, as
// the next one, with v<version>'s commit, secrets, image, logins and build
// settings. The fork cold boots with this machine's guest. It never touches the
// template box, which may hold work. It waits for room first, outside the gate.
func (s *Server) refreshVersion(ctx context.Context, environment string, version int) (api.Template, error) {
	for {
		if err := s.waitRefreshRoom(ctx, environment, version); err != nil {
			return api.Template{}, err
		}
		t, err := s.tryRefreshVersion(ctx, environment, version)
		var lim *limitError
		if !errors.Is(err, errNoRoom) && !errors.As(err, &lim) {
			return t, err
		}
		select {
		case <-ctx.Done():
			return api.Template{}, ctx.Err()
		case <-time.After(roomPoll):
		}
	}
}

func (s *Server) tryRefreshVersion(ctx context.Context, environment string, version int) (api.Template, error) {
	if !s.gate.enter() {
		return api.Template{}, errors.New("this machine is handing the lead to another")
	}
	defer s.gate.leave()
	e, err := s.store.environment(environment)
	if err != nil {
		return api.Template{}, err
	}
	v, unpin, err := s.selectTemplate(environment)
	if err != nil {
		return api.Template{}, err
	}
	defer unpin()
	if v.Version != version {
		return api.Template{}, errSuperseded
	}
	raw, err := s.store.templateParams(environment, v.Version)
	if err != nil || raw == "" {
		return api.Template{}, fmt.Errorf("v%d predates stored build settings; hutch template publish makes a fresh version", v.Version)
	}
	var p api.TemplateParams
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return api.Template{}, err
	}
	logins, err := s.store.boxCredentials(v.Box)
	if err != nil {
		return api.Template{}, err
	}
	agents, err := s.agentSetKey(p.Recipe["hutch.toml"])
	if err != nil {
		return api.Template{}, err
	}
	from, err := s.store.meta(v.Box)
	if err != nil {
		return api.Template{}, err
	}
	if !s.agentsOutdated(v) {
		agents = v.Agents
	}
	id := fmt.Sprintf("%s-v%d-refresh", e.Slug, v.Version)
	// Left by a refresh hutchd stopped in.
	if _, err := s.store.box(id); err == nil {
		if err := s.removeBox(ctx, id); err != nil {
			return api.Template{}, err
		}
	}
	var t api.Template
	m := from
	m.kind, m.version, m.verified, m.uid = api.BoxTemplate, v.Version, true, ""
	_, _, err = s.makeBox(ctx, &newBox{
		row:        templateRefresh,
		ForkParams: api.ForkParams{ID: id, Idle: p.Idle, Allow: p.Allow, Egress: p.Egress, Domains: p.Domains},
		env:        e, version: v, meta: m, from: v.Image,
		then: func(ctx context.Context, w *workerConn, _ api.Box) error {
			if err := s.store.setBoxCredentials(id, logins); err != nil {
				return err
			}
			// A version built with other agents gets the current ones first.
			if agents != v.Agents {
				p.Agents = nil
				if err := s.installAgents(ctx, w, id, p.Recipe["hutch.toml"], io.Discard, io.Discard); err != nil {
					return err
				}
			}
			if err := s.store.setAgents(id, agents); err != nil {
				return err
			}
			// The refreshed version has v's disk, so its config is as old.
			e.ConfigVersion = v.ConfigVersion
			t, err = s.publishVersion(ctx, w, e, id, p, publishing{}, v.Version, io.Discard)
			return err
		},
	}, io.Discard, io.Discard)
	if err == nil {
		s.pruneVersions(ctx, environment)
	}
	return t, err
}

// waitRefreshRoom waits until a box of v<version>'s size fits and no user box is
// queued for room, which goes first. Unlike a box's create it sends no
// notification, and it gives up when v<version> is no longer in use.
func (s *Server) waitRefreshRoom(ctx context.Context, environment string, version int) error {
	for {
		v, unpin, err := s.selectTemplate(environment)
		if err != nil {
			return err
		}
		unpin()
		if v.Version != version {
			return errSuperseded
		}
		_, release, err := s.place(need{memMiB: v.MemMiB, vcpus: v.VCPUs, yield: true}, "")
		if err == nil {
			release()
			return nil
		}
		var lim *limitError
		if !errors.Is(err, errNoRoom) && !errors.As(err, &lim) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(roomPoll):
		}
	}
}

// servicesDown lists the services a template publish would catch down: not
// running, or started less than 3 s ago (crash-looping, or still coming up).
// Boxes run no systemd, so there are no queued jobs or timers to catch; the
// box's init runs only these.
func servicesDown(st []guestproto.ServiceStatus, now time.Time) []string {
	var down []string
	for _, sv := range st {
		if sv.PID == 0 || now.Sub(sv.Since) < 3*time.Second {
			down = append(down, fmt.Sprintf("%s (restarted %d times; see /var/log/hutch)", sv.Name, sv.Fails))
		}
	}
	return down
}

// waitQuiet waits until every service init runs has been up a few seconds: the
// save has them running, not starting.
func (s *Server) waitQuiet(ctx context.Context, w *workerConn, box string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		var out bytes.Buffer
		if err := s.run(ctx, w, box, api.ExecParams{User: "root", Argv: []string{"cat", guestproto.InitStatusPath}}, &out, io.Discard); err != nil {
			return err
		}
		var st []guestproto.ServiceStatus
		if err := json.Unmarshal(out.Bytes(), &st); err != nil {
			return fmt.Errorf("init status: %w", err)
		}
		down := servicesDown(st, time.Now())
		if len(down) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("services not up after %s; every box would start with them down:\n  %s", timeout, strings.Join(down, "\n  "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s *Server) templateList(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.EnvironmentParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	id, err := s.resolveEnvironmentRef(p.Environment)
	if err != nil {
		return nil, err
	}
	return s.store.templates(id)
}

func (s *Server) environmentList(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	ids, err := s.store.environments()
	if err != nil {
		return nil, err
	}
	out := []api.Environment{}
	for _, id := range ids {
		p, err := s.environment(id)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// selectTemplate pins the version in use before removal can see it as unused.
// The caller releases it after recording the fork's base, or on failure.
func (s *Server) selectTemplate(environment string) (api.Template, func(), error) {
	defer s.templateRemoval.lock(environment)()
	versions, err := s.store.templates(environment)
	if err != nil {
		return api.Template{}, nil, err
	}
	v := versionInUse(versions)
	if v.Version == 0 {
		return api.Template{}, nil, errNoTemplate
	}
	s.mu.Lock()
	if s.templateForks == nil {
		s.templateForks = make(map[string]int)
	}
	s.templateForks[v.Box]++
	s.mu.Unlock()
	return v, sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.templateForks[v.Box]--
		if s.templateForks[v.Box] == 0 {
			delete(s.templateForks, v.Box)
		}
	}), nil
}

// Read pins before persisted users: a fork can release its pin only after its
// base is recorded. The caller holds templateRemoval, so no new pin can appear.
func (s *Server) forksInFlight() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.templateForks)
}

// templateBox returns the environment's template box, starting one when there is none:
// a fork of the version in use, or before the first version a fresh VM with the
// repository cloned.
func (s *Server) templateBox(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	environment, p, err := s.templateParams(params)
	if err != nil {
		return nil, err
	}
	id := templateBoxID(environment)
	if b, err := s.store.box(id); err == nil {
		return b, nil
	}
	if err := s.setTemplateNetwork(environment, &p); err != nil {
		return nil, err
	}
	v, unpin, err := s.selectTemplate(environment.ID)
	if err != nil && !errors.Is(err, errNoTemplate) {
		return nil, err
	}
	var from boxMeta
	if err == nil {
		defer unpin()
		if from, err = s.store.meta(v.Box); err != nil {
			return nil, err
		}
		// An isolated box can't start from a disk with the operator's files.
		if environment.Isolated && !from.isolated {
			err = errNoTemplate
		}
	}
	stdout, stderr := out.Writers()
	if errors.Is(err, errNoTemplate) {
		n := templateBoxFrom(templateFromScratch, environment, &p, id)
		n.meta = boxMeta{environment: environment.ID, kind: api.BoxTemplate, configVersion: environment.ConfigVersion, isolated: environment.Isolated}
		b, _, err := s.makeBox(ctx, n, stdout, stderr)
		return b, err
	}
	from.kind, from.version, from.isolated, from.uid = api.BoxTemplate, v.Version, environment.Isolated, ""
	n := templateBoxFrom(templateFromVersion, environment, &p, id)
	n.version, n.unpin, n.meta = v, unpin, from
	b, _, err := s.makeBox(ctx, n, stdout, stderr)
	return b, err
}

// templateBoxFrom is a build or template box of e, as row, with the settings p
// has for it.
func templateBoxFrom(row boxRow, e api.Environment, p *api.TemplateParams, id string) *newBox {
	return &newBox{
		row:        row,
		ForkParams: api.ForkParams{ID: id, Idle: p.Idle, Allow: p.Allow, Egress: p.Egress, Domains: p.Domains, Credentials: p.Credentials, Profile: p.Profile, Worker: p.Worker, VCPUs: p.VCPUs, MemMiB: p.MemMiB},
		diskBytes:  p.DiskBytes, env: e, recipe: p,
	}
}

// templateBranchName is the branch a new template box's checkouts are on.
const templateBranchName = "hutch/template"

// templateBranches puts each repository of a new template box on
// templateBranchName, started from its ref in p. It returns the root one's branch
// and base.
func (s *Server) templateBranches(ctx context.Context, w *workerConn, id string, repos []api.EnvironmentRepo, p api.TemplateParams, stderr io.Writer) (branch, base string, err error) {
	if err := s.fetchOrigins(ctx, w, id, repos); err != nil {
		return "", "", err
	}
	for _, r := range cloneOrder(repos) {
		ref := p.Refs[r.Path]
		if r.Path == api.RootPath {
			ref = cmp.Or(ref, p.Ref)
		} else {
			ref = cmp.Or(ref, r.Ref)
		}
		from, err := s.templateBranch(ctx, w, id, repoDir(r.Path), strings.TrimSpace(ref), stderr)
		if err != nil {
			return "", "", err
		}
		if r.Path == api.RootPath {
			if err := s.store.setBoxGit(id, templateBranchName, from); err != nil {
				return "", "", err
			}
			branch, base = templateBranchName, from
		}
	}
	return branch, base, nil
}

// templateBranch puts the checkout at dir on templateBranchName, started from ref if
// there is one, else as checkoutDir does.
func (s *Server) templateBranch(ctx context.Context, w *workerConn, id, dir, ref string, stderr io.Writer) (base string, err error) {
	base, err = s.checkoutDir(ctx, w, id, dir, templateBranchName, "", false, stderr)
	if err != nil || ref == "" {
		return base, err
	}
	commit, err := s.resolveRemoteCommitInBox(ctx, w, id, dir, ref)
	if err != nil {
		return base, err
	}
	if err := s.run(ctx, w, id, api.ExecParams{Dir: dir, Argv: []string{"git", "-c", "core.hooksPath=/dev/null", "checkout", "-q", "--no-track", "-B", templateBranchName, commit}}, io.Discard, stderr); err != nil {
		return base, fmt.Errorf("checkout %s: %w", ref, err)
	}
	// Its changes are counted against the branch it started from; a tag or
	// commit has none, so against the default one.
	if _, _, code, err := s.execCaptureInBox(ctx, w, id, dir, []string{"git", "rev-parse", "-q", "--verify", "refs/remotes/origin/" + ref}); err != nil {
		return base, err
	} else if code == 0 {
		base = ref
	}
	return base, nil
}

// branchFork puts a fork's checkout at dir on its own branch at the commit it
// was forked at, keeping uncommitted changes. It returns the source's base
// (empty: the default branch).
func (s *Server) branchFork(ctx context.Context, w *workerConn, box, dir, branch, base string, stderr io.Writer) (string, error) {
	var out bytes.Buffer
	if err := s.run(ctx, w, box, api.ExecParams{Dir: dir, Argv: []string{"sh", "-ec", gitShell + `git check-ref-format --branch "$1" >/dev/null 2>&1 || { echo "invalid branch name: $1" >&2; exit 2; }
git switch -q --no-track -C "$1"
echo "${2:-$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')}"`, "sh", branch, base}}, &out, stderr); err != nil {
		return "", fmt.Errorf("branch %s: %w", branch, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// samplePeaks reads the guest's memory and CPU use every two seconds until ctx ends.
func (s *Server) samplePeaks(ctx context.Context, w *workerConn, box string) api.Peaks {
	var peak api.Peaks
	var lastBusy, lastTotal, cores float64
	for {
		var out bytes.Buffer
		err := s.run(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-c", "grep -E '^(MemTotal|MemAvailable):' /proc/meminfo; head -1 /proc/stat; nproc"}}, &out, io.Discard)
		if err == nil {
			var total, avail int
			for _, line := range strings.Split(out.String(), "\n") {
				f := strings.Fields(line)
				switch {
				case len(f) >= 2 && f[0] == "MemTotal:":
					total, _ = strconv.Atoi(f[1])
				case len(f) >= 2 && f[0] == "MemAvailable:":
					avail, _ = strconv.Atoi(f[1])
				case len(f) > 5 && f[0] == "cpu":
					var sum float64
					for _, v := range f[1:] {
						n, _ := strconv.ParseFloat(v, 64)
						sum += n
					}
					idle, _ := strconv.ParseFloat(f[4], 64)
					iowait, _ := strconv.ParseFloat(f[5], 64)
					busy := sum - idle - iowait
					if lastTotal > 0 && sum > lastTotal && cores > 0 {
						peak.CPUs = max(peak.CPUs, cores*(busy-lastBusy)/(sum-lastTotal))
					}
					lastBusy, lastTotal = busy, sum
				case len(f) == 1:
					cores, _ = strconv.ParseFloat(f[0], 64)
				}
			}
			peak.MemMiB = max(peak.MemMiB, (total-avail)/1024)
		}
		select {
		case <-ctx.Done():
			return peak
		case <-time.After(2 * time.Second):
		}
	}
}

// pruneVersions removes an environment's old template versions beyond the newest
// retention.template_versions, keeping the one in use and any a box was forked
// from. Forks share nothing with a version that removing it would break (their
// files are reflinks and hard links), but moves and handoffs later build on it.
func (s *Server) pruneVersions(ctx context.Context, environment string) {
	defer s.templateRemoval.lock(environment)()

	cfg, err := s.settings()
	if err != nil {
		log.Printf("prune %s: %v", environment, err)
		return
	}
	versions, err := s.store.templates(environment)
	if err != nil {
		log.Printf("prune %s: %v", environment, err)
		return
	}
	forks := s.forksInFlight()
	inUse, err := s.store.versionsInUse(environment)
	if err != nil {
		log.Printf("prune %s: %v", environment, err)
		return
	}
	keep := int(cfg.Int("retention.template_versions"))
	for i, v := range versions {
		if i < keep || v.InUse || forks[v.Box] > 0 || len(inUse[v.Version]) > 0 {
			continue
		}
		if _, err := s.removeVersion(ctx, v); err != nil {
			log.Printf("prune %s v%d: %v", environment, v.Version, err)
			continue
		}
		log.Printf("pruned template %s v%d", environment, v.Version)
	}
}

// removeVersion removes a template version, with its builds for other classes and
// every machine's copies.
func (s *Server) removeVersion(ctx context.Context, v api.Template) (still string, err error) {
	builds, err := s.store.templateBuilds(v.Environment, v.Version)
	if err != nil {
		return "", err
	}
	ids := []string{v.Box}
	for _, b := range builds {
		ids = append(ids, b.box)
	}
	slices.Sort(ids)
	ids = slices.DeleteFunc(slices.Compact(ids), func(id string) bool {
		_, err := s.store.box(id)
		return rpc.KindOf(err) == rpc.NotFound
	})
	return s.removeBoxes(ctx, ids, func(tx *sql.Tx) ([]intent, error) {
		return nil, deleteTemplateIn(tx, v.Environment, v.Version)
	})
}

// templateRm removes one of an environment's template versions. It refuses the one
// in use, and without Force one a box was forked from.
func (s *Server) templateRm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.TemplateRmParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	still, err := s.removeTemplateVersion(ctx, p)
	return api.RmResult{Pending: still}, err
}

func (s *Server) removeTemplateVersion(ctx context.Context, p api.TemplateRmParams) (still string, err error) {
	if p.Version <= 0 {
		return "", rpc.Errorf(rpc.Invalid, "version must be a positive number, like v2")
	}
	ref, err := s.resolveEnvironmentRef(p.Environment)
	if err != nil {
		return "", err
	}
	name := s.environmentSlug(ref)
	p.Environment = ref
	if !s.gate.enter() {
		return "", rpc.Errorf(rpc.Unavailable, "this machine is handing the lead to another: try again in a minute")
	}
	defer s.gate.leave()
	defer s.templateRemoval.lock(p.Environment)()

	versions, err := s.store.templates(p.Environment)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(versions, func(t api.Template) bool { return t.Version == p.Version })
	if i < 0 {
		return "", rpc.Errorf(rpc.NotFound, "%s has no template v%d", name, p.Version)
	}
	v := versions[i]
	if v.InUse {
		return "", rpc.Errorf(rpc.Conflict, "v%d is the template version in use, which new boxes start from; put another in use first: hutch template use <version>", v.Version)
	}
	if !p.Force {
		forks := s.forksInFlight()
		if n := forks[v.Box]; n > 0 {
			return "", rpc.Errorf(rpc.Conflict, "v%d has %d forks in progress; moving or handing them off later builds on v%d: --force removes it anyway", v.Version, n, v.Version)
		}
		inUse, err := s.store.versionsInUse(p.Environment)
		if err != nil {
			return "", err
		}
		boxes := inUse[v.Version]
		if len(boxes) > 0 {
			noun := "boxes"
			if len(boxes) == 1 {
				noun = "box"
			}
			return "", rpc.Errorf(rpc.Conflict, "v%d is the base of %d %s (%s); moving or handing them off later builds on v%d: --force removes it anyway",
				v.Version, len(boxes), noun, strings.Join(boxes, ", "), v.Version)
		}
	}
	still, err = s.removeVersion(ctx, v)
	if err != nil {
		return "", fmt.Errorf("remove v%d: %w", v.Version, err)
	}
	log.Printf("removed template %s v%d", p.Environment, v.Version)
	return still, nil
}

func (s *Server) templateUse(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.TemplateUseParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.useTemplateVersion(p)
}

// useTemplateVersion puts a kept version in use, and if asked restores the recipe it
// was built from.
func (s *Server) useTemplateVersion(p api.TemplateUseParams) (out api.TemplateUseResult, err error) {
	if p.Version <= 0 {
		return out, rpc.Errorf(rpc.Invalid, "version must be a positive number, like v2")
	}
	id, err := s.resolveEnvironmentRef(p.Environment)
	if err != nil {
		return out, err
	}
	if !s.gate.enter() {
		return out, rpc.Errorf(rpc.Unavailable, "this machine is handing the lead to another: try again in a minute")
	}
	defer s.gate.leave()
	defer s.templateRemoval.lock(id)()

	versions, err := s.store.templates(id)
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(versions, func(t api.Template) bool { return t.Version == p.Version })
	if i < 0 {
		return out, rpc.Errorf(rpc.NotFound, "%s has no template v%d", s.environmentSlug(id), p.Version)
	}
	now, err := s.store.recipe(id, 0)
	if err != nil {
		return out, err
	}
	out.Version = p.Version
	if now.digest != versions[i].RecipeDigest {
		out.RecipeDiffers, out.RecipeRevision = true, versions[i].RecipeRevision
	}
	if err := s.store.editEnvironment(id, func(tx *sql.Tx) ([]string, error) {
		_, err := tx.Exec(`UPDATE environments SET version_in_use = ? WHERE id = ?`, p.Version, id)
		return nil, err
	}); err != nil {
		return out, err
	}
	log.Printf("template %s v%d is in use", id, p.Version)
	if p.RestoreRecipe && out.RecipeRevision > 0 {
		if _, err := s.restoreRecipe(id, out.RecipeRevision); err != nil {
			return out, fmt.Errorf("v%d is in use, but its recipe isn't restored: %w", p.Version, err)
		}
		out.RecipeRestored = true
	}
	return out, nil
}

// pruneAll applies template retention to every environment, as workers connect.
func (s *Server) pruneAll(ctx context.Context) {
	ids, err := s.store.environments()
	if err != nil {
		return
	}
	for _, id := range ids {
		s.pruneVersions(ctx, id)
	}
}

// stopLimit is how long an environment's delete waits for what runs in it to stop.
var stopLimit = time.Minute

// environmentRm stops what runs in an environment, removes its template box and
// versions, and forgets it. Boxes must be removed first: they hold work.
func (s *Server) environmentRm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.EnvironmentParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	environment, err := s.lookupEnvironment(p.Environment)
	if err != nil {
		return nil, err
	}
	// Before anything is stopped for a delete that's refused.
	if _, err := s.boxesToGo(environment); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, stopLimit, rpc.Errorf(rpc.Conflict, "it had %s to, so %s isn't deleted: delete it once that has ended", stopLimit, environment.Slug))
	defer cancel()
	release, err := s.live.stop(ctx, environment.ID)
	if err != nil {
		return nil, err
	}
	defer release()
	// Only now: a publish that ends takes it, to prune.
	unlock, err := s.templateRemoval.lockContext(ctx, environment.ID)
	if err != nil {
		return nil, fmt.Errorf("the removal of a version hasn't ended: %w", context.Cause(ctx))
	}
	defer unlock()
	for {
		boxes, err := s.boxesToGo(environment)
		if err != nil {
			return nil, err
		}
		still, err := s.removeBoxes(ctx, boxes, func(tx *sql.Tx) ([]intent, error) {
			left, err := s.undoBuilds(tx, environment.ID)
			if err != nil {
				return nil, err
			}
			return append(left, intent{kind: intentPurge, target: environment.Slug, intentData: intentData{Environment: environment.ID, Prefix: s.environmentPrefix(environment.ID)}}),
				deleteEnvironmentIn(tx, environment.ID)
		})
		if err == nil {
			go s.sweepImages()
			return api.RmResult{Pending: still}, nil
		}
		// A machine that connected may have settled a publish, or brought a box back.
		if !errors.Is(err, errBoxesChanged) && rpc.KindOf(err) != rpc.NotFound || ctx.Err() != nil {
			return nil, err
		}
	}
}

// boxesToGo is the boxes that go with an environment, Hutch's own. It refuses while
// there are others, or one that was cut off as it was made: its machine may say that
// it was finished, and somebody works in it.
func (s *Server) boxesToGo(environment api.Environment) (own []string, err error) {
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	var work, snapshots []string
	for _, b := range boxes {
		switch {
		case b.Environment != environment.ID:
		case b.Kind == api.BoxSnapshot:
			if b.Creating == "" {
				snapshots = append(snapshots, b.ID)
			}
		case !workBox(environment, b):
			own = append(own, b.ID)
		case b.Creating != api.CreatingSetup:
			work = append(work, b.ID)
		}
	}
	if len(work) > 0 {
		return nil, rpc.Errorf(rpc.Conflict, "remove its boxes first: %s", strings.Join(work, ", "))
	}
	if len(snapshots) > 0 {
		return nil, rpc.Errorf(rpc.Conflict, "delete its snapshots first: %s", strings.Join(snapshots, ", "))
	}
	begun, err := beingMade(s.store.writeDB, environment.ID)
	for _, in := range begun {
		if in.UID != "" && !s.live.has(in.id) {
			lost, err := s.workerLost(in.worker)
			if _, away := s.worker(in.worker); err != nil || lost || away == nil {
				return nil, cmp.Or(err, rpc.Errorf(rpc.Conflict, "%s was being made in it when hutchd stopped, and may hold work: the bucket says whether it does, and is asked every minute until it answers", in.target))
			}
			w := s.workerName(in.worker)
			return nil, rpc.Errorf(rpc.Conflict, "%s was being made in it on %s when hutchd stopped, and may hold work: start %s, or if it's gone for good, run hutch machine rm %s --lost", in.target, w, w, w)
		}
	}
	return own, err
}
