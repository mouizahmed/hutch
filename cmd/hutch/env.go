package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const repoSyntax = `A repository is written <url>[:<path>][@<ref>]. The URL is any remote one:
github.com/owner/repo, https://github.com/owner/repo.git or git@host:owner/repo.
:<path> is its directory under /workspace, with . for /workspace itself, and
@<ref> a branch, tag or commit instead of the default branch. For example,
github.com/owner/repo:api@release/v2 checks that branch out at /workspace/api.`

var (
	repoScheme = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://(?:[^/@]*@)?[^/]*/`)
	repoSCP    = regexp.MustCompile(`^[^/@:]+@[^/:]+:`)
)

// parseRepo reads <url>[:<path>][@<ref>]. The colons and the @ of the URL itself
// are before the repository's owner, so they are set aside first.
func parseRepo(spec string) (api.EnvironmentRepo, error) {
	var r api.EnvironmentRepo
	prefix := repoScheme.FindString(spec)
	if prefix == "" {
		prefix = repoSCP.FindString(spec)
	}
	if prefix == "" {
		if i := strings.Index(spec, "/"); i >= 0 {
			prefix = spec[:i+1]
		}
	}
	rest := spec[len(prefix):]
	if i := strings.LastIndex(rest, "@"); i >= 0 {
		rest, r.Ref = rest[:i], rest[i+1:]
		if r.Ref == "" {
			return r, fmt.Errorf("repository %q: no ref after its @ sign", spec)
		}
	}
	rest, dir, hasPath := strings.Cut(rest, ":")
	if hasPath && dir == "" {
		return r, fmt.Errorf("repository %q: no path after its colon", spec)
	}
	r.Repo, r.Path = prefix+rest, dir
	return r, nil
}

// parseRepos reads each --repo. Of several, one without a path goes where adding
// them one at a time would put it: the first at /workspace, the others in a
// directory named after the repository.
func parseRepos(specs []string) ([]api.EnvironmentRepo, error) {
	repos := make([]api.EnvironmentRepo, len(specs))
	rootTaken := false
	for i, spec := range specs {
		r, err := parseRepo(spec)
		if err != nil {
			return nil, err
		}
		repos[i], rootTaken = r, rootTaken || r.Path == api.RootPath
	}
	if len(repos) < 2 {
		return repos, nil
	}
	for i := range repos {
		switch {
		case repos[i].Path != "":
		case i == 0 && !rootTaken:
			repos[i].Path = api.RootPath
		default:
			name := strings.TrimRight(repos[i].Repo, "/")
			name = name[strings.LastIndexAny(name, "/:")+1:]
			repos[i].Path = strings.TrimSuffix(name, ".git")
		}
	}
	return repos, nil
}

// repoName is a repository without github.com, which most are on.
func repoName(repo string) string { return strings.TrimPrefix(repo, "github.com/") }

// reposSummary is an environment's repositories in a list: blank, the one at
// /workspace (or the first), and how many more.
func reposSummary(repos []api.EnvironmentRepo) string {
	switch len(repos) {
	case 0:
		return "blank"
	case 1:
		return repoName(repos[0].Repo)
	}
	return fmt.Sprintf("%s + %d", repoName(repos[0].Repo), len(repos)-1)
}

// environmentRow is what hutch env ls shows of GET /v1/environments.
type environmentRow struct {
	ID            string                `json:"id"`
	Slug          string                `json:"slug"`
	Repos         []api.EnvironmentRepo `json:"repos"`
	RecipeSource  string                `json:"recipe_source"`
	Isolated      bool                  `json:"isolated"`
	LatestVersion int                   `json:"latest_version"`
	TemplateStale bool                  `json:"template_stale"`
	OutdatedBoxes int                   `json:"outdated_boxes"`
	BoxProfile    string                `json:"box_profile"`
	ProfileFrom   api.ProfileSource     `json:"profile_from"`
	GitHub        string                `json:"github"`
}

func environmentListCommand() *cobra.Command {
	var asJSON bool
	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List environments on the machine",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var raw json.RawMessage
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/environments", nil, &raw); err != nil {
				return err
			}
			if asJSON {
				return printJSON(raw)
			}
			var rows []environmentRow
			if err := json.Unmarshal(raw, &rows); err != nil {
				return err
			}
			if len(rows) == 0 {
				fmt.Println("No environments yet. Run `hutch init` in a repository, or `hutch env create <name>`.")
				return nil
			}
			return writeTable("ENVIRONMENT\tREPOSITORIES\tRECIPE\tISOLATED\tTEMPLATE\tOUTDATED\tGITHUB\tPROFILE\tID", func(tw io.Writer) {
				for _, e := range rows {
					template, isolated := "-", "-"
					if e.LatestVersion > 0 {
						template = "v" + strconv.Itoa(e.LatestVersion)
						if e.TemplateStale {
							template += " (stale)"
						}
					}
					if e.Isolated {
						isolated = "isolated"
					}
					profile := profileSource(api.Environment{ProfileFrom: e.ProfileFrom})
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s (%s)\t%s\n",
						e.Slug, reposSummary(e.Repos), e.RecipeSource, isolated, template, e.OutdatedBoxes, cmp.Or(e.GitHub, "-"), e.BoxProfile, profile, e.ID)
				}
			})
		}),
	}
	ls.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return ls
}

func environmentCreateCommand() *cobra.Command {
	var slug, recipeSource, image, profile, github string
	var specs []string
	var isolated, asJSON bool
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create an environment with no, one or several repositories",
		Long: "Create an environment with no, one or several repositories (--repo, repeatable).\n\n" +
			repoSyntax + "\n\n" +
			"A lone repository is checked out at /workspace. Of several, one without a path\n" +
			"goes to /workspace if it is the first, else to a directory named after it.\n\n" +
			"--image starts the recipe Hutch keeps with a hutch.toml that names the image, so\n" +
			"it can't be used with --recipe-source repo.",
		Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			repos, err := parseRepos(specs)
			if err != nil {
				return err
			}
			req := map[string]any{"name": args[0], "slug": slug, "repos": repos, "recipe_source": recipeSource,
				"isolated": isolated, "profile": profile, "github": github}
			if image != "" {
				if recipeSource == api.RecipeRepo {
					return errors.New("--image goes in a recipe Hutch keeps: set image in the repository's .hutch/hutch.toml instead")
				}
				req["recipe_source"] = api.RecipeHutch
				req["recipe"] = map[string]string{"hutch.toml": "version = 1\nimage = " + strconv.Quote(image) + "\n"}
			}
			var done struct {
				Environment json.RawMessage `json:"environment"`
			}
			if err := v1Do(ctx, sess, http.MethodPost, "/v1/environments", req, &done); err != nil {
				return err
			}
			if asJSON {
				return printJSON(done.Environment)
			}
			var e api.Environment
			if err := json.Unmarshal(done.Environment, &e); err != nil {
				return err
			}
			printGitHubNote(e)
			fmt.Printf("Created environment %s (%s, recipe kept in %s)\n", e.Slug, reposSummary(e.Repos), recipeHome(e.RecipeSource))
			fmt.Printf("  hutch template snapshot --env %s\n", e.Slug)
			return nil
		}),
	}
	cmd.Flags().StringVar(&slug, "slug", "", "handle that names its boxes (default: from the name)")
	cmd.Flags().StringArrayVar(&specs, "repo", nil, "a repository to check out, <url>[:<path>][@<ref>] (repeatable)")
	cmd.Flags().StringVar(&recipeSource, "recipe-source", "", "where the recipe is kept: hutch or repo (default: repo if the repository at . has a .hutch/, else hutch)")
	cmd.Flags().BoolVar(&isolated, "isolated", false, "for untrusted code: no logins or accounts, and no network unless its hutch.toml says so")
	cmd.Flags().StringVar(&image, "image", "", "image its template is built from")
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile its boxes take")
	cmd.Flags().StringVar(&github, "github", "", "GitHub account its boxes use (default: one that can push)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

func recipeHome(source string) string {
	if source == api.RecipeRepo {
		return "the repository"
	}
	return "Hutch"
}

// environmentArg runs f with the environment the first argument names.
func environmentArg(f func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error) func(*cobra.Command, []string) error {
	return withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
		e, err := environmentFor(ctx, sess, args[0])
		if err != nil {
			return err
		}
		return f(ctx, sess, e, args[1:])
	})
}

func printRepos(repos []api.EnvironmentRepo) error {
	if len(repos) == 0 {
		fmt.Println("No repositories: its boxes start with an empty /workspace.")
		return nil
	}
	return writeTable("PATH\tREPOSITORY\tREF", func(tw io.Writer) {
		for _, r := range repos {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Path, r.Repo, cmp.Or(r.Ref, "(default branch)"))
		}
	})
}

func environmentRepoCommands() *cobra.Command {
	repo := &cobra.Command{Use: "repo", Short: "Show or change an environment's repositories"}
	var asJSON bool
	ls := &cobra.Command{
		Use:     "ls <environment>",
		Aliases: []string{"list"},
		Short:   "List an environment's repositories",
		Args:    cobra.ExactArgs(1),
		RunE: environmentArg(func(_ context.Context, _ *yamux.Session, e api.Environment, _ []string) error {
			if asJSON {
				return printJSON(append([]api.EnvironmentRepo{}, e.Repos...))
			}
			return printRepos(e.Repos)
		}),
	}
	ls.Flags().BoolVar(&asJSON, "json", false, "print as JSON")

	var dir, ref string
	add := &cobra.Command{
		Use:   "add <environment> <repo>",
		Short: "Add a repository to an environment",
		Long: "Add a repository to an environment. Rebuild its template for boxes to have it.\n\n" +
			repoSyntax + "\n\nWithout a path it goes to a directory named after it, or to /workspace if it is\nthe only one. --path and --ref say the same as :<path> and @<ref>.",
		Args: cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			r, err := parseRepo(args[0])
			if err != nil {
				return err
			}
			if dir != "" && r.Path != "" || ref != "" && r.Ref != "" {
				return errors.New("give the path and ref once: in the repository or with --path and --ref")
			}
			r.Path, r.Ref = cmp.Or(dir, r.Path), cmp.Or(ref, r.Ref)
			var now api.Environment
			if err := v1Do(ctx, sess, http.MethodPost, environmentPath(e.ID, "repos"), r, &now); err != nil {
				return err
			}
			return printRepos(now.Repos)
		}),
	}
	add.Flags().StringVar(&dir, "path", "", "directory under /workspace")
	add.Flags().StringVar(&ref, "ref", "", "branch, tag or commit (default: the default branch)")

	rm := &cobra.Command{
		Use:   "rm <environment> <path>",
		Short: "Remove the repository at a path from an environment",
		Args:  cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			var now api.Environment
			if err := v1Do(ctx, sess, http.MethodDelete, environmentPath(e.ID, "repos")+"?path="+url.QueryEscape(args[0]), nil, &now); err != nil {
				return err
			}
			return printRepos(now.Repos)
		}),
	}
	repo.AddCommand(ls, add, rm)
	return repo
}

type recipeFile struct {
	Source string `json:"source"`
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"`
	Text   string `json:"text"`
	SHA    string `json:"sha"`
}

func readRecipeFile(ctx context.Context, sess *yamux.Session, environment, name, branch string) (recipeFile, error) {
	var f recipeFile
	q := url.Values{"path": {name}}
	if branch != "" {
		q.Set("branch", branch)
	}
	return f, v1Do(ctx, sess, http.MethodGet, environmentPath(environment, "recipe", "file")+"?"+q.Encode(), nil, &f)
}

// committed is where a recipe file or a whole recipe went in a repository.
type committed struct {
	Source      string `json:"source,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Commit      string `json:"commit,omitempty"`
	PullRequest string `json:"pull_request,omitempty"`
	Note        string `json:"note,omitempty"`
}

func (c committed) print() {
	fmt.Printf("Committed %.12s on %s\n", c.Commit, c.Branch)
	if c.PullRequest != "" {
		fmt.Println(c.PullRequest)
	}
	if c.Note != "" {
		fmt.Fprintln(os.Stderr, "warning:", c.Note)
	}
}

func environmentRecipeCommands() *cobra.Command {
	recipe := &cobra.Command{
		Use:   "recipe",
		Short: "Read and change an environment's recipe, wherever it is kept",
		Long: "Read and change an environment's recipe: Dockerfile, services, on-create.sh,\n" +
			"verify.sh and hutch.toml, kept by Hutch or in the repository's .hutch/.",
	}
	var lsJSON bool
	ls := &cobra.Command{
		Use:     "ls <environment>",
		Aliases: []string{"list"},
		Short:   "List the recipe files and where they are kept",
		Args:    cobra.ExactArgs(1),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, _ []string) error {
			var info struct {
				Source        string   `json:"source"`
				Files         []string `json:"files"`
				RepoHasRecipe bool     `json:"repo_has_recipe"`
			}
			if err := v1Do(ctx, sess, http.MethodGet, environmentPath(e.ID, "recipe"), nil, &info); err != nil {
				return err
			}
			if lsJSON {
				return printJSON(info)
			}
			fmt.Printf("Kept in %s (recipe source %s)\n", recipeHome(info.Source), info.Source)
			for _, f := range info.Files {
				fmt.Println("  " + f)
			}
			if len(info.Files) == 0 {
				fmt.Println("  no files yet")
			}
			if info.RepoHasRecipe {
				fmt.Println("The repository has a .hutch/ too, which is ignored.")
			}
			return nil
		}),
	}
	ls.Flags().BoolVar(&lsJSON, "json", false, "print as JSON")

	var getBranch string
	var getJSON bool
	get := &cobra.Command{
		Use:   "get <environment> <file>",
		Short: "Print a recipe file",
		Args:  cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			f, err := readRecipeFile(ctx, sess, e.ID, args[0], getBranch)
			if err != nil {
				return err
			}
			if getJSON {
				return printJSON(f)
			}
			if f.SHA == "" {
				return fmt.Errorf("%s has no %s", e.Slug, args[0])
			}
			fmt.Print(f.Text)
			return nil
		}),
	}
	get.Flags().StringVar(&getBranch, "branch", "", "branch to read from the repository (default: the default branch)")
	get.Flags().BoolVar(&getJSON, "json", false, "print as JSON, with the sha to save over it")

	var from, sha, setBranch string
	var direct bool
	set := &cobra.Command{
		Use:   "set <environment> <file> [<local-file> | -]",
		Short: "Save a recipe file from a local file or stdin",
		Long: "Save a recipe file from a local file (also --file), or from stdin with -.\n\n" +
			"A recipe kept by Hutch is saved at once. In a repository it opens a pull request\n" +
			"unless --direct. A file changed since it was read is refused; --sha is the version\n" +
			"your edit started from (hutch env recipe get --json), else the one there now.",
		Args: cobra.RangeArgs(2, 3),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			name, source := args[0], from
			if len(args) == 2 {
				if from != "" {
					return errors.New("pass a local file or --file, not both")
				}
				source = args[1]
			}
			var text []byte
			var err error
			switch source {
			case "":
				return errors.New("what goes in it? pass a local file, or - for stdin")
			case "-":
				text, err = io.ReadAll(os.Stdin)
			default:
				text, err = os.ReadFile(source)
			}
			if err != nil {
				return err
			}
			if e.RecipeSource == api.RecipeHutch && (direct || setBranch != "") {
				return fmt.Errorf("--direct and --branch are for a recipe in a repository; Hutch keeps %s's", e.Slug)
			}
			if sha == "" {
				now, err := readRecipeFile(ctx, sess, e.ID, name, setBranch)
				if err != nil {
					return err
				}
				sha = now.SHA
			}
			var saved committed
			req := map[string]any{"path": name, "text": string(text), "sha": sha, "branch": setBranch, "direct": direct}
			if err := v1Do(ctx, sess, http.MethodPut, environmentPath(e.ID, "recipe", "file"), req, &saved); err != nil {
				return err
			}
			if saved.Source == api.RecipeHutch {
				fmt.Printf("Saved %s for %s; rebuild the template for boxes to have it.\n", name, e.Slug)
				return nil
			}
			saved.print()
			return nil
		}),
	}
	set.Flags().StringVar(&from, "file", "", "local file to save")
	set.Flags().StringVar(&sha, "sha", "", "the version the edit started from")
	set.Flags().BoolVar(&direct, "direct", false, "commit to the branch itself instead of opening a pull request")
	set.Flags().StringVar(&setBranch, "branch", "", "branch to change in the repository (default: the default branch)")

	rm := &cobra.Command{
		Use:   "rm <environment> <file>",
		Short: "Delete a recipe file Hutch keeps",
		Args:  cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			if err := v1Do(ctx, sess, http.MethodDelete, environmentPath(e.ID, "recipe", "file")+"?path="+url.QueryEscape(args[0]), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted %s of %s\n", args[0], e.Slug)
			return nil
		}),
	}

	var promoteDirect bool
	var promoteBranch string
	promote := &cobra.Command{
		Use:   "promote <environment>",
		Short: "Commit the recipe Hutch keeps to the repository's .hutch/",
		Long: "Commit the recipe Hutch keeps to .hutch/ of the repository at /workspace, which\n" +
			"becomes where it is kept. It opens a pull request unless --direct.",
		Args: cobra.ExactArgs(1),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, _ []string) error {
			var done committed
			req := map[string]any{"direct": promoteDirect, "branch": promoteBranch}
			if err := v1Do(ctx, sess, http.MethodPost, environmentPath(e.ID, "recipe", "promote"), req, &done); err != nil {
				return err
			}
			done.print()
			fmt.Printf("%s now reads its recipe from the repository.\n", e.Slug)
			return nil
		}),
	}
	promote.Flags().BoolVar(&promoteDirect, "direct", false, "commit to the branch itself instead of opening a pull request")
	promote.Flags().StringVar(&promoteBranch, "branch", "", "branch to change (default: the default branch)")

	recipe.AddCommand(ls, get, set, rm, promote)
	return recipe
}

func environmentApplyCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "apply <environment> [<box>...]",
		Short: "Bring running boxes up to their environment's secrets, logins and network",
		Long: "Bring running boxes up to their environment's secrets, logins and network:\n" +
			"the boxes named, else every one with older config. What is on a box's disk from\n" +
			"the template stays.",
		Args: cobra.MinimumNArgs(1),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, boxes []string) error {
			var raw json.RawMessage
			if err := v1Do(ctx, sess, http.MethodPost, environmentPath(e.ID, "apply-config"), map[string]any{"boxes": boxes}, &raw); err != nil {
				return err
			}
			var res struct {
				Applied []struct {
					Box     string   `json:"box"`
					Changes []string `json:"changes"`
					Error   string   `json:"error"`
				} `json:"applied"`
				NeedsRebuild []string `json:"needs_rebuild"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return err
			}
			if asJSON {
				if err := printJSON(raw); err != nil {
					return err
				}
			} else {
				for _, b := range res.Applied {
					switch {
					case b.Error != "":
						fmt.Printf("%s: %s\n", b.Box, b.Error)
					case len(b.Changes) == 0:
						fmt.Printf("%s: nothing to change\n", b.Box)
					default:
						fmt.Printf("%s: applied %s\n", b.Box, strings.Join(b.Changes, ", "))
					}
				}
				if len(res.Applied) == 0 {
					fmt.Println("No boxes have older config.")
				}
				if len(res.NeedsRebuild) > 0 {
					fmt.Printf("warning: %s changed, which only a rebuilt template has: hutch template snapshot --env %s\n", strings.Join(res.NeedsRebuild, " and "), e.Slug)
				}
			}
			for _, b := range res.Applied {
				if b.Error != "" {
					return exitError(1)
				}
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

func environmentIsolatedCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "isolated <environment> on|off",
		Short: "Keep an environment's boxes from your logins, accounts and network",
		Long: "An isolated environment is for untrusted code: its boxes get no logins, user layer,\n" +
			"GitHub account or credential profile, and reach nothing unless its hutch.toml says\n" +
			"so. Running boxes keep what they have until hutch env apply.",
		Args: cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			if args[0] != "on" && args[0] != "off" {
				return fmt.Errorf("%q: say on or off", args[0])
			}
			var now api.Environment // fresh: false is left out of the answer
			if err := v1Do(ctx, sess, http.MethodPatch, environmentPath(e.ID), map[string]any{"isolated": args[0] == "on"}, &now); err != nil {
				return err
			}
			if now.Isolated {
				fmt.Println(e.Slug, "is isolated")
			} else {
				fmt.Println(e.Slug, "is not isolated")
			}
			return nil
		}),
	}
}

// environmentSlug names environments by slug where a command shows the ID of
// one. An ID it can't look up stays as it is.
func environmentSlug(ctx context.Context, sess *yamux.Session) func(id string) string {
	var environments []api.Environment
	asked := false
	return func(id string) string {
		if !asked && id != "" {
			asked = true
			_ = rpc.Call(ctx, sess, api.EnvironmentList, struct{}{}, &environments)
		}
		if i := slices.IndexFunc(environments, func(e api.Environment) bool { return e.ID == id }); i >= 0 {
			return environments[i].Slug
		}
		return id
	}
}

// boxRepoDir is where the repository at p is checked out in a box.
func boxRepoDir(p string) string { return path.Join("/workspace", p) }
