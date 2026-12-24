package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/setupprompt"
)

// repoConfig resolves the repository in the current directory and its config.
func repoConfig(ctx context.Context, sess *yamux.Session) (*config.Repo, *config.Config, error) {
	repo, err := config.FindRepo(".")
	if err != nil {
		return nil, nil, err
	}
	if repo == nil {
		return nil, nil, errors.New("not in a Git repository")
	}
	cfg, err := loadConfig(ctx, sess)
	if err != nil {
		return nil, nil, err
	}
	return repo, cfg, nil
}

func git(root string, args ...string) (string, error) {
	out, err := gitRaw(root, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// templateParams describes a build of the recipe at HEAD, which must be committed
// and pushed: the VM clones it from the remote.
func templateParams(repo *config.Repo, cfg *config.Config, needCommit bool) (api.TemplateParams, error) {
	if strings.HasPrefix(repo.ID, "local:") {
		return api.TemplateParams{}, errors.New("the repository needs an origin remote: template VMs clone it from there")
	}
	if err := cfg.Unsupported(); err != nil {
		return api.TemplateParams{}, err
	}
	p := api.TemplateParams{
		Environment:  repo.ID,
		Repos:        []api.EnvironmentRepo{{Repo: repo.ID, Path: api.RootPath}},
		CloneURL:     "https://" + repo.ID + ".git",
		VCPUs:        int(cfg.Int("size.cpu")),
		MemMiB:       int(cfg.Size("size.memory") >> 20),
		DiskBytes:    cfg.Size("disk.size"),
		Idle:         api.Idle{Timeout: cfg.Duration("idle_timeout"), CPUThreshold: cfg.Percent("idle.cpu_threshold")},
		Credentials:  cfg.List("credentials"),
		Allow:        cfg.List("network.allow"),
		Egress:       keys.EgressMode(cfg.String("network.egress")),
		Domains:      cfg.List("network.domains"),
		BuildTimeout: cfg.Duration("template.build_timeout"),
		QuietTimeout: cfg.Duration("template.quiet_timeout"),
	}
	if err := checkAllow(p.Allow); err != nil {
		return p, err
	}
	if !needCommit {
		return p, nil
	}
	// hutch.toml is read here, not in the VM, so the environment form may have just changed it.
	if dirty, err := git(repo.Root, "status", "--porcelain", "--", ".hutch", ":!.hutch/hutch.toml"); err != nil {
		return p, err
	} else if dirty != "" {
		return p, fmt.Errorf("commit and push .hutch/ first; a template is built from a commit:\n%s", dirty)
	}
	commit, err := git(repo.Root, "rev-parse", "HEAD")
	if err != nil {
		return p, err
	}
	if remote, _ := git(repo.Root, "branch", "-r", "--contains", commit); remote == "" {
		return p, fmt.Errorf("HEAD (%.12s) is not on the remote; push it first", commit)
	}
	p.Commits = map[string]string{api.RootPath: commit}
	p.Image = cfg.String("image")
	if p.Recipe, err = recipeAt(repo.Root, commit); err != nil {
		return p, err
	}
	return p, nil
}

// maxRecipe caps .hutch/, which goes to the machine as the image's build context.
const maxRecipe = 8 << 20

// recipeAt reads .hutch/ at a commit, file name → content.
func recipeAt(root, commit string) (map[string][]byte, error) {
	list, err := git(root, "ls-tree", "-r", "--name-only", commit, "--", ".hutch")
	if err != nil {
		return nil, err
	}
	files, total := map[string][]byte{}, 0
	for _, path := range strings.Split(list, "\n") {
		if path == "" {
			continue
		}
		out, err := exec.Command("git", "-C", root, "show", commit+":"+path).Output()
		if err != nil {
			return nil, fmt.Errorf("git show %s: %w", path, err)
		}
		if total += len(out); total > maxRecipe {
			return nil, fmt.Errorf(".hutch/ is over %d MB; it's the image's build context, so keep large files out of it", maxRecipe>>20)
		}
		files[strings.TrimPrefix(path, ".hutch/")] = out
	}
	return files, nil
}

func initCommand() *cobra.Command {
	var profile string
	cmd := &cobra.Command{
		Use:     "init",
		Short:   "Set up this repository: a template box and a prompt for your agent",
		GroupID: "environments",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			repo, cfg, err := repoConfig(ctx, sess)
			if err != nil {
				return err
			}
			p, err := templateParams(repo, cfg, false)
			if err != nil {
				return err
			}
			var environment api.Environment
			if err := rpc.Call(ctx, sess, api.EnvironmentInit, api.EnvironmentParams{Repos: p.Repos, Profile: profile}, &environment); err != nil {
				return err
			}
			printGitHubNote(environment)
			var b api.Box
			boxErr := callOperation(ctx, sess, api.TemplateBox, p, &b, os.Stdout, os.Stderr)

			dir := filepath.Join(repo.Root, ".hutch")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			if converted, err := convertSetup(dir); err != nil {
				return err
			} else if converted {
				fmt.Println("\nWrote .hutch/Dockerfile from .hutch/setup.sh, which templates no longer run directly.\n" +
					"  Steps that need the repository (its dependencies, a build) fail in the image:\n" +
					"  move them to .hutch/on-create.sh, which runs as dev in /workspace after checkout.\n" +
					"  Steps that enable systemd services: put the service's command in .hutch/services.")
			}
			if err := writeSetupPrompt(dir, environment.Slug); err != nil {
				return err
			}
			fmt.Printf("\nEnvironment %s (boxes named %s-…)\n", repo.ID, environment.Slug)
			if boxErr != nil {
				fmt.Fprintf(os.Stderr, "warning: the template box isn't ready: %v\n", boxErr)
			} else {
				fmt.Printf("Template box %s is running.\n", environment.Slug+"-template")
			}
			fmt.Printf("\nNext:\n  1. Give .hutch/SETUP_PROMPT.md to Claude Code or Codex in this repository.\n" +
				"  2. Review, commit, and push what it writes in .hutch/.\n  3. hutch template build\n")
			return nil
		}),
	}
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile the environment's boxes take (default: its GitHub account's, else the default profile; unchanged for an environment already set up)")
	return cmd
}

// printGitHubNote says which GitHub account an environment just added was linked to.
func printGitHubNote(p api.Environment) {
	if p.GitHubNote != "" {
		fmt.Println(p.Slug, p.GitHubNote)
	}
}

// writeSetupPrompt writes the setup prompt into a checkout's .hutch/.
func writeSetupPrompt(dir, slug string) error {
	prompt, err := setupprompt.Render(slug, false)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SETUP_PROMPT.md"), []byte(prompt), 0o644)
}

// convertedDockerfile runs an environment's old setup.sh as an image build step.
const convertedDockerfile = `FROM ` + api.DefaultImageRef + `
# Converted from setup.sh by hutch init. It runs without the repository: install
# the environment's own dependencies in on-create.sh.
COPY setup.sh /tmp/hutch-setup.sh
RUN cd /tmp && DEBIAN_FRONTEND=noninteractive bash -eo pipefail /tmp/hutch-setup.sh && rm /tmp/hutch-setup.sh
`

// convertSetup writes a Dockerfile that runs setup.sh when a recipe has setup.sh
// and no Dockerfile.
func convertSetup(dir string) (bool, error) {
	if _, err := os.Stat(filepath.Join(dir, "setup.sh")); err != nil {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(dir, "Dockerfile")); err == nil {
		return false, nil
	}
	return true, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(convertedDockerfile), 0o644)
}

// findEnvironment is the one ref names: its ID, its slug, or the repository at
// /workspace of only one.
func findEnvironment(ps []api.Environment, ref string) (api.Environment, error) {
	if i := slices.IndexFunc(ps, func(p api.Environment) bool { return p.ID == ref }); i >= 0 {
		return ps[i], nil
	}
	if i := slices.IndexFunc(ps, func(p api.Environment) bool { return p.Slug == ref }); i >= 0 {
		return ps[i], nil
	}
	var found []api.Environment
	for _, p := range ps {
		if strings.EqualFold(p.RootRepo(), ref) {
			found = append(found, p)
		}
	}
	switch len(found) {
	case 0:
		return api.Environment{}, fmt.Errorf("no environment %s on the machine (run hutch init)", ref)
	case 1:
		return found[0], nil
	}
	slugs := make([]string, len(found))
	for i, p := range found {
		slugs[i] = p.Slug
	}
	return api.Environment{}, fmt.Errorf("%s is the repository of more than one environment (%s): name one with --env", ref, strings.Join(slugs, ", "))
}

// environmentFor is the environment ref names, or this repository's without one.
func environmentFor(ctx context.Context, sess *yamux.Session, ref string) (api.Environment, error) {
	if ref == "" {
		repo, err := config.FindRepo(".")
		if err != nil {
			return api.Environment{}, err
		}
		if repo == nil {
			return api.Environment{}, errors.New("which environment? pass --env <environment>")
		}
		ref = repo.ID
	}
	var ps []api.Environment
	if err := rpc.Call(ctx, sess, api.EnvironmentList, struct{}{}, &ps); err != nil {
		return api.Environment{}, err
	}
	return findEnvironment(ps, ref)
}

// profileSource says where an environment's credential profile comes from.
func profileSource(p api.Environment) string {
	switch p.ProfileFrom {
	case api.ProfileFromGitHub:
		return "from its GitHub account"
	case api.ProfileFromDefault:
		return "the default"
	case api.ProfileFromEnvironment:
	}
	return "its own"
}

// environmentProfileCommand shows, sets or clears the credential profile a
// environment's boxes take.
func environmentProfileCommand() *cobra.Command {
	var ref string
	var unset bool
	cmd := &cobra.Command{
		Use:   "profile [<profile>]",
		Short: "Show or set the credential profile an environment's boxes take (default: this repository)",
		Long: "Show or set the credential profile an environment's boxes take (default: this repository).\n\n" +
			"New boxes and template builds use the change; existing boxes keep the profile they\n" +
			"have (hutch profile moves one). --unset makes the environment follow its GitHub account's\n" +
			"profile, else the default one, whichever that is.",
		Args: cobra.MaximumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if unset && len(args) > 0 {
				return errors.New("pass a profile or --unset, not both")
			}
			if len(args) == 1 && strings.TrimSpace(args[0]) == "" {
				return errors.New("the profile is empty; --unset clears the environment's own")
			}
			p, err := environmentFor(ctx, sess, ref)
			if err != nil {
				return err
			}
			if unset || len(args) == 1 {
				params := api.EnvironmentParams{Environment: p.ID}
				if !unset {
					params.Profile = args[0]
				}
				if err := rpc.Call(ctx, sess, api.EnvironmentProfile, params, &p); err != nil {
					return err
				}
			}
			fmt.Printf("%s takes the profile %s (%s)\n", p.Slug, p.BoxProfile, profileSource(p))
			return nil
		}),
	}
	cmd.Flags().StringVar(&ref, "env", "", "environment ID or slug (default: this repository)")
	cmd.Flags().BoolVar(&unset, "unset", false, "follow its GitHub account's profile, else the default one")
	return cmd
}

func environmentCommands() *cobra.Command {
	environment := &cobra.Command{Use: "env", Short: "Manage environments on the machine", GroupID: "environments"}
	var yes bool
	rm := &cobra.Command{
		Use:   "rm [<environment>]",
		Short: "Remove an environment's templates and secrets from the machine (default: this repository)",
		Args:  cobra.MaximumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			id := ""
			if len(args) == 1 {
				id = args[0]
			} else if repo, err := config.FindRepo("."); err != nil {
				return err
			} else if repo != nil {
				id = repo.ID
			}
			if id == "" {
				return errors.New("which environment? hutch env rm <environment>")
			}
			if !yes && !(term.IsTerminal(int(os.Stdin.Fd())) && confirm("Remove "+id+" and all its template versions from the machine?")) {
				return errors.New("not removed (pass --yes to skip the question)")
			}
			if err := rpc.Call(ctx, sess, api.EnvironmentRm, api.EnvironmentParams{Environment: id}, nil); err != nil {
				return err
			}
			fmt.Println(id, "removed")
			return nil
		}),
	}
	rm.Flags().BoolVar(&yes, "yes", false, "don't ask")
	environment.AddCommand(environmentListCommand(), environmentCreateCommand(), rm, environmentRepoCommands(), environmentRecipeCommands(),
		environmentApplyCommand(), environmentIsolatedCommand(), environmentProfileCommand(), environmentGitHubCommand())
	return environment
}

func templateCommands() *cobra.Command {
	tmpl := &cobra.Command{Use: "template", Short: "Build and manage this environment's template", GroupID: "environments"}

	var buildFlags, snapFlags formFlags
	var commit bool
	// With --env, the server builds from the environment's own repositories and
	// recipe, so no checkout is needed.
	var buildEnv, snapEnv, shellEnv, versionsEnv, rmEnv string
	remote := func(ctx context.Context, sess *yamux.Session, ref, route string, flags formFlags, out any) (api.Environment, error) {
		if commit || flags.idle != "" {
			return api.Environment{}, errors.New("--commit and --idle change a checkout: leave out --env and run this in one")
		}
		e, err := environmentFor(ctx, sess, ref)
		if err != nil {
			return e, err
		}
		req, err := templateRequest(flags)
		if err != nil {
			return e, err
		}
		return e, v1Operation(ctx, sess, environmentPath(e.ID, route), req, out, os.Stdout)
	}
	prepareTemplate := func(ctx context.Context, sess *yamux.Session, flags formFlags) (api.TemplateParams, error) {
		repo, cfg, err := repoConfig(ctx, sess)
		if err != nil {
			return api.TemplateParams{}, err
		}
		if cfg, err = confirmSettings(ctx, sess, repo, cfg, flags, false); err != nil {
			return api.TemplateParams{}, err
		}
		if err := readyRecipe(ctx, sess, repo, commit); err != nil {
			return api.TemplateParams{}, err
		}
		p, err := templateParams(repo, cfg, true)
		if err != nil {
			return api.TemplateParams{}, err
		}
		return p, syncSecrets(ctx, sess, repo)
	}
	build := &cobra.Command{
		Use:   "build",
		Short: "Run the committed recipe in a fresh VM and verify it",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			if buildEnv != "" {
				e, err := remote(ctx, sess, buildEnv, "template-build", buildFlags, nil)
				if err == nil {
					fmt.Printf("\nLook around: hutch template shell --env %[1]s\nFreeze it:   hutch template snapshot --env %[1]s\n", e.Slug)
				}
				return err
			}
			p, err := prepareTemplate(ctx, sess, buildFlags)
			if err != nil {
				return err
			}
			var b api.Box
			if err := callOperation(ctx, sess, api.TemplateBuild, p, &b, os.Stdout, os.Stderr); err != nil {
				return err
			}
			fmt.Printf("\nLook around: hutch template shell\nFreeze it:   hutch template snapshot\n")
			return nil
		}),
	}

	snapshot := &cobra.Command{
		Use:   "snapshot",
		Short: "Freeze the recipe at HEAD as a new template version (builds it if needed)",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			if snapEnv != "" {
				var done struct {
					Template api.Template `json:"template"`
				}
				e, err := remote(ctx, sess, snapEnv, "template-snapshot", snapFlags, &done)
				if err == nil {
					fmt.Printf("New boxes in this environment start from v%d: hutch new --env %s \"<prompt>\"\n", done.Template.Version, e.Slug)
				}
				return err
			}
			p, err := prepareTemplate(ctx, sess, snapFlags)
			if err != nil {
				return err
			}
			var t api.Template
			if err := callOperation(ctx, sess, api.TemplateSnapshot, p, &t, os.Stdout, os.Stderr); err != nil {
				return err
			}
			fmt.Printf("New boxes in this environment start from v%d: hutch new \"<prompt>\"\n", t.Version)
			return nil
		}),
	}

	shell := &cobra.Command{
		Use:   "shell",
		Short: "Open a shell on the template box",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			if shellEnv != "" {
				e, err := environmentFor(ctx, sess, shellEnv)
				if err != nil {
					return err
				}
				var done struct {
					Box api.Box `json:"box"`
				}
				if err := v1Operation(ctx, sess, environmentPath(e.ID, "template-box"), struct{}{}, &done, os.Stderr); err != nil {
					return err
				}
				return openShell(ctx, sess, done.Box.ID)
			}
			repo, cfg, err := repoConfig(ctx, sess)
			if err != nil {
				return err
			}
			p, err := templateParams(repo, cfg, false)
			if err != nil {
				return err
			}
			var b api.Box
			if err := callOperation(ctx, sess, api.TemplateBox, p, &b, os.Stderr, os.Stderr); err != nil {
				return err
			}
			return openShell(ctx, sess, b.ID)
		}),
	}

	var versionsJSON bool
	versions := &cobra.Command{
		Use:     "versions",
		Aliases: []string{"ls", "list"},
		Short:   "List template versions",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			ref, err := templateEnvironment(ctx, sess, versionsEnv)
			if err != nil {
				return err
			}
			var ts []api.Template
			if err := rpc.Call(ctx, sess, api.TemplateList, api.EnvironmentParams{Environment: ref}, &ts); err != nil {
				return err
			}
			if versionsJSON {
				if ts == nil {
					ts = []api.Template{}
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(ts) // newest first: the one new boxes start from
			}
			if len(ts) == 0 {
				fmt.Println("no template versions yet: hutch template snapshot")
				return nil
			}
			return writeTable("VERSION\tRECIPE\tFROM\tSIZE\tCREATED", func(tw io.Writer) {
				for i, t := range ts {
					mark := ""
					if i == 0 {
						mark = "  (new boxes)"
					}
					fmt.Fprintf(tw, "v%d\t%.12s\t%s\t%d vCPU, %s\t%s%s\n", t.Version, t.RootCommit(), shortImage(t.Image), t.VCPUs, mib(t.MemMiB), ago(t.Created), mark)
				}
			})
		}),
	}

	versions.Flags().BoolVar(&versionsJSON, "json", false, "print as JSON, newest (the one new boxes start from) first")

	var rmForce bool
	rm := &cobra.Command{
		Use:   "rm <version>",
		Short: "Remove a template version to free disk space",
		Long: `Remove an old template version (v2 or 2): its box for each class and its record, as pruning does.
It refuses the newest version, which new boxes start from, and a version boxes were
forked from, since moving or handing those boxes off later builds on it; --force
removes that anyway.`,
		Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			n, err := strconv.Atoi(strings.TrimPrefix(strings.ToLower(args[0]), "v"))
			if err != nil || n <= 0 {
				return fmt.Errorf("%q is not a template version: use v2 or 2", args[0])
			}
			ref, err := templateEnvironment(ctx, sess, rmEnv)
			if err != nil {
				return err
			}
			p := api.TemplateRmParams{Environment: ref, Version: n, Force: rmForce}
			if err := rpc.Call(ctx, sess, api.TemplateRm, p, nil); err != nil {
				return err
			}
			fmt.Printf("removed v%d\n", n)
			return nil
		}),
	}
	rm.Flags().BoolVar(&rmForce, "force", false, "remove it even if boxes were forked from it")

	for c, ref := range map[*cobra.Command]*string{build: &buildEnv, snapshot: &snapEnv, shell: &shellEnv, versions: &versionsEnv, rm: &rmEnv} {
		c.Flags().StringVar(ref, "env", "", "environment ID or slug, to work without a checkout (default: this repository)")
	}
	buildFlags.register(build.Flags())
	snapFlags.register(snapshot.Flags())
	for _, c := range []*cobra.Command{build, snapshot} {
		c.Flags().BoolVar(&commit, "commit", false, "commit .hutch/ changes, merge the template box's work, and push without asking")
	}
	tmpl.AddCommand(build, snapshot, shell, versions, rm)
	return tmpl
}

// templateEnvironment is the environment a template command is about: the one
// --env names, else this repository, for the server to find.
func templateEnvironment(ctx context.Context, sess *yamux.Session, ref string) (string, error) {
	if ref != "" {
		e, err := environmentFor(ctx, sess, ref)
		return e.ID, err
	}
	repo, err := config.FindRepo(".")
	if err != nil {
		return "", err
	}
	if repo == nil {
		return "", errors.New("which environment? run this in its Git repository or pass --env <environment>")
	}
	return repo.ID, nil
}

// templateRequest is what --cpu, --memory and --disk ask of a build the server makes.
func templateRequest(flags formFlags) (map[string]any, error) {
	req := map[string]any{"vcpus": flags.cpu}
	for flag, set := range map[string]struct {
		value, key string
		unit       int64
	}{
		"--memory": {flags.memory, "mem_mib", 1 << 20},
		"--disk":   {flags.disk, "disk_gb", 1 << 30},
	} {
		if set.value == "" {
			continue
		}
		n, err := config.ParseSize(set.value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", flag, err)
		}
		req[set.key] = n / set.unit
	}
	return req, nil
}

// templatePrompt tells an agent on the template box what its changes are for.
const templatePrompt = `You are in this environment's template box. Hutch builds every box of the environment from the recipe in .hutch/: an image from .hutch/Dockerfile (its build context is .hutch/), services from .hutch/services, then on-create.sh and verify.sh as dev in /workspace; on-create.sh also runs in each new box. Make this change in the recipe, try the commands here, and commit it with git (a detached HEAD is fine; don't push). When the user builds the template, Hutch commits any recipe changes you left uncommitted, brings your commits into their checkout, merges them into their branch after they review them, and builds that commit in a fresh VM. Anything changed outside the recipe is thrown away at that build.

`

// templateThread starts a thread on the environment's template box, starting the box if needed.
func templateThread(ctx context.Context, sess *yamux.Session, cfg *config.Config, agent agentFlags, args []string) error {
	repo, err := config.FindRepo(".")
	if err != nil {
		return err
	}
	if repo == nil {
		return errors.New("not in a Git repository")
	}
	p, err := templateParams(repo, cfg, false)
	if err != nil {
		return err
	}
	var b api.Box
	if err := callOperation(ctx, sess, api.TemplateBox, p, &b, os.Stderr, os.Stderr); err != nil {
		return err
	}
	if len(args) > 0 && agent.cmd == "" {
		args = []string{templatePrompt + args[0]}
	}
	t, err := startThread(ctx, sess, cfg, b.ID, agent, args)
	if err != nil {
		return err
	}
	fmt.Printf("%s/%d %s started on the template box\n  hutch attach %s/%d\n", t.Box, t.N, t.Agent, t.Box, t.N)
	return nil
}

// templateBranch is the local branch a template box's work arrives on.
const templateBranch = "hutch/template"

// templateWorkCommitScript stages any recipe changes under .hutch in the template
// box and commits them if the index differs from HEAD. Guarding git add avoids
// a pathspec error when .hutch is neither on disk nor tracked in the index,
// while still staging deletions when tracked recipe files were removed.
const templateWorkCommitScript = `set -e
if [ -e .hutch ] || [ -L .hutch ] || [ -n "$(git ls-files -- .hutch)" ]; then
  git add -A -- .hutch
fi
if ! git diff --cached --quiet; then
  if git config user.email >/dev/null; then git commit -q -m "$3"
  else git -c "user.name=$1" -c "user.email=$2" commit -q -m "$3"; fi
fi
git rev-parse HEAD`

// templateWork brings the environment's template box's recipe work into the
// repository at root, without touching the checkout: recipe changes left
// uncommitted in the box are committed there, and its HEAD lands on the local
// branch hutch/template. It returns the commits that branch has and HEAD
// doesn't, one line each; none without a template box.
func templateWork(ctx context.Context, sess *yamux.Session, environment, root string) ([]string, error) {
	boxes, err := listBoxes(ctx, sess)
	if err != nil {
		return nil, err
	}
	// Boxes carry the environment's ID.
	var ps []api.Environment
	if err := rpc.Call(ctx, sess, api.EnvironmentList, struct{}{}, &ps); err != nil {
		return nil, err
	}
	if e, err := findEnvironment(ps, environment); err == nil {
		environment = e.ID
	}
	// Not a box hutchd builds a version in (<slug>-v<n>-refresh, <slug>-v<n>-<class>-build).
	i := slices.IndexFunc(boxes, func(b api.Box) bool {
		return b.Kind == api.BoxTemplate && b.Environment == environment && strings.HasSuffix(b.ID, "-template")
	})
	// A failed one never ran or died before a snapshot: there's nothing to read,
	// and the build replaces it.
	if i < 0 || boxes[i].State == api.BoxFailed {
		return nil, nil
	}
	box := boxes[i].ID
	var out, stderr bytes.Buffer
	code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: box, Dir: "/workspace",
		Argv: []string{"sh", "-c", templateWorkCommitScript, "sh", gitGlobal("user.name"), gitGlobal("user.email"), templateCommit}}, &out, &stderr)
	if err == nil && code != 0 {
		err = errors.New(strings.TrimSpace(stderr.String()))
	}
	if err != nil {
		return nil, fmt.Errorf("commit the template box's recipe changes: %w", err)
	}
	head := strings.TrimSpace(out.String())
	if err := fetchBox(ctx, sess, box, root, "HEAD", head); err != nil {
		return nil, err
	}
	if _, err := git(root, "branch", "-f", templateBranch, head); err != nil {
		return nil, err
	}
	log, err := git(root, "log", "--format=%h %s", "HEAD.."+templateBranch)
	if err != nil || log == "" {
		return nil, err
	}
	return strings.Split(log, "\n"), nil
}

// mergeTemplate merges hutch/template into the checkout at root. A merge that
// fails is undone, leaving the checkout as it was.
func mergeTemplate(root string) error {
	if _, err := git(root, "merge", "-q", "--no-edit", templateBranch); err != nil {
		git(root, "merge", "--abort")
		return fmt.Errorf("%w\nNothing was merged and the template box is kept. Merge its work yourself (git merge %s), then build again", err, templateBranch)
	}
	return nil
}

// recipe is what stands between this checkout and a build of its HEAD: .hutch/
// changes here, the template box's work this checkout lacks, and commits not on
// the remote.
type recipe struct {
	root, branch string
	changed      []string
	commits      []string
	unpushed     bool
}

// readRecipe reads the checkout and brings the template box's work onto
// hutch/template, changing nothing else.
func readRecipe(ctx context.Context, sess *yamux.Session, environment, root string) (recipe, error) {
	r := recipe{root: root}
	branch, err := git(root, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil || branch == "" {
		return r, fmt.Errorf("%s is on a detached HEAD; check out a branch to build from", root)
	}
	r.branch = branch
	if r.commits, err = templateWork(ctx, sess, environment, root); err != nil {
		return r, err
	}
	changed, err := git(root, append([]string{"status", "--porcelain", "--"}, recipePaths...)...)
	if err != nil {
		return r, err
	}
	if changed != "" {
		r.changed = strings.Split(changed, "\n")
	}
	ahead, err := git(root, "rev-list", "--count", "@{upstream}..HEAD")
	r.unpushed = err != nil || ahead != "0"
	return r, nil
}

func (r recipe) ready() bool { return len(r.changed) == 0 && len(r.commits) == 0 && !r.unpushed }

// review says what prepare will do, ending with the question.
func (r recipe) review() string {
	var lines, steps []string
	if len(r.changed) > 0 {
		lines = append(lines, ".hutch/ has changes here:")
		for _, l := range r.changed {
			lines = append(lines, "  "+strings.TrimSpace(l))
		}
		steps = append(steps, fmt.Sprintf("commit them on %s as %q", r.branch, templateCommit))
	}
	if len(r.commits) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, "The template box has work you don't:")
		for _, c := range r.commits {
			lines = append(lines, "  "+c)
		}
		steps = append(steps, "merge it into "+r.branch)
	}
	if len(lines) == 0 {
		lines = append(lines, r.branch+" has commits not on origin.")
	}
	steps = append(steps, "push", "build that commit?")
	steps[0] = strings.ToUpper(steps[0][:1]) + steps[0][1:]
	return strings.Join(lines, "\n") + "\n\n" + strings.Join(steps, ", then ")
}

// prepare commits .hutch/ changes, merges the template box's work, and pushes. A
// merge that conflicts is undone and stops it, so the template box keeps its work.
func (r recipe) prepare() error {
	if len(r.changed) > 0 {
		if _, err := git(r.root, append([]string{"add", "--"}, recipePaths...)...); err != nil {
			return err
		}
		if _, err := git(r.root, append([]string{"commit", "-q", "-m", templateCommit, "--"}, recipePaths...)...); err != nil {
			return err
		}
	}
	if len(r.commits) > 0 {
		if err := mergeTemplate(r.root); err != nil {
			return err
		}
	}
	if _, err := git(r.root, "push", "-q", "-u", "origin", "HEAD"); err != nil {
		return fmt.Errorf("push %s: %w", r.branch, err)
	}
	return nil
}

// readyRecipe gets the checkout ready to build, after you review it; yes skips
// the question, and without a terminal it refuses.
func readyRecipe(ctx context.Context, sess *yamux.Session, repo *config.Repo, yes bool) error {
	r, err := readRecipe(ctx, sess, repo.ID, repo.Root)
	if err != nil || r.ready() {
		return err
	}
	fmt.Println(r.review())
	if !yes {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New("not built: --commit does this without asking")
		}
		if !confirm("Go ahead?") {
			return errors.New("not built")
		}
	}
	return r.prepare()
}

// recipePaths is what a build commits: .hutch/, but hutch.toml may stay
// uncommitted (it's read here, not in the VM).
var recipePaths = []string{".hutch", ":!.hutch/hutch.toml"}

const templateCommit = "Update the Hutch template"

// syncSecrets uploads the files .hutch/uploads.txt lists when they differ from the
// environment's stored copy. A file missing here is fine if the server has it: rebuilds
// don't need the machine that uploaded it.
func syncSecrets(ctx context.Context, sess *yamux.Session, repo *config.Repo) error {
	var stored api.Secrets
	if err := rpc.Call(ctx, sess, api.SecretsGet, api.EnvironmentParams{Environment: repo.ID}, &stored); err != nil {
		return err
	}
	list, err := os.ReadFile(filepath.Join(repo.Root, ".hutch", "uploads.txt"))
	if errors.Is(err, os.ErrNotExist) {
		if stored.Digest == "" || len(stored.Files) == 0 {
			return nil
		}
		// No list means no secrets: don't put old ones into this build.
		fmt.Println("No .hutch/uploads.txt; removing the stored environment secrets.")
		return rpc.Call(ctx, sess, api.SecretsPut, api.Secrets{Environment: repo.ID}, nil)
	}
	if err != nil {
		return err
	}
	var files []guestproto.File
	var missing []string
	for _, line := range strings.Split(string(list), "\n") {
		p := strings.TrimSpace(line)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(p))
		if filepath.IsAbs(p) || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("uploads.txt: %q must be a path inside the repository", p)
		}
		data, err := os.ReadFile(filepath.Join(repo.Root, clean))
		if errors.Is(err, os.ErrNotExist) {
			missing = append(missing, clean)
			continue
		}
		if err != nil {
			return err
		}
		files = append(files, guestproto.File{Path: clean, Data: data})
	}
	if len(missing) > 0 {
		if stored.Digest == "" {
			return fmt.Errorf("uploads.txt lists files that aren't here: %s", strings.Join(missing, ", "))
		}
		fmt.Fprintf(os.Stderr, "Not here: %s; using the machine's copy of the environment secrets.\n", strings.Join(missing, ", "))
		return nil
	}
	if api.SecretsDigest(files) == stored.Digest {
		return nil
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Path
	}
	fmt.Printf("Uploading environment secrets: %s\n", strings.Join(names, ", "))
	return rpc.Call(ctx, sess, api.SecretsPut, api.Secrets{Environment: repo.ID, Files: files}, nil)
}

// checkAllow checks network.allow entries are host:port.
func checkAllow(allow []string) error {
	for _, a := range allow {
		host, port, err := net.SplitHostPort(a)
		if n, perr := strconv.Atoi(port); err != nil || host == "" || perr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("network.allow %q: want host:port", a)
		}
	}
	return nil
}

func sizesCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "sizes",
		Short:   "Box size options and how many more fit on each machine",
		GroupID: "environments",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			cfg, err := loadConfig(ctx, sess)
			if err != nil {
				return err
			}
			current := api.BoxSize{CPU: int(cfg.Int("size.cpu")), MemMiB: int(cfg.Size("size.memory") >> 20)}
			var opts []api.SizeFit
			if err := rpc.Call(ctx, sess, api.SizesList, current, &opts); err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(opts)
			}
			return writeTable("SIZE\tFITS PER WORKER\t", func(tw io.Writer) {
				for _, o := range opts {
					var fits []string
					for name, n := range o.Fits {
						if n > 0 && slices.Contains(o.Caps, name) {
							fits = append(fits, fmt.Sprintf("%s: %d at full use, more as they use less", name, n))
						} else {
							fits = append(fits, fmt.Sprintf("%s: %d", name, n))
						}
					}
					mark := ""
					if o.Current {
						mark = "(this environment)"
					}
					fmt.Fprintf(tw, "%d vCPU, %s\t%s\t%s\n", o.CPU, o.Memory, strings.Join(fits, ", "), mark)
				}
			})
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable output")
	return cmd
}

// shortImage abbreviates the digests in "ref@sha256:…, ref@sha256:…".
func shortImage(image string) string {
	if image == "" {
		return "-"
	}
	parts := strings.Split(image, ", ")
	for i, p := range parts {
		if ref, digest, ok := strings.Cut(p, "@sha256:"); ok && len(digest) > 12 {
			parts[i] = ref + "@" + digest[:12]
		}
	}
	return strings.Join(parts, ", ")
}
