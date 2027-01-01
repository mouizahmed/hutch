package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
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

// The colons and the @ of the URL are before the owner, so they are set aside first.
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

func repoName(repo string) string { return strings.TrimPrefix(repo, "github.com/") }

func reposSummary(repos []api.EnvironmentRepo) string {
	names := make([]string, len(repos))
	for i, r := range repos {
		names[i] = repoName(r.Repo)
	}
	return cmp.Or(strings.Join(names, ", "), "none")
}

// environmentRow is an environment as GET /v1/environments lists it.
type environmentRow struct {
	api.Environment
	VersionInUse  int  `json:"version_in_use"`
	TemplateStale bool `json:"template_stale"`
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
			return writeTable("ENVIRONMENT\tREPOSITORIES\tTEMPLATE\tGITHUB\tPROFILE", func(tw io.Writer) {
				for _, e := range rows {
					template := "-"
					if e.VersionInUse > 0 {
						template = "v" + strconv.Itoa(e.VersionInUse)
						if e.TemplateStale {
							template += " (out of date)"
						}
					}
					profile := "none (isolated)"
					if !e.Isolated {
						profile = fmt.Sprintf("%s (%s)", e.BoxProfile, profileSource(e.Environment))
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Slug, reposSummary(e.Repos), template, cmp.Or(e.GitHub, "-"), profile)
				}
			})
		}),
	}
	ls.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return ls
}

func environmentCreateCommand() *cobra.Command {
	var slug, image, profile, github string
	var specs []string
	var isolated, asJSON bool
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create an environment with no, one or several repositories",
		Long: "Create an environment with no, one or several repositories (--repo, repeatable).\n\n" +
			repoSyntax + "\n\n" +
			"A lone repository is checked out at /workspace. Of several, one without a path\n" +
			"goes to /workspace if it is the first, else to a directory named after it.\n\n" +
			"--image starts its recipe with a hutch.toml that names the image.",
		Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			repos, err := parseRepos(specs)
			if err != nil {
				return err
			}
			req := map[string]any{"name": args[0], "slug": slug, "repos": repos,
				"isolated": isolated, "profile": profile, "github": github}
			if image != "" {
				req["image"] = image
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
			fmt.Printf("Created environment %s (repositories: %s)\n", e.Slug, reposSummary(e.Repos))
			fmt.Printf("  hutch template publish --env %s\n", e.Slug)
			return nil
		}),
	}
	cmd.Flags().StringVar(&slug, "slug", "", "handle that names its boxes (default: from the name)")
	cmd.Flags().StringArrayVar(&specs, "repo", nil, "a repository to check out, <url>[:<path>][@<ref>] (repeatable)")
	cmd.Flags().BoolVar(&isolated, "isolated", false, "for untrusted code: no logins or accounts, and no network unless its hutch.toml says so")
	cmd.Flags().StringVar(&image, "image", "", "image its template is built from")
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile its boxes take")
	cmd.Flags().StringVar(&github, "github", "", "GitHub account its boxes use (default: the main one)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

func environmentArg(f func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error) func(*cobra.Command, []string) error {
	return withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
		e, err := environmentFor(ctx, sess, args[0])
		if err != nil {
			return err
		}
		return f(ctx, sess, e, args[1:])
	})
}

func environmentRenameCommand() *cobra.Command {
	var name, slug string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "rename <environment>",
		Short: "Change an environment's name or slug",
		Long: "Change an environment's name or slug. The slug names its future boxes and\n" +
			"template. Remove the environment's existing boxes before changing its slug.",
		Args: cobra.ExactArgs(1),
	}
	cmd.RunE = environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, _ []string) error {
		req := map[string]string{}
		for flag, value := range map[string]string{"name": name, "slug": slug} {
			if cmd.Flags().Changed(flag) {
				req[flag] = value
			}
		}
		if len(req) == 0 {
			return errors.New("give --name, --slug or both")
		}
		var now api.Environment
		if err := v1Do(ctx, sess, http.MethodPatch, environmentPath(e.ID), req, &now); err != nil {
			return err
		}
		if asJSON {
			return printJSON(now)
		}
		fmt.Printf("Environment %s is named %q.\n", now.Slug, now.Name)
		if now.Slug != e.Slug {
			fmt.Printf("Its future boxes use %s and its template box is named %s-template.\n", now.Slug, now.Slug)
		}
		return nil
	})
	cmd.Flags().StringVar(&name, "name", "", "display name (empty uses the slug)")
	cmd.Flags().StringVar(&slug, "slug", "", "handle used to name its boxes and template")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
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

func repoArg(spec, dir, ref string) (api.EnvironmentRepo, error) {
	r, err := parseRepo(spec)
	if err == nil && (dir != "" && r.Path != "" || ref != "" && r.Ref != "") {
		err = errors.New("give the path and ref once: in the repository or with --path and --ref")
	}
	r.Path, r.Ref = cmp.Or(dir, r.Path), cmp.Or(ref, r.Ref)
	return r, err
}

func repoCommand() *cobra.Command {
	repo := &cobra.Command{Use: "repo", Short: "Add a repository to a box", GroupID: "boxes"}
	var change struct {
		api.EnvironmentRepo
		AddToEnvironment bool `json:"add_to_environment,omitempty"`
	}
	var dir, ref string
	var detach bool
	add := &cobra.Command{
		Use:   "add <box> <repo>",
		Short: "Clone a repository into a box, on the box's branch",
		Long: "Clone a repository into a box, on its branch hutch/<box>. Nothing in the box is\n" +
			"overwritten.\n\n" +
			repoSyntax + "\n\nWithout a path it goes to /workspace if that is empty, or to a directory named\nafter it. --path and --ref say the same as :<path> and @<ref>.",
		Args: cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) (err error) {
			if change.EnvironmentRepo, err = repoArg(args[1], dir, ref); err != nil {
				return err
			}
			if detach {
				return v1Start(ctx, sess, v1Path("boxes", args[0], "repos"), change)
			}
			return v1Operation(ctx, sess, v1Path("boxes", args[0], "repos"), change, nil, os.Stdout)
		}),
	}
	add.Flags().StringVar(&dir, "path", "", "directory under /workspace")
	add.Flags().StringVar(&ref, "ref", "", "branch, tag or commit to start from (default: the default branch)")
	add.Flags().BoolVar(&change.AddToEnvironment, "add-to-environment", false, "add it to the box's environment too, for boxes made once its template is rebuilt")
	add.Flags().BoolVar(&detach, "detach", false, detachHelp)
	repo.AddCommand(add)
	return repo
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
			r, err := repoArg(args[0], dir, ref)
			if err != nil {
				return err
			}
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
	Path   string `json:"path"`
	Text   string `json:"text"`
	SHA    string `json:"sha"`
	Binary bool   `json:"binary,omitempty"`
}

// Revision 0 is the newest.
func readRecipeFile(ctx context.Context, sess *yamux.Session, environment, name string, revision int) (recipeFile, error) {
	var f recipeFile
	q := url.Values{"path": {name}}
	if revision > 0 {
		q.Set("revision", strconv.Itoa(revision))
	}
	return f, v1Do(ctx, sess, http.MethodGet, environmentPath(environment, "recipe", "file")+"?"+q.Encode(), nil, &f)
}

type recipeSaved struct {
	Revision int `json:"revision"`
}

func (r recipeSaved) print(ctx context.Context, sess *yamux.Session, e api.Environment) {
	var now struct {
		Templates     []api.Template `json:"templates"`
		TemplateStale bool           `json:"template_stale"`
	}
	err := v1Do(ctx, sess, http.MethodGet, environmentPath(e.ID), nil, &now)
	if err == nil && len(now.Templates) > 0 && !now.TemplateStale {
		fmt.Printf("%s's recipe is at r%d, which its template has.\n", e.Slug, r.Revision)
		return
	}
	fmt.Printf("%s's recipe is at r%d; build its template for new boxes to have it.\n", e.Slug, r.Revision)
}

func saveRecipeFile(ctx context.Context, sess *yamux.Session, e api.Environment, f recipeFile) error {
	var saved recipeSaved
	if err := v1Do(ctx, sess, http.MethodPut, environmentPath(e.ID, "recipe", "file"), f, &saved); err != nil {
		return err
	}
	saved.print(ctx, sess, e)
	return nil
}

func readInput(source string) ([]byte, error) {
	if source == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(source)
}

func environmentRecipeCommands() *cobra.Command {
	recipe := &cobra.Command{
		Use:   "recipe",
		Short: "Read and change an environment's recipe",
		Long: "Read and change an environment's recipe: Dockerfile, services, on-create.sh,\n" +
			"verify.sh, hutch.toml, and any files the Dockerfile copies. Every change is a\n" +
			"revision, which history lists and restore brings back.",
	}
	var lsJSON bool
	ls := &cobra.Command{
		Use:     "ls <environment>",
		Aliases: []string{"list"},
		Short:   "List the recipe's files",
		Args:    cobra.ExactArgs(1),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, _ []string) error {
			var info struct {
				Revision int      `json:"revision"`
				Files    []string `json:"files"`
			}
			if err := v1Do(ctx, sess, http.MethodGet, environmentPath(e.ID, "recipe"), nil, &info); err != nil {
				return err
			}
			if lsJSON {
				return printJSON(info)
			}
			if len(info.Files) == 0 {
				fmt.Println("no files yet")
				return nil
			}
			fmt.Printf("r%d\n", info.Revision)
			for _, f := range info.Files {
				fmt.Println("  " + f)
			}
			return nil
		}),
	}
	ls.Flags().BoolVar(&lsJSON, "json", false, "print as JSON")

	var getRevision int
	var getJSON bool
	get := &cobra.Command{
		Use:   "get <environment> <file>",
		Short: "Print a recipe file",
		Args:  cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			f, err := readRecipeFile(ctx, sess, e.ID, args[0], getRevision)
			if err != nil {
				return err
			}
			if getJSON {
				return printJSON(f)
			}
			if f.SHA == "" {
				return fmt.Errorf("%s's recipe has no %s", e.Slug, args[0])
			}
			if f.Binary {
				return fmt.Errorf("%s isn't text", args[0])
			}
			fmt.Print(f.Text)
			return nil
		}),
	}
	get.Flags().IntVar(&getRevision, "revision", 0, "the revision to read (default: the newest)")
	get.Flags().BoolVar(&getJSON, "json", false, "print as JSON, with the sha to save over it")

	var sha string
	set := &cobra.Command{
		Use:   "set <environment> <file> <local-file>",
		Short: "Save a recipe file from a local file, or - for stdin",
		Long: "Save a recipe file from a local file, or from stdin with -. A file changed since it\n" +
			"was read is refused; --sha is the version your edit started from (hutch env recipe\n" +
			"get --json), else the one there now.",
		Args: cobra.ExactArgs(3),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			text, err := readInput(args[1])
			if err != nil {
				return err
			}
			if sha == "" {
				now, err := readRecipeFile(ctx, sess, e.ID, args[0], 0)
				if err != nil {
					return err
				}
				sha = now.SHA
			}
			return saveRecipeFile(ctx, sess, e, recipeFile{Path: args[0], Text: string(text), SHA: sha})
		}),
	}
	set.Flags().StringVar(&sha, "sha", "", "the version the edit started from")

	rm := &cobra.Command{
		Use:   "rm <environment> <file>",
		Short: "Delete a recipe file",
		Args:  cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			if err := v1Do(ctx, sess, http.MethodDelete, environmentPath(e.ID, "recipe", "file")+"?path="+url.QueryEscape(args[0]), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted %s of %s\n", args[0], e.Slug)
			return nil
		}),
	}

	var historyJSON bool
	history := &cobra.Command{
		Use:   "history <environment>",
		Short: "List the recipe's revisions, newest first",
		Args:  cobra.ExactArgs(1),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, _ []string) error {
			var revisions []struct {
				Revision int       `json:"revision"`
				Note     string    `json:"note"`
				Files    []string  `json:"files"`
				Created  time.Time `json:"created"`
			}
			if err := v1Do(ctx, sess, http.MethodGet, environmentPath(e.ID, "recipe", "revisions"), nil, &revisions); err != nil {
				return err
			}
			if historyJSON {
				return printJSON(revisions)
			}
			return writeTable("REVISION\tCHANGE\tFILES\tCREATED", func(tw io.Writer) {
				for _, r := range revisions {
					fmt.Fprintf(tw, "r%d\t%s\t%s\t%s\n", r.Revision, r.Note, strings.Join(r.Files, ", "), ago(r.Created))
				}
			})
		}),
	}
	history.Flags().BoolVar(&historyJSON, "json", false, "print as JSON")

	restore := &cobra.Command{
		Use:   "restore <environment> <revision>",
		Short: "Use an older revision again, as a new one",
		Args:  cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			n, err := strconv.Atoi(strings.TrimPrefix(strings.ToLower(args[0]), "r"))
			if err != nil || n < 1 {
				return fmt.Errorf("%q is not a revision: use r2 or 2", args[0])
			}
			var saved recipeSaved
			if err := v1Do(ctx, sess, http.MethodPost, environmentPath(e.ID, "recipe", "restore"), recipeSaved{n}, &saved); err != nil {
				return err
			}
			saved.print(ctx, sess, e)
			return nil
		}),
	}
	recipe.AddCommand(ls, get, set, rm, recipeImportCommand(), history, restore)
	return recipe
}

// recipeImport is POST /v1/environments/{id}/recipe/import's request.
type recipeImport struct {
	Repo        string            `json:"repo,omitempty"`
	Ref         string            `json:"ref,omitempty"`
	TemplateBox bool              `json:"template_box,omitempty"`
	Contents    map[string][]byte `json:"contents,omitempty"`
	Paths       []string          `json:"paths,omitempty"`
	Preview     bool              `json:"preview,omitempty"`
}

func recipeImportCommand() *cobra.Command {
	var from recipeImport
	var yes bool
	cmd := &cobra.Command{
		Use:   "import <environment> [<folder>]",
		Short: "Copy recipe files from a folder, a GitHub repository or the template box",
		Long: "Copy recipe files into an environment's recipe: those in a local folder, in the\n" +
			".hutch/ folder of a GitHub repository (--repo), or in the template box, where the\n" +
			"setup agent writes them (--template-box). Whole files are added or replaced; it asks\n" +
			"before it replaces any, and leaves the recipe's other files as they are.",
		Args: cobra.RangeArgs(1, 2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			if len(args) == 1 {
				var err error
				if from.Contents, err = readFolder(args[0]); err != nil {
					return err
				}
			}
			var found struct {
				recipeSaved
				Files []struct {
					Path   string `json:"path"`
					Status string `json:"status"`
				} `json:"files"`
			}
			from.Preview = true
			if err := v1Do(ctx, sess, http.MethodPost, environmentPath(e.ID, "recipe", "import"), from, &found); err != nil {
				return err
			}
			var added, changed []string
			for _, f := range found.Files {
				fmt.Printf("  %-8s %s\n", f.Status, f.Path)
				switch f.Status {
				case "new":
					added = append(added, f.Path)
				case "changed":
					changed = append(changed, f.Path)
				}
			}
			if len(changed) > 0 {
				if !yes && !term.IsTerminal(int(os.Stdin.Fd())) {
					return errors.New("not imported: it replaces the changed files, which --yes allows")
				}
				if yes || confirm("Replace "+strings.Join(changed, ", ")+"?") {
					added = append(added, changed...)
				}
			}
			if len(added) == 0 {
				fmt.Println("Nothing to import.")
				return nil
			}
			from.Paths, from.Preview = added, false
			if err := v1Do(ctx, sess, http.MethodPost, environmentPath(e.ID, "recipe", "import"), from, &found); err != nil {
				return err
			}
			found.print(ctx, sess, e)
			return nil
		}),
	}
	cmd.Flags().StringVar(&from.Repo, "repo", "", "the GitHub repository whose .hutch/ to copy")
	cmd.Flags().StringVar(&from.Ref, "ref", "", "with --repo, the branch, tag or commit to read (default: the default branch)")
	cmd.Flags().BoolVar(&from.TemplateBox, "template-box", false, "copy the recipe in the environment's template box")
	cmd.Flags().BoolVar(&yes, "yes", false, "replace changed files without asking")
	return cmd
}

// maxRecipe caps a recipe, as hutchd does.
const maxRecipe = 8 << 20

func readFolder(dir string) (map[string][]byte, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return nil, fmt.Errorf("%s is a repository: pass the folder in it that has the recipe", dir)
	}
	files, total := map[string][]byte{}, 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if total += len(data); total > maxRecipe {
			return fmt.Errorf("%s is over %d MB, more than a recipe holds", dir, maxRecipe>>20)
		}
		rel, err := filepath.Rel(dir, p)
		files[filepath.ToSlash(rel)] = data
		return err
	})
	if err == nil && len(files) == 0 {
		err = fmt.Errorf("%s has no files", dir)
	}
	return files, err
}

func environmentSecretsCommands() *cobra.Command {
	secrets := &cobra.Command{
		Use:   "secrets",
		Short: "List and change an environment's secret files",
		Long: "List and change an environment's secret files, such as .env.local: files its boxes\n" +
			"need under /workspace but Git must never have. They are encrypted on the machine.",
	}
	type file struct {
		Path string `json:"path"`
		Data []byte `json:"data_base64,omitempty"`
	}
	type stored struct {
		Files   []struct{ Path string } `json:"files"`
		Warning string                  `json:"warning"`
	}
	show := func(s stored) {
		if len(s.Files) == 0 {
			fmt.Println("no secret files")
		}
		for _, f := range s.Files {
			fmt.Println(f.Path)
		}
		if s.Warning != "" {
			fmt.Fprintln(os.Stderr, "Warning:", s.Warning)
		}
	}
	ls := &cobra.Command{
		Use:     "ls <environment>",
		Aliases: []string{"list"},
		Short:   "List the secret files",
		Args:    cobra.ExactArgs(1),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, _ []string) error {
			var s stored
			if err := v1Do(ctx, sess, http.MethodGet, environmentPath(e.ID, "secrets"), nil, &s); err != nil {
				return err
			}
			show(s)
			return nil
		}),
	}
	set := &cobra.Command{
		Use:   "set <environment> <path> <local-file>",
		Short: "Save a secret file from a local file, or - for stdin",
		Long: "Save the secret file at a path under /workspace from a local file, or from stdin with\n" +
			"-. New boxes have it; hutch env apply gives it to running ones.",
		Args: cobra.ExactArgs(3),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			data, err := readInput(args[1])
			if err != nil {
				return err
			}
			if len(data) == 0 {
				return fmt.Errorf("%s is empty", args[1])
			}
			var s stored
			if err := v1Do(ctx, sess, http.MethodPost, environmentPath(e.ID, "secrets", "file"), file{args[0], data}, &s); err != nil {
				return err
			}
			show(s)
			return nil
		}),
	}
	rm := &cobra.Command{
		Use:   "rm <environment> <path>",
		Short: "Delete a secret file",
		Args:  cobra.ExactArgs(2),
		RunE: environmentArg(func(ctx context.Context, sess *yamux.Session, e api.Environment, args []string) error {
			var s stored
			if err := v1Do(ctx, sess, http.MethodDelete, environmentPath(e.ID, "secrets", "file")+"?path="+url.QueryEscape(args[0]), nil, &s); err != nil {
				return err
			}
			show(s)
			return nil
		}),
	}
	secrets.AddCommand(ls, set, rm)
	return secrets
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
					fmt.Printf("warning: %s changed, which only a rebuilt template has: hutch template publish --env %s\n", strings.Join(res.NeedsRebuild, " and "), e.Slug)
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
	var yes bool
	cmd := &cobra.Command{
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
			if e.Isolated && args[0] == "off" && !yes &&
				!(term.IsTerminal(int(os.Stdin.Fd())) && confirm("Turn off isolation? Its boxes can then use your logins, GitHub access and synced config, with normal egress.")) {
				return errors.New("isolation unchanged (pass --yes to skip the question)")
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
	cmd.Flags().BoolVar(&yes, "yes", false, "turn off isolation without asking")
	return cmd
}

func environmentSlug(ctx context.Context, sess *yamux.Session) func(id string) string {
	var environments []api.Environment
	asked := false
	return func(id string) string {
		if !asked && id != "" {
			asked = true
			_ = v1Do(ctx, sess, http.MethodGet, "/v1/environments", nil, &environments)
		}
		if i := slices.IndexFunc(environments, func(e api.Environment) bool { return e.ID == id }); i >= 0 {
			return environments[i].Slug
		}
		return id
	}
}

func boxRepoDir(p string) string { return path.Join("/workspace", p) }
