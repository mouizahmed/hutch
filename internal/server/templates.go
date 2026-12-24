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
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The root repository lives at /workspace in every box, others under it; the
// recipe is .hutch/ in the root one, or kept by Hutch (recipe_file.go).
const workspace = "/workspace"

// Give an environment hook the same default time budget as a template build.
const onCreateTimeout = time.Hour

var errNoTemplate = errors.New("this environment has no template yet: hutch template snapshot, or hutch new --image base for a bare box without the checkout")

func (s *Server) environmentInit(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.EnvironmentParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.initEnvironment(ctx, p)
}

// addEnvironment makes an environment with its credential profile and GitHub
// account; unnamed, it is linked to the account that can push to its
// repository.
func (s *Server) addEnvironment(ctx context.Context, p api.EnvironmentParams) (api.Environment, error) {
	add, err := s.newEnvironment(p)
	if err != nil {
		return api.Environment{}, err
	}
	if err := s.accountSees(ctx, add.Repos, p.GitHub); err != nil {
		return api.Environment{}, err
	}
	account, note := "", ""
	if strings.TrimSpace(p.GitHub) == "" && !p.Isolated {
		if account, note, err = s.accountForRepo(ctx, add.Repos); err != nil {
			return api.Environment{}, err
		}
	}
	environment, err := s.store.addEnvironment(add)
	if err != nil {
		return environment, err
	}
	if account != "" {
		if _, err := s.linkEnvironment(environment.ID, account); err != nil {
			return environment, err
		}
	}
	if _, err = s.setUpEnvironment(ctx, environment.ID, p.GitHub, p.Profile); err != nil {
		return environment, err
	}
	// What it's made with is its first config.
	if err := s.store.resetConfigVersion(environment.ID); err != nil {
		return environment, err
	}
	environment, err = s.environment(environment.ID)
	environment.GitHubNote = note
	return environment, err
}

// setUpEnvironment sets the GitHub account and credential profile named.
func (s *Server) setUpEnvironment(ctx context.Context, id, github, profile string) (api.Environment, error) {
	if strings.TrimSpace(github) != "" {
		if _, err := s.setEnvironmentGitHub(ctx, id, github); err != nil {
			return api.Environment{}, err
		}
	}
	if strings.TrimSpace(profile) != "" {
		if _, err := s.setEnvironmentProfile(id, profile); err != nil {
			return api.Environment{}, err
		}
	}
	return s.environment(id)
}

// environment is an environment with the credential profile its boxes take.
func (s *Server) environment(id string) (api.Environment, error) {
	p, err := s.store.environment(id)
	if err == nil {
		p.BoxProfile, p.ProfileFrom, err = s.environmentBoxProfile(p.ID)
	}
	return p, err
}

func (s *Server) environmentConfirm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ConfirmParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	id, err := s.resolveEnvironmentRef(p.Environment)
	if err != nil {
		return nil, err
	}
	return nil, s.store.setConfirmed(id, p.Settings)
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

// step prints a heading for one build step.
func step(out io.Writer, format string, args ...any) {
	fmt.Fprintf(out, "\n==> "+format+"\n", args...)
}

// run runs argv in a box, streaming its output, and fails on a non-zero exit.
func (s *Server) run(ctx context.Context, w *workerConn, box string, e api.ExecParams, stdout, stderr io.Writer) error {
	e.ID = box
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, e, stdout, stderr)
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
// Where Hutch keeps the recipe, that one is used, whatever the caller read from a
// checkout; params that name their source, a version's stored ones among them,
// keep what they carry.
func (s *Server) templateParams(params json.RawMessage) (environment api.Environment, p api.TemplateParams, err error) {
	if err := rpc.Decode(params, &p); err != nil {
		return environment, p, err
	}
	if environment, err = s.lookupEnvironment(p.Environment); err != nil {
		return environment, p, err
	}
	p.Environment = environment.ID
	if environment.RecipeSource == api.RecipeHutch && p.RecipeSource == "" {
		p.RecipeSource = api.RecipeHutch
		p.Recipe, p.RecipeDigest, err = s.store.allRecipeFiles(environment.ID)
	}
	return environment, p, err
}

// writeRecipe puts the recipe files Hutch keeps into a box being built. The
// Dockerfile only builds the image.
func (s *Server) writeRecipe(ctx context.Context, w *workerConn, box string, p api.TemplateParams) error {
	if p.RecipeSource != api.RecipeHutch {
		return nil
	}
	var files []guestproto.File
	for _, name := range recipeFiles {
		if data, ok := p.Recipe[name]; ok && name != "Dockerfile" {
			files = append(files, guestproto.File{Path: recipeDir + "/" + name, Mode: 0o644, Data: data})
		}
	}
	if len(files) == 0 {
		return nil
	}
	return rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{User: "root", Files: files}}, nil)
}

// buildBox runs the recipe at p's commits in a fresh VM, the environment's template box
// (or a diagnostic box when diagnostic is true), replacing any template box there
// was. A failed build leaves the box to inspect.
func (s *Server) buildBox(ctx context.Context, environment api.Environment, p api.TemplateParams, id string, stdout, stderr io.Writer, diagnostic bool) (api.Box, error) {
	ctx, cancel := context.WithTimeout(ctx, p.BuildTimeout)
	defer cancel()
	if err := s.isolate(environment, &p); err != nil {
		return api.Box{}, err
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
	if _, old := p.Recipe["setup.sh"]; old && p.Recipe["Dockerfile"] == nil {
		return api.Box{}, errors.New(".hutch/setup.sh is replaced by .hutch/Dockerfile: hutch init converts it")
	}
	b, w, err := s.bootTemplateBuild(ctx, environment, p, id, stdout, stderr, diagnostic)
	// However far the build gets, an isolated box is left locked down.
	lock := func() error { return s.lockDown(context.WithoutCancel(ctx), environment, b, p) }
	if err != nil {
		return b, errors.Join(err, lock())
	}
	fail := func(err error) (api.Box, error) {
		err = errors.Join(err, lock())
		if diagnostic {
			return b, err
		}
		return b, fmt.Errorf("%w\n  the template box is left running: hutch template shell", err)
	}

	if p.Commits, err = s.resolveCommits(ctx, w, id, environment.Repos, p.Refs, p.Commits, false, stdout, stderr); err != nil {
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

	agents, err := s.agentSetKey()
	if err != nil {
		return fail(err)
	}
	if err := s.installAgents(ctx, w, id, stdout, stderr); err != nil {
		return fail(err)
	}
	// Hutch's own setup is done: the environment's secrets and code come after.
	if err := lock(); err != nil {
		return fail(err)
	}
	secrets, err := s.installSecrets(ctx, w, id, environment, stdout)
	if err != nil {
		return fail(err)
	}
	if _, ok := p.Recipe["services"]; ok {
		step(stdout, "services")
		if err := s.run(ctx, w, id, api.ExecParams{User: "root", Dir: workspace, Argv: []string{"sh", "-c",
			"install -m644 " + recipeScript(p.RecipeSource, "services") + " " + guestproto.ServicesPath + " && kill -HUP 1"}}, stdout, stderr); err != nil {
			return fail(err)
		}
	}
	if _, ok := p.Recipe["on-create.sh"]; ok {
		step(stdout, "on-create.sh (as dev)")
		if err := s.run(ctx, w, id, api.ExecParams{Dir: workspace, Argv: []string{"bash", "-eo", "pipefail", recipeScript(p.RecipeSource, "on-create.sh")}}, stdout, stderr); err != nil {
			return fail(err)
		}
	}

	_, verify := p.Recipe["verify.sh"]
	if verify {
		step(stdout, "verify.sh (as dev)")
		if err := s.run(ctx, w, id, api.ExecParams{Dir: workspace, Argv: []string{"bash", "-eo", "pipefail", recipeScript(p.RecipeSource, "verify.sh")}}, stdout, stderr); err != nil {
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
	if err := s.store.putMeta(id, boxMeta{environment: environment.ID, kind: kind, commits: p.Commits, recipeDigest: p.RecipeDigest, recipeSource: cmp.Or(p.RecipeSource, api.RecipeRepo), configVersion: environment.ConfigVersion, verified: true, secrets: secrets, isolated: environment.Isolated}); err != nil {
		return b, err
	}
	if err := s.store.setAgents(id, agents); err != nil {
		return b, err
	}
	if verify {
		fmt.Fprintf(stdout, "\nBuilt and verified %s in %s.\n", commitsLabel(p.Commits), id)
	} else {
		fmt.Fprintf(stdout, "\nBuilt %s in %s. There is no %s, so nothing checked that the environment builds or runs here.\n", commitsLabel(p.Commits), id, recipeScript(p.RecipeSource, "verify.sh"))
	}
	return b, nil
}

// stopLeftovers kills dev's processes outside the sessions of init's services.
const stopLeftovers = `keep=" $(sed 's/},{/}\n{/g' ` + guestproto.InitStatusPath + ` 2>/dev/null | grep '"uid":1000' | sed 's/.*"pid":\([0-9]*\).*/\1/' | tr '\n' ' ') "
for p in $(pgrep -u dev); do s=$(ps -o sid= -p $p | tr -d ' '); case "$keep" in *" $s "*) ;; *) kill -KILL $p 2>/dev/null;; esac; done; true`

// bootTemplateBuild cold boots the environment's template box from its image (built
// first when the recipe changed) with its repositories cloned under /workspace
// and any recipe Hutch keeps in recipeDir.
func (s *Server) bootTemplateBuild(ctx context.Context, environment api.Environment, p api.TemplateParams, id string, stdout, stderr io.Writer, diagnostic bool) (api.Box, *workerConn, error) {
	// A build takes the credential profile the environment's boxes do.
	var err error
	if p.Credentials, err = s.grantsFor(ctx, p.Credentials, p.Profile, "", environment.ID); err != nil {
		return api.Box{}, nil, err
	}
	n := need{memMiB: p.MemMiB, vcpus: p.VCPUs}
	if err := s.checkFits(n, p.Worker); err != nil {
		return api.Box{}, nil, err
	}
	w, release, err := s.placeWait(ctx, n, p.Worker, id, stderr)
	if err != nil {
		return api.Box{}, nil, err
	}
	defer release()
	imageID := ""
	if diagnostic {
		imageID = id
	}
	img, from, err := s.buildImage(ctx, w, environment, p, stdout, imageID)
	if err != nil {
		return api.Box{}, nil, err
	}
	step(stdout, "boot %s (%d vCPU, %d MiB)", id, p.VCPUs, p.MemMiB)
	// An isolated box is open while Hutch installs its tools and clones, until
	// lockDown; the recorded policy is the locked one all along.
	egress, domains := p.Egress, p.Domains
	if environment.Isolated {
		egress, domains = keys.EgressOpen, nil
	}
	b, err := s.callForBox(ctx, w, api.BoxBoot, api.BootParams{ID: id, Image: img, VCPUs: p.VCPUs, MemMiB: p.MemMiB, DiskBytes: p.DiskBytes, Idle: p.Idle, Allow: p.Allow, Egress: egress, Domains: domains})
	if err != nil {
		return b, w, s.bootFailed(w, api.BootParams{ID: id, Image: img, VCPUs: p.VCPUs, MemMiB: p.MemMiB}, err)
	}
	// A diagnostic build is never the environment's template box, even while it builds.
	meta := boxMeta{environment: environment.ID, kind: api.BoxTemplate, configVersion: environment.ConfigVersion, isolated: environment.Isolated}
	if diagnostic {
		meta.kind = ""
	}
	if err := s.store.putMeta(id, meta); err != nil {
		return b, nil, err
	}
	if err := s.store.setImage(id, from); err != nil {
		return b, nil, err
	}
	if err := s.recordIsolation(environment, id, p.Egress, p.Domains); err != nil {
		return b, nil, err
	}
	if err := s.ensureTools(ctx, w, id, stdout, stderr); err != nil {
		return b, w, err
	}
	if err := s.applyUserLayer(ctx, w, id, p.Credentials); err != nil {
		return b, w, err
	}
	for _, r := range cloneOrder(environment.Repos) {
		if err := s.cloneRepo(ctx, w, id, r, p.CloneURL, p.RootCommit(), stdout, stderr); err != nil {
			return b, w, err
		}
	}
	// Without a clone to make it, /workspace may not be there.
	if len(environment.Repos) == 0 {
		if err := s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", "mkdir -p " + workspace + " && chown dev:dev " + workspace}}, stdout, stderr); err != nil {
			return b, w, err
		}
	}
	return b, w, s.writeRecipe(ctx, w, id, p)
}

// recordIsolation records the network policy an isolated environment's box has.
func (s *Server) recordIsolation(environment api.Environment, box string, egress keys.EgressMode, domains []string) error {
	if !environment.Isolated {
		return nil
	}
	return s.store.setBoxNetwork(box, egress, domains, api.InboundProxy)
}

// lockDown gives an isolated environment's freshly booted box b the network
// policy p asks for, on the running VM: anything less is an error.
func (s *Server) lockDown(ctx context.Context, environment api.Environment, b api.Box, p api.TemplateParams) error {
	if !environment.Isolated || b.State != api.BoxRunning {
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
		return fmt.Errorf("clone: %w", err)
	}
	return nil
}

// nonImageRecipeFiles are .hutch/ files that run inside the VM or configure
// Hutch rather than affecting the Dockerfile image build.
var nonImageRecipeFiles = map[string]bool{
	"on-create.sh":    true,
	"verify.sh":       true,
	"services":        true,
	"uploads.txt":     true,
	"hutch.toml":      true,
	"SETUP_PROMPT.md": true,
	"fingerprint.sh":  true,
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
	agents, err := s.agentSetKey()
	if err != nil {
		return nil, err
	}
	reuse := m.verified && m.agents == agents && m.secrets == digest && m.recipeDigest == p.RecipeDigest &&
		(m.recipeSource == "" || m.recipeSource == environment.RecipeSource) && b.State == api.BoxRunning &&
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
			want, err = s.resolveCommits(ctx, w, id, environment.Repos, p.Refs, p.Commits, true, stdout, stderr)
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
	return s.publishVersion(ctx, w, environment, id, p, 0, stdout)
}

var errSuperseded = errors.New("a newer template version was published meanwhile")

// publishVersion snapshots box id, a build of the environment at p's commits with its
// services up, as the environment's next template version. With after set, it
// publishes only while v<after> is still the newest version (errSuperseded).
func (s *Server) publishVersion(ctx context.Context, w *workerConn, environment api.Environment, id string, p api.TemplateParams, after int, stdout io.Writer) (api.Template, error) {
	step(stdout, "wait for services")
	if err := s.waitQuiet(ctx, w, id, p.QuietTimeout); err != nil {
		return api.Template{}, err
	}
	s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", "sync; echo 3 > /proc/sys/vm/drop_caches"}}, io.Discard, io.Discard)

	step(stdout, "snapshot")
	if _, err := s.callForBox(ctx, w, api.BoxSleep, api.IDParams{ID: id}); err != nil {
		return api.Template{}, err
	}
	t, err := s.numberVersion(ctx, w, environment, id, p, after)
	if err != nil {
		return t, err
	}
	fmt.Fprintf(stdout, "\nTemplate v%d = recipe @ %s\n", t.Version, commitsLabel(t.Commits))
	s.pruneVersions(ctx, environment.ID)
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
// version from before this was recorded counts, once): its forks lack some. An
// isolated one keeps its agents until it's rebuilt: installing others in a fork
// would take the network, with the environment's services running in it.
func (s *Server) agentsOutdated(v api.Template) bool {
	if m, err := s.store.meta(v.Box); err != nil || m.isolated {
		return false
	}
	key, err := s.agentSetKey()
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
	agents, err := s.agentSetKey()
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
	w, release, source, err := s.placeVersionWorker(ctx, v, "", id, io.Discard, true)
	if err != nil {
		return api.Template{}, err
	}
	defer release()
	if _, err := s.callForBox(ctx, w, api.BoxFork, api.ForkParams{Source: source, ID: id, Idle: p.Idle, Allow: p.Allow, Egress: p.Egress, Domains: p.Domains, FreshGuest: true}); err != nil {
		return api.Template{}, err
	}
	var t api.Template
	err = s.finish(ctx, id, api.BoxFork, func() error {
		m := from
		m.kind, m.version, m.verified = api.BoxTemplate, v.Version, true
		if err := s.store.putMeta(id, m); err != nil {
			return err
		}
		if err := s.store.setImage(id, v.Image); err != nil {
			return err
		}
		if err := s.store.setBoxCredentials(id, logins); err != nil {
			return err
		}
		// A version built with other agents gets the current ones first.
		if agents != v.Agents {
			if err := s.installAgents(ctx, w, id, io.Discard, io.Discard); err != nil {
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
	})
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
	if err := s.isolate(environment, &p); err != nil {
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
		b, w, err := s.bootTemplateBuild(ctx, environment, p, id, stdout, stderr, false)
		lock := func() error { return s.lockDown(context.WithoutCancel(ctx), environment, b, p) }
		if err != nil {
			return b, errors.Join(err, lock())
		}
		b.Branch, b.Base, err = s.templateBranches(ctx, w, id, environment.Repos, p, stderr)
		if err != nil {
			// Left behind, the box would answer the next try without its ref.
			return b, errors.Join(err, s.removeBox(context.WithoutCancel(ctx), id))
		}
		// As a build does, so the setup agent can start in it.
		if err := errors.Join(s.installAgents(ctx, w, id, stdout, stderr), lock()); err != nil {
			return b, err
		}
		// And so what's tried in it has the files a build would.
		_, err = s.installSecrets(ctx, w, id, environment, stdout)
		return b, err
	}
	if p.Credentials, err = s.grantsFor(ctx, p.Credentials, p.Profile, "", environment.ID); err != nil {
		return nil, err
	}
	if err := s.forkLogins(v.Box, p.Credentials); err != nil {
		return nil, err
	}
	w, release, source, err := s.versionWorker(ctx, v, p.Worker, id, stderr)
	if err != nil {
		return nil, err
	}
	defer release()
	b, err := s.callForBox(ctx, w, api.BoxFork, api.ForkParams{Source: source, ID: id, Idle: p.Idle, Allow: p.Allow, Egress: p.Egress, Domains: p.Domains, FreshGuest: true})
	if err != nil {
		return nil, err
	}
	if b.StaleGuest || s.agentsOutdated(v) {
		b.StaleGuest = false
		s.refreshTemplate(ctx, environment.ID, v.Version)
	}
	from.kind, from.version, from.isolated = api.BoxTemplate, v.Version, environment.Isolated
	if err := s.store.putMeta(id, from); err != nil {
		return nil, err
	}
	unpin()
	if err := s.recordIsolation(environment, id, p.Egress, p.Domains); err != nil {
		return nil, err
	}
	if err := s.dropOtherLogins(ctx, w, id, p.Credentials); err != nil {
		return nil, err
	}
	if err := s.applyUserLayer(ctx, w, id, p.Credentials); err != nil {
		return nil, err
	}
	repos, _ := checkoutRepos(environment, v.Commits)
	b.Branch, b.Base, err = s.templateBranches(ctx, w, id, repos, p, stderr)
	return b, err
}

// templateBranchName is the branch a new template box's checkouts are on.
const templateBranchName = "hutch/template"

// templateBranches puts each repository of a new template box on
// templateBranchName, started from its ref in p. It returns the root one's branch
// and base.
func (s *Server) templateBranches(ctx context.Context, w *workerConn, id string, repos []api.EnvironmentRepo, p api.TemplateParams, stderr io.Writer) (branch, base string, err error) {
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

// forkEnvironment creates a box from the environment's newest template version and checks
// out its branch in every repository. A failing on-create.sh is reported, not fatal: the box is usable.
func (s *Server) forkEnvironment(ctx context.Context, p api.ForkParams, liveSource api.Box, stdout, stderr io.Writer) (api.Box, error) {
	v, unpin, err := s.selectTemplate(p.Environment)
	if err != nil {
		return api.Box{}, err
	}
	defer unpin()
	environment, err := s.store.environment(p.Environment)
	if err != nil {
		return api.Box{}, err
	}
	if environment.Isolated {
		if err := s.checkCleanDisk(v.Box, fmt.Sprintf("template v%d of %s", v.Version, environment.Slug)); err != nil {
			return api.Box{}, err
		}
	}
	if err := s.isolateFork(environment, v.Version, &p); err != nil {
		return api.Box{}, err
	}
	if err := s.forkLogins(v.Box, p.Credentials); err != nil {
		return api.Box{}, err
	}
	repos, skipped := checkoutRepos(environment, v.Commits)
	if len(repos) == 0 || repos[0].Path != api.RootPath {
		if liveSource.ID != "" {
			return api.Box{}, rpc.Errorf(rpc.Invalid, "%s has no Git repository at %q to copy work from: fork %s's disk instead (--from %s)", environment.Slug, api.RootPath, liveSource.ID, liveSource.ID)
		}
		if p.Branch != "" || p.Base != "" {
			return api.Box{}, rpc.Errorf(rpc.Invalid, "%s has no Git repository at %q to check out a branch in", environment.Slug, api.RootPath)
		}
	}
	for _, r := range skipped {
		fmt.Fprintf(stderr, "warning: %s was added after template v%d, so the box doesn't have it: rebuild the template\n", r.Repo, v.Version)
	}
	var work *os.File
	if liveSource.ID != "" {
		step(stdout, "read Git work from %s", liveSource.ID)
		work, err = s.captureBoxWork(ctx, liveSource, v.RootCommit())
		if err != nil {
			return api.Box{}, err
		}
		defer os.Remove(work.Name())
		defer work.Close()
	}
	w, release, source, err := s.versionWorker(ctx, v, p.Worker, p.ID, stderr)
	if err != nil {
		return api.Box{}, err
	}
	defer release()
	s.hostEnvironment(ctx, w, p.Environment)
	uid := "b-" + randomHex(8)
	p.FromBox, p.Source, p.Store, p.FreshGuest = "", source, s.boxStore(p.Environment, uid, ""), true
	b, err := s.callForBox(ctx, w, api.BoxFork, p)
	if err != nil {
		return b, err
	}
	if b.StaleGuest || s.agentsOutdated(v) {
		b.StaleGuest = false
		s.refreshTemplate(ctx, p.Environment, v.Version)
	}
	// Until it's on its branch, a box is no use.
	if err := s.finish(ctx, b.ID, api.BoxFork, func() error {
		return s.finishFork(ctx, w, environment, &b, p, v, repos, uid, work, liveSource.Base, stdout, stderr)
	}); err != nil {
		return api.Box{}, err
	}
	unpin()
	meta, err := s.store.meta(b.ID)
	if err != nil {
		return api.Box{}, err
	}
	hookCtx, cancel := context.WithTimeout(ctx, onCreateTimeout)
	defer cancel()
	hook := api.ExecParams{Dir: workspace, Setup: true, Argv: []string{"bash", "-c", `if [[ -f "$1" ]]; then
	printf '\n==> on-create.sh\n'
	exec bash -eo pipefail "$1"
fi`, "bash", recipeScript(cmp.Or(meta.recipeSource, environment.RecipeSource), "on-create.sh")}}
	if err := s.run(hookCtx, w, b.ID, hook, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "warning: on-create.sh failed (%v); the box is created anyway\n", err)
	}
	return b, nil
}

func (s *Server) finishFork(ctx context.Context, w *workerConn, environment api.Environment, b *api.Box, p api.ForkParams, v api.Template, repos []api.EnvironmentRepo, uid string, work *os.File, liveBase string, stdout, stderr io.Writer) error {
	m, err := s.store.meta(v.Box)
	if err != nil {
		return err
	}
	m.environment, m.kind, m.version, m.uid, m.isolated = environment.ID, api.BoxWork, v.Version, uid, environment.Isolated
	if err := s.store.putMeta(b.ID, m); err != nil {
		return err
	}
	if err := s.recordIsolation(environment, b.ID, p.Egress, p.Domains); err != nil {
		return err
	}
	if err := s.linkPath(ctx, w, b.ID, p.Path, stderr); err != nil {
		return err
	}
	if err := s.dropOtherLogins(ctx, w, b.ID, p.Credentials); err != nil {
		return err
	}
	if err := s.applyUserLayer(ctx, w, b.ID, p.Credentials); err != nil {
		return err
	}
	for _, r := range repos {
		var err error
		switch {
		case r.Path != api.RootPath:
			_, err = s.checkoutDir(ctx, w, b.ID, repoDir(r.Path), "hutch/"+b.ID, r.Ref, stderr)
		case work != nil:
			b.Branch, b.Base, err = s.applyBoxWork(ctx, w, b.ID, liveBase, work)
		case p.Branch != "":
			step(stdout, "your changes")
			b.Branch, b.Base, err = s.takeOverBranch(ctx, w, b.ID, p, stderr)
		default:
			b.Branch, b.Base, err = s.checkoutBranch(ctx, w, b.ID, "hutch/"+b.ID, cmp.Or(p.Base, r.Ref), stderr)
		}
		if err != nil {
			if r.Path != api.RootPath {
				err = fmt.Errorf("%s: %w", r.Path, err)
			}
			return err
		}
	}
	return nil
}

// forkEnvironmentBox forks a box in an environment. The fork is an environment box too: it
// has the source's environment, base and template version, is stored in the bucket
// under its own uid, and starts its own branch (p.Branch, else hutch/<id>) from
// where the source's work stands, uncommitted changes included.
func (s *Server) forkEnvironmentBox(ctx context.Context, w *workerConn, src api.Box, p api.ForkParams, stderr io.Writer) (api.Box, error) {
	branch := p.Branch
	if branch == "" {
		branch = "hutch/" + p.ID
	}
	if strings.HasPrefix(branch, "-") {
		return api.Box{}, rpc.Errorf(rpc.Invalid, "invalid branch name %q", branch)
	}
	m, err := s.store.meta(src.ID)
	if err != nil {
		return api.Box{}, err
	}
	environment, err := s.store.environment(src.Environment)
	if err != nil && rpc.KindOf(err) != rpc.NotFound {
		return api.Box{}, err
	}
	if err := s.isolateFork(environment, m.version, &p); err != nil {
		return api.Box{}, err
	}
	s.hostEnvironment(ctx, w, src.Environment)
	uid := "b-" + randomHex(8)
	p.Branch, p.Store = "", s.boxStore(src.Environment, uid, "")
	b, err := s.callForBox(ctx, w, api.BoxFork, p)
	if err != nil {
		return b, err
	}
	path := p.Path
	if path == "" {
		path = src.Path
	}
	err = s.finish(ctx, b.ID, api.BoxFork, func() error {
		m.uid, m.isolated = uid, environment.Isolated
		if err := s.store.putMeta(b.ID, m); err != nil {
			return err
		}
		if err := s.recordIsolation(environment, b.ID, p.Egress, p.Domains); err != nil {
			return err
		}
		if err := s.linkPath(ctx, w, b.ID, path, stderr); err != nil {
			return err
		}
		if err := s.dropOtherLogins(ctx, w, b.ID, p.Credentials); err != nil {
			return err
		}
		if err := s.applyUserLayer(ctx, w, b.ID, p.Credentials); err != nil {
			return err
		}
		repos, _ := checkoutRepos(environment, m.commits)
		for _, r := range repos {
			base := ""
			if r.Path == api.RootPath {
				base = src.Base
			}
			base, err := s.branchFork(ctx, w, b.ID, repoDir(r.Path), branch, base, stderr)
			if err != nil {
				return err
			}
			if r.Path == api.RootPath {
				if err := s.store.setBoxGit(b.ID, branch, base); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return api.Box{}, err
	}
	return s.store.box(b.ID)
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

// fetchOrigin starts the checkout scripts. Its $1, which it takes off, is set for
// an isolated box, which may have no network: the origin refs its template was
// built with have to do.
const fetchOrigin = `if [ -n "$1" ]; then git fetch -q origin 2>/dev/null || :; else git fetch -q origin; fi
shift
`

// offlineArg is $1 of fetchOrigin for box.
func (s *Server) offlineArg(box string) string {
	if s.isolatedBox(box) {
		return "1"
	}
	return ""
}

// checkoutDir puts the checkout at dir on branch, continuing it if it is already
// on origin, else starting it from base: a branch, tag or commit (empty: the
// default branch). It returns the branch its changes are counted against, which is
// the default one for a base that is no branch.
func (s *Server) checkoutDir(ctx context.Context, w *workerConn, box, dir, branch, base string, stderr io.Writer) (string, error) {
	var out bytes.Buffer
	if err := s.run(ctx, w, box, api.ExecParams{Dir: dir, Argv: []string{"sh", "-ec", fetchOrigin + `default=$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')
base=${2:-$default}
from="origin/$base"
git rev-parse -q --verify "refs/remotes/$from" >/dev/null || { from=$base; base=$default; }
git rev-parse -q --verify "refs/remotes/origin/$1" >/dev/null && from="origin/$1"
git checkout -q --no-track -B "$1" "$from"
echo "$base"`, "sh", s.offlineArg(box), branch, base}}, &out, stderr); err != nil {
		return "", fmt.Errorf("checkout: %w", err)
	}
	return strings.TrimSpace(out.String()), nil
}

// removeBox deletes a box on its worker and in the bucket, and forgets it. A box
// on a lost worker is removed from the bucket alone; the worker drops its copy if
// it ever comes back.
func (s *Server) removeBox(ctx context.Context, id string) error {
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
	s.deletePrefix(ctx, s.environmentPrefix(environment.ID))
	return nil, s.store.deleteEnvironment(environment.ID)
}
