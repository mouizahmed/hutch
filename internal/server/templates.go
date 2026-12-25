package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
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

var errNoTemplate = errors.New("this environment has no template yet: hutch template snapshot, or hutch new --image base for a bare box without the checkout")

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
	environment, err := s.store.addEnvironment(add)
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
// commits, its versions and what builds them.
var environmentBoxName = regexp.MustCompile(`^(.+)-(?:template|resolve|v[0-9]+(?:-refresh|-[0-9a-f]{6}(?:-build)?)?)$`)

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
	return rpc.Errorf(rpc.Conflict, "the box name %q is reserved for the templates of environment %s: choose another name", name, slug)
}

// checkSlugFree refuses a slug whose environment would name a box there is.
func (s *Server) checkSlugFree(slug string) error {
	boxes, err := s.store.boxes()
	if err != nil {
		return err
	}
	for _, b := range boxes {
		if slugTaking(b.ID) == slug {
			return rpc.Errorf(rpc.Conflict, "the slug %q would take the name of box %s for its templates: remove that box (hutch rm %s) or choose another slug", slug, b.ID, b.ID)
		}
	}
	return nil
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
	return s.buildBox(ctx, environment, p, templateBoxID(environment), stdout, stderr, false)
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
	b, w, err := s.bootTemplateBuild(ctx, environment, p, id, stdout, stderr, diagnostic)
	// However far the build gets, its box is left locked down.
	lock := func() error { return s.lockDown(context.WithoutCancel(ctx), b, p) }
	limited := false // the recipe's own scripts run under the limit
	if err != nil {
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
		return fail(err)
	}
	for _, r := range cloneOrder(environment.Repos) {
		commit := p.Commits[r.Path]
		step(stdout, "checkout %.12s (%s)", commit, r.Path)
		if err := s.run(ctx, w, id, api.ExecParams{Dir: repoDir(r.Path), Argv: []string{"git", "checkout", "-q", "--detach", commit}}, stdout, stderr); err != nil {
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
	limited = p.Egress.Restricted()
	secrets, err := s.installSecrets(ctx, w, id, environment, stdout)
	if err != nil {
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

	kind := api.BoxTemplate
	if diagnostic {
		kind = ""
	}
	if err := s.store.putMeta(id, boxMeta{environment: environment.ID, kind: kind, commits: p.Commits, recipeDigest: p.RecipeDigest, configVersion: environment.ConfigVersion, verified: true, secrets: secrets, isolated: environment.Isolated}); err != nil {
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

// stopLeftovers kills dev's processes outside the sessions of init's services.
const stopLeftovers = `keep=" $(sed 's/},{/}\n{/g' ` + guestproto.InitStatusPath + ` 2>/dev/null | grep '"uid":1000' | sed 's/.*"pid":\([0-9]*\).*/\1/' | tr '\n' ' ') "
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

// buildImage builds the template's image on w: the recipe's Dockerfile, the
// published image the environment names, or neither, the default image. An image is
// named after what it's built from, so an unchanged recipe reuses it.
func (s *Server) buildImage(ctx context.Context, w *workerConn, environment api.Environment, p api.TemplateParams, out io.Writer, diagnosticID string) (name, from string, err error) {
	cfg, err := s.settingsOn(w.id)
	if err != nil {
		return "", "", err
	}
	bp := api.ImageBuildParams{Name: api.DefaultImage, CacheBytes: cfg.Size("machine.build_cache"), Reuse: true, Pins: p.Pins}
	switch {
	case p.Image != "":
		bp.Name, bp.Ref = fmt.Sprintf("%s-%x", environment.Slug, sha256.Sum256([]byte(p.Image)))[:len(environment.Slug)+13], p.Image
		step(out, "image %s", p.Image)
	case p.Recipe["Dockerfile"] != nil:
		bp.Name, bp.Files = recipeImageName(environment.Slug, p.Recipe), p.Recipe
		step(out, "image from the recipe's Dockerfile")
	}
	if diagnosticID != "" {
		bp.Name, bp.Reuse, bp.NoCache = diagnosticID, false, true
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

func (s *Server) templateSnapshot(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	environment, p, err := s.templateParams(params)
	if err != nil {
		return nil, err
	}
	stdout, stderr := out.Writers()
	id := templateBoxID(environment)
	m, err := s.store.meta(id)
	if err != nil {
		return nil, err
	}
	b, _ := s.store.box(id)
	digest, _, err := s.store.environmentSecrets(environment.ID)
	if err != nil {
		return nil, err
	}
	agents, err := s.agentSetKey(p.Recipe["hutch.toml"])
	if err != nil {
		return nil, err
	}
	reuse := m.verified && m.agents == agents && m.secrets == digest && m.recipeDigest == p.RecipeDigest &&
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
	t, err := s.publishVersion(ctx, w, environment, id, p, 0, stdout)
	if err == nil {
		s.pruneVersions(ctx, environment.ID)
	}
	return t, err
}

var errSuperseded = errors.New("a newer template version was published meanwhile")

// publishVersion snapshots box id, a build of the environment at p's commits with its
// services up, as the environment's next template version. With after set, it
// publishes only while v<after> is still the newest version (errSuperseded).
func (s *Server) publishVersion(ctx context.Context, w *workerConn, environment api.Environment, id string, p api.TemplateParams, after int, stdout io.Writer) (api.Template, error) {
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

	step(stdout, "snapshot")
	defer s.setKind(ctx, id, holdSleep)()
	if _, err := s.callForBox(ctx, w, api.BoxSleep, api.IDParams{ID: id}); err != nil {
		return api.Template{}, err
	}
	t, err := s.numberVersion(ctx, w, environment, id, p, after)
	if err != nil {
		return t, err
	}
	fmt.Fprintf(stdout, "\nTemplate v%d = recipe @ %s\n", t.Version, commitsLabel(t.Commits))
	return t, nil
}

// numberVersion renames the snapshotted box id to the environment's next version.
func (s *Server) numberVersion(ctx context.Context, w *workerConn, environment api.Environment, id string, p api.TemplateParams, after int) (api.Template, error) {
	defer s.templateNumber.lock(environment.ID)()
	latest, err := s.store.latestTemplate(environment.ID)
	if err != nil {
		return api.Template{}, err
	}
	n := latest.Version + 1
	if after > 0 && n != after+1 {
		return api.Template{}, errSuperseded
	}
	vid := fmt.Sprintf("%s-v%d", environment.Slug, n)
	// Read before the box's row goes: its meta goes with it.
	built, err := s.store.meta(id)
	if err != nil {
		return api.Template{}, err
	}
	if p.Agents == nil {
		p.Agents = s.agentNames(p.Recipe["hutch.toml"])
	}
	// What the build checked out, which p may name only some of.
	if built.commits != nil {
		p.Commits = built.commits
	}
	s.hostEnvironment(ctx, w, environment.ID)
	vb, err := s.callForBox(ctx, w, api.BoxRename, api.RenameParams{ID: id, NewID: vid, Store: s.versionStore(environment.ID, w.info.Class, n)})
	if err != nil {
		return api.Template{}, err
	}
	logins, err := s.store.boxCredentials(id)
	if err != nil {
		return api.Template{}, err
	}
	if err := s.store.setBoxCredentials(vid, logins); err != nil {
		return api.Template{}, err
	}
	if err := s.store.copyWarnings(id, vid); err != nil {
		return api.Template{}, err
	}
	if err := s.store.deleteBox(id, "snapshotted as "+vid); err != nil {
		return api.Template{}, err
	}
	m := built
	m.kind, m.version, m.verified, m.commits = api.BoxVersion, 0, false, p.Commits
	m.recipeDigest, m.configVersion = p.RecipeDigest, environment.ConfigVersion
	if err := s.store.putMeta(vid, m); err != nil {
		return api.Template{}, err
	}
	t := api.Template{Environment: environment.ID, Version: n, Commits: p.Commits, RecipeDigest: p.RecipeDigest, ConfigVersion: environment.ConfigVersion, Box: vid, VCPUs: vb.VCPUs, MemMiB: vb.MemMiB, Created: time.Now().UTC(), Secrets: built.secrets, Image: built.image, Agents: built.agents}
	if err := s.store.addTemplate(t); err != nil {
		return api.Template{}, err
	}
	if params, err := json.Marshal(p); err == nil {
		s.store.setTemplateParams(environment.ID, n, string(params))
	}
	return t, nil
}

// refreshTemplate starts making a fresh version of an environment's template v<version>,
// whose snapshot holds an older guest than this machine's, so its forks stop
// cold booting. At most one runs per environment; forks never wait on it. It waits
// in the background for room, up to an hour.
func (s *Server) refreshTemplate(ctx context.Context, environment string, version int) {
	if _, busy := s.refreshing.LoadOrStore(environment, true); busy {
		return
	}
	go func() {
		defer s.refreshing.Delete(environment)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Hour)
		defer cancel()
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

// refreshVersion snapshots a box forked from v<version>, the newest version, as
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
		return api.Template{}, fmt.Errorf("v%d predates stored build settings; hutch template snapshot makes a fresh version", v.Version)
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
	m.kind, m.version, m.verified = api.BoxTemplate, v.Version, true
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
			t, err = s.publishVersion(ctx, w, e, id, p, v.Version, io.Discard)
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
// notification, and it gives up when v<version> is no longer the newest version.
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

// servicesDown lists the services a template snapshot would catch down: not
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
// snapshot has them running, not starting.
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

// selectTemplate pins the newest version before removal can see it as unused.
// The caller releases it after recording the fork's base, or on failure.
func (s *Server) selectTemplate(environment string) (api.Template, func(), error) {
	defer s.templateRemoval.lock(environment)()
	versions, err := s.store.templates(environment)
	if err != nil {
		return api.Template{}, nil, err
	}
	if len(versions) == 0 {
		return api.Template{}, nil, errNoTemplate
	}
	v := versions[0]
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
// a fork of the newest version, or before the first version a fresh VM with the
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
	from.kind, from.version, from.isolated = api.BoxTemplate, v.Version, environment.Isolated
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
	base, err = s.checkoutDir(ctx, w, id, dir, templateBranchName, "", stderr)
	if err != nil || ref == "" {
		return base, err
	}
	commit, err := s.resolveRemoteCommitInBox(ctx, w, id, dir, ref)
	if err != nil {
		return base, err
	}
	if err := s.run(ctx, w, id, api.ExecParams{Dir: dir, Argv: []string{"git", "checkout", "-q", "--no-track", "-B", templateBranchName, commit}}, io.Discard, stderr); err != nil {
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
	if err := s.run(ctx, w, box, api.ExecParams{Dir: dir, Argv: []string{"sh", "-ec", `git check-ref-format --branch "$1" >/dev/null 2>&1 || { echo "invalid branch name: $1" >&2; exit 2; }
git switch -q --no-track -C "$1"
echo "${2:-$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')}"`, "sh", branch, base}}, &out, stderr); err != nil {
		return "", fmt.Errorf("branch %s: %w", branch, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// installSecrets writes the environment's secrets into a box being set up and
// returns their digest.
func (s *Server) installSecrets(ctx context.Context, w *workerConn, box string, environment api.Environment, stdout io.Writer) (string, error) {
	files, digest, err := s.environmentSecretFiles(environment.ID)
	if err != nil || len(files) == 0 {
		return digest, err
	}
	step(stdout, "environment secrets (%d files)", len(files))
	return digest, s.writeSecrets(ctx, w, box, files)
}

// writeSecrets puts environment secrets under /workspace and keeps Git from
// ever committing them, so an agent's "git add -A" can't push them.
func (s *Server) writeSecrets(ctx context.Context, w *workerConn, box string, files []guestproto.File) error {
	var paths []string
	out := make([]guestproto.File, len(files))
	for i, f := range files {
		out[i] = guestproto.File{Path: workspace + "/" + f.Path, Mode: 0o600, Data: f.Data}
		paths = append(paths, f.Path)
	}
	if err := rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{Files: out}}, nil); err != nil {
		return err
	}
	return s.run(ctx, w, box, api.ExecParams{Dir: workspace, Argv: append([]string{"sh", "-c", excludeSecretsScript, "sh"}, paths...)}, io.Discard, io.Discard)
}

// excludeSecretsScript excludes each path, relative to /workspace, in every
// repository that holds it: the root one and any nested around it.
const excludeSecretsScript = `for p; do
  d=. rest=$p
  while :; do
    if [ -d "$d/.git" ]; then
      mkdir -p "$d/.git/info"
      grep -qxF "/$rest" "$d/.git/info/exclude" 2>/dev/null || echo "/$rest" >> "$d/.git/info/exclude" || exit
    fi
    case $rest in */*) d=$d/${rest%%/*} rest=${rest#*/} ;; *) break ;; esac
  done
done`

// checkoutBranch puts a box's /workspace on its own branch as checkoutDir does
// and records it. It returns the branch and base.
func (s *Server) checkoutBranch(ctx context.Context, w *workerConn, box, branch, base string, stderr io.Writer) (string, string, error) {
	base, err := s.checkoutDir(ctx, w, box, workspace, branch, base, stderr)
	if err != nil {
		return "", "", err
	}
	return branch, base, s.store.setBoxGit(box, branch, base)
}

// checkoutDir puts the checkout at dir on branch, continuing it if it is already
// on origin, else starting it from base: a branch, tag or commit (empty: the
// default branch). It returns the branch its changes are counted against, which is
// the default one for a base that is no branch.
func (s *Server) checkoutDir(ctx context.Context, w *workerConn, box, dir, branch, base string, stderr io.Writer) (string, error) {
	var out, said bytes.Buffer
	if err := s.run(ctx, w, box, api.ExecParams{Dir: dir, Argv: []string{"sh", "-ec", `default=$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')
base=${2:-$default}
from="origin/$base"
git rev-parse -q --verify "refs/remotes/$from" >/dev/null || { from=$base; base=$default; }
git rev-parse -q --verify "refs/remotes/origin/$1" >/dev/null && from="origin/$1"
git checkout -q --no-track -B "$1" "$from"
echo "$base"`, "sh", branch, base}}, &out, io.MultiWriter(stderr, &said)); err != nil {
		return "", fmt.Errorf("checkout: %w: %s", err, strings.TrimSpace(said.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// removeBox deletes a box on its worker and in the bucket, and forgets it. A box
// on a lost worker is removed from the bucket alone; the worker drops its copy if
// it ever comes back.
func (s *Server) removeBox(ctx context.Context, id string) error {
	ctx, release, err := s.holdBox(ctx, id, errRemoved, holdRemove, "being deleted", nil)
	if err != nil {
		return err
	}
	defer release()
	// Once begun, it ends: a caller that leaves midway would leave half a box.
	ctx = context.WithoutCancel(ctx)
	b, err := s.store.box(id)
	if err != nil {
		return err
	}
	store, _ := s.storeOf(b)
	if store != nil {
		defer s.removals.close(store.Prefix)()
	}
	if b.Kind == api.BoxVersion {
		holders, _ := s.store.versionWorkers(id)
		for _, wid := range holders {
			if w, err := s.worker(wid); err == nil && wid != b.Worker {
				if err := rpc.Call(ctx, w.sess, api.BoxRm, api.IDParams{ID: id}, nil); err != nil {
					return err
				}
				s.store.deleteVersionCopy(id, wid)
			}
		}
	}
	// A move that stopped partway may have left a copy on its destination.
	if store != nil {
		claims, err := s.store.claims(store.Prefix)
		if err != nil {
			return err
		}
		for _, c := range claims {
			if c.owner == b.Owner || c.worker == b.Worker {
				continue
			}
			if w, err := s.worker(c.worker); err == nil {
				if err := rpc.Call(ctx, w.sess, api.BoxRm, api.IDParams{ID: id}, nil); err != nil {
					return err
				}
			} else if lost, lerr := s.workerLost(c.worker); lerr != nil || !lost {
				return fmt.Errorf("%s was moving to a machine that is offline; remove it once that machine is back", id)
			}
		}
	}
	if w, err := s.worker(b.Worker); err == nil {
		if err := rpc.Call(ctx, w.sess, api.BoxRm, api.IDParams{ID: id}, nil); err != nil {
			return err
		}
	} else if lost, lerr := s.workerLost(b.Worker); lerr != nil || !lost {
		return fmt.Errorf("%s is on a machine that is offline; remove it once that machine is back", id)
	}
	if store != nil {
		if b.Kind == api.BoxWork {
			cfg, err := s.settings()
			if err != nil {
				return err
			}
			if err := s.store.recordDeleted(path.Base(store.Prefix), store.Owner, cfg.Duration("retention.backups")); err != nil {
				return err
			}
		}
		s.deletePrefix(ctx, store.Prefix)
		if strings.HasPrefix(store.Environment, boxNSPrefix) {
			s.forgetNamespace(ctx, store)
		}
	}
	s.mu.Lock()
	delete(s.threadStates, id)
	for k := range s.verifies {
		if strings.HasPrefix(k, id+"/") {
			delete(s.verifies, k)
		}
	}
	s.mu.Unlock()
	return s.store.deleteBox(id, "removed")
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
// retention.template_versions, keeping any a box was forked from. Forks share
// nothing with a version that removing it would break (their files are reflinks
// and hard links), but moves and handoffs later build on it.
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
		if i < keep || forks[v.Box] > 0 || len(inUse[v.Version]) > 0 {
			continue
		}
		if err := s.removeVersion(ctx, v); err != nil {
			log.Printf("prune %s v%d: %v", environment, v.Version, err)
			continue
		}
		log.Printf("pruned template %s v%d", environment, v.Version)
	}
}

// removeVersion removes a template version: each class's build, then its own
// box, then its record. A retry can skip boxes removed on the previous attempt.
func (s *Server) removeVersion(ctx context.Context, v api.Template) error {
	builds, err := s.store.templateBuilds(v.Environment, v.Version)
	if err != nil {
		return err
	}
	for _, b := range builds {
		if b.box != v.Box {
			if err := s.removeBox(ctx, b.box); err != nil && rpc.KindOf(err) != rpc.NotFound {
				return fmt.Errorf("%s: %w", b.box, err)
			}
		}
	}
	if err := s.removeBox(ctx, v.Box); err != nil && rpc.KindOf(err) != rpc.NotFound {
		return err
	}
	if err := s.store.deleteTemplate(v.Environment, v.Version); err != nil {
		return fmt.Errorf("delete template: %w", err)
	}
	return nil
}

// templateRm removes one of an environment's template versions. It refuses the
// newest, which new boxes start from, and without Force one a box was forked from.
func (s *Server) templateRm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.TemplateRmParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return nil, s.removeTemplateVersion(ctx, p)
}

func (s *Server) removeTemplateVersion(ctx context.Context, p api.TemplateRmParams) error {
	if p.Version <= 0 {
		return rpc.Errorf(rpc.Invalid, "version must be a positive number, like v2")
	}
	ref, err := s.resolveEnvironmentRef(p.Environment)
	if err != nil {
		return err
	}
	name := s.environmentSlug(ref)
	p.Environment = ref
	if !s.gate.enter() {
		return rpc.Errorf(rpc.Unavailable, "this machine is handing the lead to another: try again in a minute")
	}
	defer s.gate.leave()
	defer s.templateRemoval.lock(p.Environment)()

	versions, err := s.store.templates(p.Environment)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(versions, func(t api.Template) bool { return t.Version == p.Version })
	if i < 0 {
		return rpc.Errorf(rpc.NotFound, "%s has no template v%d", name, p.Version)
	}
	v := versions[i]
	if i == 0 {
		return rpc.Errorf(rpc.Conflict, "v%d is the newest template version, which new boxes start from; snapshot a newer one first", v.Version)
	}
	if !p.Force {
		forks := s.forksInFlight()
		if n := forks[v.Box]; n > 0 {
			return rpc.Errorf(rpc.Conflict, "v%d has %d forks in progress; moving or handing them off later builds on v%d: --force removes it anyway", v.Version, n, v.Version)
		}
		inUse, err := s.store.versionsInUse(p.Environment)
		if err != nil {
			return err
		}
		boxes := inUse[v.Version]
		if len(boxes) > 0 {
			noun := "boxes"
			if len(boxes) == 1 {
				noun = "box"
			}
			return rpc.Errorf(rpc.Conflict, "v%d is the base of %d %s (%s); moving or handing them off later builds on v%d: --force removes it anyway",
				v.Version, len(boxes), noun, strings.Join(boxes, ", "), v.Version)
		}
	}
	if err := s.removeVersion(ctx, v); err != nil {
		return fmt.Errorf("remove v%d: %w", v.Version, err)
	}
	log.Printf("removed template %s v%d", p.Environment, v.Version)
	return nil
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

// environmentRm removes an environment's template box and versions and forgets it. Boxes
// must be removed first: they hold work.
func (s *Server) environmentRm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.EnvironmentParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	environment, err := s.lookupEnvironment(p.Environment)
	if err != nil {
		return nil, err
	}
	defer s.templateRemoval.lock(environment.ID)()
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	var owned, work []string
	for _, b := range boxes {
		if b.Environment != environment.ID {
			continue
		}
		if b.Kind == api.BoxWork {
			work = append(work, b.ID)
		}
		owned = append(owned, b.ID)
	}
	if len(work) > 0 {
		return nil, rpc.Errorf(rpc.Conflict, "remove its boxes first: %s", strings.Join(work, ", "))
	}
	for _, id := range owned {
		if err := s.removeBox(ctx, id); err != nil {
			return nil, err
		}
	}
	if err := os.RemoveAll(s.mirrorDir(environment.ID)); err != nil {
		return nil, err
	}
	s.deletePrefix(ctx, s.environmentPrefix(environment.ID))
	return nil, s.store.deleteEnvironment(environment.ID)
}
