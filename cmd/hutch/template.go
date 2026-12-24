package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func git(root string, args ...string) (string, error) {
	out, err := gitRaw(root, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// templateDone is what an operation on an environment's template ends with.
type templateDone struct {
	Environment api.Environment `json:"environment"`
	Box         api.Box         `json:"box"`
	Template    api.Template    `json:"template"`
	Thread      *api.Thread     `json:"thread"`
	ThreadError string          `json:"thread_error"`
}

func initCommand() *cobra.Command {
	var profile, github string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Make an environment of this repository, with an agent to write its recipe",
		Long: "Make an environment of this repository and boot its template box, where your\n" +
			"default agent writes and tries out a recipe. Nothing is written to the checkout,\n" +
			"and nothing is saved until you import the recipe.",
		GroupID: "environments",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			repo, err := config.FindRepo(".")
			if err != nil {
				return err
			}
			if repo == nil {
				return errors.New("not in a Git repository; hutch env create makes an environment without one")
			}
			if strings.HasPrefix(repo.ID, "local:") {
				return errors.New("the repository needs an origin remote: boxes clone it from there")
			}
			var done templateDone
			e, err := environmentFor(ctx, sess, repo.ID)
			switch {
			case err == nil:
				change := map[string]string{}
				if profile != "" {
					change["profile"] = profile
				}
				if github != "" {
					change["github"] = github
				}
				if len(change) > 0 {
					if err := v1Do(ctx, sess, http.MethodPatch, environmentPath(e.ID), change, nil); err != nil {
						return err
					}
				}
				err = v1Operation(ctx, sess, environmentPath(e.ID, "template-box"), struct{}{}, &done, os.Stdout)
			case rpc.KindOf(err) == rpc.NotFound:
				req := map[string]any{"repos": []api.EnvironmentRepo{{Repo: repo.ID, Path: api.RootPath}}, "mode": "template_box", "profile": profile, "github": github}
				err = v1Operation(ctx, sess, "/v1/environments", req, &done, os.Stdout)
				e = done.Environment
			}
			if err != nil {
				return err
			}
			printGitHubNote(e)
			fmt.Printf("\nEnvironment %s, with its template box %s running.\n", e.Slug, done.Box.ID)
			if done.ThreadError != "" {
				fmt.Fprintln(os.Stderr, "warning: no agent started to write the recipe:", done.ThreadError)
			}
			if done.Thread != nil {
				fmt.Printf("\n%s is writing the recipe there. Next:\n  hutch attach %s/%d\n  hutch env recipe import %[4]s --template-box\n  hutch template snapshot\n",
					done.Thread.Agent, done.Thread.Box, done.Thread.N, e.Slug)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&github, "github", "", "GitHub account the environment's boxes use (default: the main one)")
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile the environment's boxes take (default: the default profile)")
	return cmd
}

// printGitHubNote says which GitHub account an environment just added uses.
func printGitHubNote(p api.Environment) {
	if p.GitHubNote != "" {
		fmt.Println(p.Slug, p.GitHubNote)
	}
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
	var detail struct {
		Environment api.Environment `json:"environment"`
	}
	err := v1Do(ctx, sess, http.MethodGet, environmentPath(ref), nil, &detail)
	return detail.Environment, err
}

// profileSource says where an environment's credential profile comes from.
func profileSource(p api.Environment) string {
	switch p.ProfileFrom {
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
			"have (hutch profile moves one). --unset makes the environment follow the default\n" +
			"profile, whichever that is.",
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
	cmd.Flags().BoolVar(&unset, "unset", false, "follow the default one")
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
	environment.AddCommand(environmentListCommand(), environmentCreateCommand(), rm, environmentRepoCommands(), environmentRecipeCommands(), environmentSecretsCommands(),
		environmentApplyCommand(), environmentIsolatedCommand(), environmentProfileCommand(), environmentGitHubCommand())
	return environment
}

// buildFlags are what one build has instead of the recipe's or environment's own.
type buildFlags struct {
	env, ref, memory, disk string
	cpu                    int
}

func (f *buildFlags) register(c *cobra.Command) {
	c.Flags().StringVar(&f.env, "env", "", "environment ID or slug (default: this repository)")
	c.Flags().StringVar(&f.ref, "ref", "", "branch, tag or commit of the repository at /workspace to build (default: the environment's)")
	c.Flags().IntVar(&f.cpu, "cpu", 0, "vCPUs of the template and its boxes, instead of hutch.toml's")
	c.Flags().StringVar(&f.memory, "memory", "", "memory of the template and its boxes, like 8G, instead of hutch.toml's")
	c.Flags().StringVar(&f.disk, "disk", "", "disk of the template and its boxes, like 50G, instead of hutch.toml's")
}

// run has the server build the environment's recipe with its pushed code.
func (f *buildFlags) run(ctx context.Context, sess *yamux.Session, route string, out *templateDone) (api.Environment, error) {
	e, err := environmentFor(ctx, sess, f.env)
	if err != nil {
		return e, err
	}
	req := map[string]any{"vcpus": f.cpu, "ref": f.ref}
	for flag, set := range map[string]struct {
		value, key string
		unit       int64
	}{
		"--memory": {f.memory, "mem_mib", 1 << 20},
		"--disk":   {f.disk, "disk_gb", 1 << 30},
	} {
		if set.value == "" {
			continue
		}
		n, err := config.ParseSize(set.value)
		if err != nil {
			return e, fmt.Errorf("%s: %w", flag, err)
		}
		req[set.key] = n / set.unit
	}
	if note := notBuilt(e, f.ref); note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
	return e, v1Operation(ctx, sess, environmentPath(e.ID, route), req, out, os.Stdout)
}

// notBuilt says what this checkout has that a build of e at ref won't, "" for nothing.
func notBuilt(e api.Environment, ref string) string {
	repo, err := config.FindRepo(".")
	if err != nil || repo == nil || !strings.EqualFold(repo.ID, e.RootRepo()) {
		return ""
	}
	for _, r := range e.Repos {
		if r.Path == api.RootPath {
			ref = cmp.Or(ref, r.Ref)
		}
	}
	if ref == "" {
		def, _ := git(repo.Root, "symbolic-ref", "--short", "-q", "refs/remotes/origin/HEAD")
		ref = strings.TrimPrefix(def, "origin/")
	}
	var missing []string
	if branch, _ := git(repo.Root, "symbolic-ref", "--short", "-q", "HEAD"); branch != "" && ref != "" && branch != ref {
		missing = append(missing, "your branch "+branch+" (--ref "+branch+" builds it)")
	}
	if n, _ := git(repo.Root, "rev-list", "--count", "HEAD", "--not", "--remotes=origin"); n != "" && n != "0" {
		missing = append(missing, "commits you haven't pushed: "+n)
	}
	if dirty, _ := git(repo.Root, "status", "--porcelain"); dirty != "" {
		missing = append(missing, "uncommitted changes")
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("Building %s as it is on the remote, without %s.", cmp.Or(ref, "the default branch"), strings.Join(missing, ", or "))
}

func templateCommands() *cobra.Command {
	tmpl := &cobra.Command{Use: "template", Short: "Build and manage an environment's template", GroupID: "environments"}

	var buildWith, snapWith buildFlags
	build := &cobra.Command{
		Use:   "build",
		Short: "Run the environment's recipe in a fresh VM and verify it",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			e, err := buildWith.run(ctx, sess, "template-build", &templateDone{})
			if err == nil {
				fmt.Printf("\nLook around: hutch template shell --env %[1]s\nFreeze it:   hutch template snapshot --env %[1]s\n", e.Slug)
			}
			return err
		}),
	}
	buildWith.register(build)

	snapshot := &cobra.Command{
		Use:   "snapshot",
		Short: "Freeze the environment as a new template version (builds it if needed)",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var done templateDone
			e, err := snapWith.run(ctx, sess, "template-snapshot", &done)
			if err == nil {
				fmt.Printf("New boxes in this environment start from v%d: hutch new --env %s \"<prompt>\"\n", done.Template.Version, e.Slug)
			}
			return err
		}),
	}
	snapWith.register(snapshot)

	var shellEnv, versionsEnv, rmEnv string
	shell := &cobra.Command{
		Use:   "shell",
		Short: "Open a shell on the template box",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			b, err := templateBox(ctx, sess, shellEnv)
			if err != nil {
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
			return writeTable("VERSION\tRECIPE\tCOMMIT\tFROM\tSIZE\tCREATED", func(tw io.Writer) {
				for i, t := range ts {
					mark := ""
					if i == 0 {
						mark = "  (new boxes)"
					}
					recipe := "-"
					if t.RecipeRevision > 0 {
						recipe = fmt.Sprintf("r%d", t.RecipeRevision)
					}
					fmt.Fprintf(tw, "v%d\t%s\t%.12s\t%s\t%d vCPU, %s\t%s%s\n", t.Version, recipe, cmp.Or(t.RootCommit(), "-"), shortImage(t.Image), t.VCPUs, mib(t.MemMiB), ago(t.Created), mark)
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

	for c, ref := range map[*cobra.Command]*string{shell: &shellEnv, versions: &versionsEnv, rm: &rmEnv} {
		c.Flags().StringVar(ref, "env", "", "environment ID or slug (default: this repository)")
	}
	tmpl.AddCommand(build, snapshot, shell, versions, rm)
	return tmpl
}

// templateBox is the template box of the environment ref names, booted if needed.
func templateBox(ctx context.Context, sess *yamux.Session, ref string) (api.Box, error) {
	e, err := environmentFor(ctx, sess, ref)
	if err != nil {
		return api.Box{}, err
	}
	var done templateDone
	err = v1Operation(ctx, sess, environmentPath(e.ID, "template-box"), struct{}{}, &done, os.Stderr)
	return done.Box, err
}

// templatePrompt tells an agent on the template box what its changes are for.
const templatePrompt = `You are in this environment's template box. Hutch builds every box of the environment from its recipe, which is in ` + guestproto.RecipeDir + `/ here: an image from Dockerfile (its build context is that folder), services from services, then on-create.sh and verify.sh as dev in /workspace; on-create.sh also runs in each new box. Make this change in the recipe there and try the commands here. The user reviews the files and saves them to the environment; anything changed elsewhere in this box is thrown away at the next build.

`

// templateThread starts a thread on this repository's template box.
func templateThread(ctx context.Context, sess *yamux.Session, cfg *config.Config, agent agentFlags, args []string) error {
	b, err := templateBox(ctx, sess, "")
	if err != nil {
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
