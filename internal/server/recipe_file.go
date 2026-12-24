package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Recipe files read and written without a checkout: in the repository's .hutch/ on
// GitHub, or here for environments whose recipe_source is "hutch". The two are
// never merged.

const maxRecipeFileBytes = 256 << 10

// recipeDir is where a box built from a recipe kept here has its files, out of
// /workspace and its Git status.
const recipeDir = "/var/lib/hutch/recipe"

// recipeScript is the recipe file name in a box, from /workspace.
func recipeScript(source, name string) string {
	if source == api.RecipeHutch {
		return recipeDir + "/" + name
	}
	return ".hutch/" + name
}

// recipeFiles are the files in .hutch/ that make a recipe.
var recipeFiles = []string{"Dockerfile", "services", "on-create.sh", "verify.sh", "hutch.toml"}

type recipeFileHTTPResponse struct {
	Source  string `json:"source" doc:"hutch or repo: where the file is kept"`
	Repo    string `json:"repo,omitempty"`
	Path    string `json:"path" doc:"The file's name in .hutch/"`
	Branch  string `json:"branch,omitempty" doc:"The branch it was read from"`
	Text    string `json:"text" doc:"Empty when the file isn't there"`
	SHA     string `json:"sha" doc:"The version read, to send back when saving; empty when the file isn't there"`
	Account string `json:"account,omitempty" doc:"The GitHub account it was read as"`
	CanPush bool   `json:"can_push" doc:"Whether that account can save it"`
}

type recipeFileHTTPRequest struct {
	Repo   string `json:"repo,omitempty" doc:"The repository's URL or host/owner/name"`
	Path   string `json:"path" doc:"The file's name in .hutch/, such as on-create.sh"`
	Text   string `json:"text"`
	SHA    string `json:"sha,omitempty" doc:"The version this edit started from; empty for a new file. A file changed since is a 409"`
	Branch string `json:"branch,omitempty" doc:"The branch to change; the default branch without it"`
	GitHub string `json:"github,omitempty" doc:"The GitHub account to save as; without it, the environment's, or for a repository that's no environment one that can push"`
	Direct bool   `json:"direct,omitempty" doc:"Commit to the branch itself rather than open a pull request"`
}

type recipeSavedHTTPResponse struct {
	Source      string `json:"source" doc:"hutch or repo: where the file was saved"`
	SHA         string `json:"sha,omitempty" doc:"The new version, for a file kept by Hutch"`
	Branch      string `json:"branch,omitempty" doc:"The branch the commit is on, which a template can be built from"`
	Commit      string `json:"commit,omitempty"`
	PullRequest string `json:"pull_request,omitempty"`
	Note        string `json:"note,omitempty" doc:"Why there's no pull request, when the commit was pushed but opening one failed"`
}

// githubRepoAs is a repository and the account it's reached as.
type githubRepoAs struct {
	account githubAccount
	access  repoAccess
	path    string // its path in GitHub's API
	branch  string // its default branch
}

// reachRepo picks the account to reach a repository as: login, else that of an
// environment it's the root of, else the first that can push to it, or see it.
func (s *Server) reachRepo(ctx context.Context, repo, login string) (githubRepoAs, error) {
	none := githubRepoAs{}
	full, ok := githubRepo(repo)
	if !ok {
		return none, rpc.Errorf(rpc.Invalid, "%s isn't on github.com", repo)
	}
	c, err := s.githubAccounts()
	if err != nil {
		return none, err
	}
	accounts := c.Accounts
	if login != "" {
		a, err := c.named(login)
		if err != nil {
			return none, err
		}
		accounts = []githubAccount{*a}
	} else if ids, err := s.store.environmentsWithRoot(repo); err != nil {
		return none, err
	} else if len(ids) > 0 {
		var a *githubAccount
		for _, id := range ids {
			if a, err = s.environmentAccount(id); err != nil {
				return none, err
			} else if a != nil {
				break
			}
		}
		if a == nil {
			return none, rpc.Errorf(rpc.Invalid, "%s has no GitHub account; choose one with hutch env github <account>", repo)
		}
		accounts = []githubAccount{*a}
	}
	owner, name, _ := strings.Cut(full, "/")
	best := none
	var failed error
	for _, a := range accounts {
		access, branch, err := githubRepoInfo(ctx, a.Secret.Real, full)
		if err != nil {
			failed = fmt.Errorf("%s couldn't be asked: %w", a.Login, err)
			continue
		}
		if access == accessPush || access == accessRead && best.access == "" {
			best = githubRepoAs{account: a, access: access, branch: branch, path: "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)}
		}
		if access == accessPush {
			break
		}
	}
	if best.access != "" {
		return best, nil
	}
	if failed != nil {
		return none, failed
	}
	return none, rpc.Errorf(rpc.NotFound, "no signed-in GitHub account can see %s", repo)
}

// readRecipeFile reads one file of .hutch/ from a branch ("" for the default).
func (s *Server) readRecipeFile(ctx context.Context, repo, path, branch, login string) (recipeFileHTTPResponse, error) {
	repo, err := recipeTarget(repo, path)
	if err != nil {
		return recipeFileHTTPResponse{}, err
	}
	r, err := s.reachRepo(ctx, repo, login)
	if err != nil {
		return recipeFileHTTPResponse{}, err
	}
	return r.recipeFile(ctx, repo, path, branch)
}

// recipeTarget checks path and normalizes repo.
func recipeTarget(repo, path string) (string, error) {
	if err := checkRecipeName(path); err != nil {
		return "", err
	}
	norm, err := normalizeRepo(repo)
	if err != nil {
		return "", rpc.Errorf(rpc.Invalid, "%v", err)
	}
	return norm, nil
}

func checkRecipeName(name string) error {
	if !slices.Contains(recipeFiles, name) {
		return rpc.Errorf(rpc.Invalid, "path must be one of %s", strings.Join(recipeFiles, ", "))
	}
	return nil
}

func (r githubRepoAs) recipeFile(ctx context.Context, repo, path, branch string) (recipeFileHTTPResponse, error) {
	out := recipeFileHTTPResponse{Source: api.RecipeRepo, Repo: repo, Path: path, Branch: branch, Account: r.account.Login, CanPush: r.access == accessPush}
	if branch == "" {
		out.Branch = r.branch
	} else if _, err := r.head(ctx, branch); err != nil {
		return out, err
	}
	var err error
	out.Text, out.SHA, err = r.recipeText(ctx, path, out.Branch)
	return out, err
}

// recipeText reads a file of .hutch/ at ref; text and sha are empty without one.
func (r githubRepoAs) recipeText(ctx context.Context, path, ref string) (text, sha string, err error) {
	var file struct {
		Type    string `json:"type"`
		SHA     string `json:"sha"`
		Size    int    `json:"size"`
		Content string `json:"content"`
	}
	status, _, err := githubGet(ctx, r.account.Secret.Real, r.path+"/contents/.hutch/"+path+"?ref="+url.QueryEscape(ref), &file)
	if status == http.StatusNotFound {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if file.Type != "file" || file.Size > maxRecipeFileBytes {
		return "", "", rpc.Errorf(rpc.Invalid, ".hutch/%s isn't a regular file of at most %d KB", path, maxRecipeFileBytes>>10)
	}
	content, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return "", "", errors.New("GitHub's answer can't be read")
	}
	return string(content), file.SHA, nil
}

// head is the commit a branch is at.
func (r githubRepoAs) head(ctx context.Context, branch string) (string, error) {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	status, _, err := githubGet(ctx, r.account.Secret.Real, r.path+"/git/ref/heads/"+escapeBranch(branch), &ref)
	if status == http.StatusNotFound {
		return "", rpc.Errorf(rpc.Invalid, "the repository has no branch %q", branch)
	}
	return ref.Object.SHA, err
}

// escapeBranch escapes a branch for a URL path, keeping its slashes.
func escapeBranch(branch string) string {
	return strings.ReplaceAll(url.PathEscape(branch), "%2F", "/")
}

// saveRecipeFile commits one file of .hutch/, on a new branch with a pull
// request unless p.Direct.
func (s *Server) saveRecipeFile(ctx context.Context, p recipeFileHTTPRequest) (recipeSavedHTTPResponse, error) {
	out := recipeSavedHTTPResponse{Source: api.RecipeRepo}
	repo, err := recipeTarget(p.Repo, p.Path)
	if err != nil {
		return out, err
	}
	if err := checkRecipeContent(p.Path, p.Text); err != nil {
		return out, err
	}
	r, err := s.pushRepo(ctx, repo, strings.TrimSpace(p.GitHub))
	if err != nil {
		return out, err
	}
	now, err := r.recipeFile(ctx, repo, p.Path, strings.TrimSpace(p.Branch))
	if err != nil {
		return out, err
	}
	if now.SHA != p.SHA {
		return out, rpc.Errorf(rpc.Conflict, ".hutch/%s has changed on %s since it was read", p.Path, now.Branch)
	}
	if now.SHA != "" && now.Text == p.Text {
		return out, rpc.Errorf(rpc.Invalid, "nothing changed")
	}
	token := r.account.Secret.Real
	out.Branch = now.Branch
	if !p.Direct {
		from, err := r.head(ctx, now.Branch)
		if err != nil {
			return out, err
		}
		if out.Branch, err = r.newBranch(ctx, from); err != nil {
			return out, err
		}
	}
	verb := "Update"
	if now.SHA == "" {
		verb = "Add"
	}
	title := verb + " .hutch/" + p.Path
	commit := map[string]any{"message": title, "content": base64.StdEncoding.EncodeToString([]byte(p.Text)), "branch": out.Branch}
	if now.SHA != "" {
		commit["sha"] = now.SHA
	}
	r.signCommit(commit)
	var done struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	status, err := githubSend(ctx, token, http.MethodPut, r.path+"/contents/.hutch/"+p.Path, commit, &done)
	if err != nil {
		if !p.Direct {
			_, _ = githubSend(context.WithoutCancel(ctx), token, http.MethodDelete, r.path+"/git/refs/heads/"+escapeBranch(out.Branch), nil, nil)
		}
		if status == http.StatusConflict && p.Direct {
			return out, rpc.Errorf(rpc.Conflict, "GitHub refused the commit to %s, which may have changed or be protected: %v", out.Branch, err)
		}
		return out, fmt.Errorf("commit .hutch/%s: %w", p.Path, err)
	}
	out.Commit = done.Commit.SHA
	if p.Direct {
		return out, nil
	}
	out.PullRequest, out.Note = r.openPull(ctx, title, out.Branch, now.Branch)
	return out, nil
}

// pushRepo is reachRepo for an account that has to be able to push.
func (s *Server) pushRepo(ctx context.Context, repo, login string) (githubRepoAs, error) {
	r, err := s.reachRepo(ctx, repo, login)
	if err == nil && r.access != accessPush {
		err = rpc.Errorf(rpc.Forbidden, "the GitHub account %s can't push to %s", r.account.Login, repo)
	}
	return r, err
}

// newBranch makes a branch for a pull request at commit.
func (r githubRepoAs) newBranch(ctx context.Context, commit string) (string, error) {
	branch := "hutch/setup-" + randomHex(4)
	if _, err := githubSend(ctx, r.account.Secret.Real, http.MethodPost, r.path+"/git/refs", map[string]string{"ref": "refs/heads/" + branch, "sha": commit}, nil); err != nil {
		return "", fmt.Errorf("create the branch %s: %w", branch, err)
	}
	return branch, nil
}

// signCommit has commit made as the account's boxes commit, which hutch github
// set can change.
func (r githubRepoAs) signCommit(commit map[string]any) {
	if a := r.account; a.GitName != "" && a.GitEmail != "" {
		commit["committer"] = map[string]string{"name": a.GitName, "email": a.GitEmail}
	}
}

// openPull opens a pull request from a branch already pushed. note says why
// there's none if GitHub refuses it: the commit is there all the same.
func (r githubRepoAs) openPull(ctx context.Context, title, head, base string) (link, note string) {
	var pr struct {
		URL string `json:"html_url"`
	}
	if _, err := githubSend(ctx, r.account.Secret.Real, http.MethodPost, r.path+"/pulls", map[string]string{"title": title, "head": head, "base": base}, &pr); err != nil {
		return "", fmt.Sprintf("pushed to %s, but its pull request couldn't be opened: %v", head, err)
	}
	return pr.URL, ""
}

type githubBranchesHTTPResponse struct {
	Default  string   `json:"default"`
	Branches []string `json:"branches" doc:"The default branch first, then the others by name; at most 500"`
	Tags     []string `json:"tags" doc:"At most 100"`
}

// httpGitHubBranches lists a GitHub repository's branches and tags.
func (s *Server) httpGitHubBranches(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	id, err := normalizeRepo(q.Get("repo"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := s.branchesOnGitHub(r.Context(), id, strings.TrimSpace(q.Get("github")))
	writeResult(w, http.StatusOK, out, err)
}

func (s *Server) branchesOnGitHub(ctx context.Context, repo, login string) (githubBranchesHTTPResponse, error) {
	var out githubBranchesHTTPResponse
	r, err := s.reachRepo(ctx, repo, login)
	if err != nil {
		return out, err
	}
	out.Default, out.Branches, out.Tags = r.branch, []string{r.branch}, []string{}
	type named struct {
		Name string `json:"name"`
	}
	var tags []named
	var tagsErr error
	var wg sync.WaitGroup
	wg.Go(func() { _, _, tagsErr = githubGet(ctx, r.account.Secret.Real, r.path+"/tags?per_page=100", &tags) })
	defer wg.Wait()
	for page := 1; page <= 5; page++ {
		var got []named
		if _, _, err := githubGet(ctx, r.account.Secret.Real, fmt.Sprintf("%s/branches?per_page=100&page=%d", r.path, page), &got); err != nil {
			return out, err
		}
		for _, b := range got {
			if b.Name != r.branch {
				out.Branches = append(out.Branches, b.Name)
			}
		}
		if len(got) < 100 {
			break
		}
	}
	wg.Wait()
	for _, t := range tags {
		out.Tags = append(out.Tags, t.Name)
	}
	return out, tagsErr
}

func (s *Server) httpRecipeFile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	out, err := s.readRecipeFile(r.Context(), q.Get("repo"), q.Get("path"), strings.TrimSpace(q.Get("branch")), strings.TrimSpace(q.Get("github")))
	writeResult(w, http.StatusOK, out, err)
}

func (s *Server) httpRecipeFileSave(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[recipeFileHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := s.saveRecipeFile(r.Context(), req)
	writeResult(w, http.StatusOK, out, err)
}

// checkRecipeContent checks a recipe file that Hutch is to keep.
func checkRecipeContent(name, text string) error {
	if err := checkRecipeName(name); err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return rpc.Errorf(rpc.Invalid, "%s is empty", name)
	}
	if len(text) > maxRecipeFileBytes {
		return rpc.Errorf(rpc.Invalid, "%s is over %d KB", name, maxRecipeFileBytes>>10)
	}
	if name == "hutch.toml" {
		if _, err := config.Parse(config.Environment, name, []byte(text)); err != nil {
			return rpc.Errorf(rpc.Invalid, "%v", err)
		}
	}
	return nil
}

// httpEnvironmentRecipeFile reads a recipe file of an environment.
func (s *Server) httpEnvironmentRecipeFile(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	q := r.URL.Query()
	out, err := s.environmentRecipeFile(r.Context(), e, q.Get("path"), strings.TrimSpace(q.Get("branch")))
	writeResult(w, http.StatusOK, out, err)
}

// environmentRecipeFile reads a recipe file from where e keeps its recipe.
func (s *Server) environmentRecipeFile(ctx context.Context, e api.Environment, name, branch string) (recipeFileHTTPResponse, error) {
	if e.RecipeSource != api.RecipeHutch {
		return s.readRecipeFile(ctx, e.RootRepo(), name, branch, e.GitHub)
	}
	if err := checkRecipeName(name); err != nil {
		return recipeFileHTTPResponse{}, err
	}
	content, digest, err := s.store.getRecipeFile(e.ID, name)
	return recipeFileHTTPResponse{Source: api.RecipeHutch, Path: name, Text: string(content), SHA: digest, CanPush: true}, err
}

func (s *Server) httpEnvironmentRecipeFileSave(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[recipeFileHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out, err := s.saveEnvironmentRecipeFile(r.Context(), e.ID, req)
	writeResult(w, http.StatusOK, out, err)
}

// saveEnvironmentRecipeFile saves a recipe file where environment id keeps its recipe.
func (s *Server) saveEnvironmentRecipeFile(ctx context.Context, id string, req recipeFileHTTPRequest) (recipeSavedHTTPResponse, error) {
	defer s.environmentEdit.lock(id)()
	e, err := s.store.environment(id)
	if err != nil {
		return recipeSavedHTTPResponse{}, err
	}
	if e.RecipeSource != api.RecipeHutch {
		req.Repo, req.GitHub = e.RootRepo(), cmp.Or(req.GitHub, e.GitHub)
		return s.saveRecipeFile(ctx, req)
	}
	out := recipeSavedHTTPResponse{Source: api.RecipeHutch}
	if err := checkRecipeContent(req.Path, req.Text); err != nil {
		return out, err
	}
	out.SHA, err = s.store.putRecipeFile(e.ID, req.Path, []byte(req.Text), req.SHA)
	return out, err
}

func (s *Server) httpEnvironmentRecipeFileDelete(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	err := func() error {
		defer s.environmentEdit.lock(e.ID)()
		e, err := s.store.environment(e.ID)
		if err != nil {
			return err
		}
		if e.RecipeSource != api.RecipeHutch {
			return rpc.Errorf(rpc.Invalid, "%s keeps its recipe in its repository: delete the file there", e.Slug)
		}
		return s.store.deleteRecipeFile(e.ID, r.URL.Query().Get("path"))
	}()
	writeResult(w, http.StatusOK, deletedHTTPResponse{Deleted: true}, err)
}

type environmentRecipeSourceHTTPResponse struct {
	Source        string   `json:"source" doc:"hutch or repo"`
	Files         []string `json:"files" doc:"The recipe files where the source keeps them"`
	RepoHasRecipe bool     `json:"repo_has_recipe" doc:"For source hutch: the repository at . has a .hutch/ recipe too, which is ignored"`
}

// repoRecipe is the recipe files in the repository an environment has at ".", as
// far as GitHub can be asked.
func (s *Server) repoRecipe(ctx context.Context, e api.Environment, login string) []string {
	root := e.RootRepo()
	if root == "" {
		return nil
	}
	files, err := s.recipeOnGitHub(ctx, root, rootRef(e), login)
	if err != nil {
		return nil
	}
	return files
}

// copyRecipe replaces the recipe Hutch keeps for e with the one its repository
// has. It leaves it alone when there is none there, or GitHub can't show it.
func (s *Server) copyRecipe(ctx context.Context, e api.Environment) error {
	names, err := s.recipeOnGitHub(ctx, e.RootRepo(), rootRef(e), e.GitHub)
	if kind := rpc.KindOf(err); kind == rpc.Invalid || kind == rpc.NotFound || err == nil && len(names) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	r, err := s.reachRepo(ctx, e.RootRepo(), e.GitHub)
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	for _, name := range names {
		text, _, err := r.recipeText(ctx, name, cmp.Or(rootRef(e), r.branch))
		if err != nil {
			return err
		}
		files[name] = []byte(text)
	}
	return s.store.replaceRecipe(e.ID, files)
}

func (s *Server) httpEnvironmentRecipeInfo(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out := environmentRecipeSourceHTTPResponse{Source: e.RecipeSource}
	var err error
	if e.RecipeSource == api.RecipeHutch {
		out.Files, err = s.store.listRecipeFiles(e.ID)
		out.RepoHasRecipe = len(s.repoRecipe(r.Context(), e, e.GitHub)) > 0
	} else {
		out.Files = s.repoRecipe(r.Context(), e, e.GitHub)
	}
	if out.Files == nil {
		out.Files = []string{}
	}
	writeResult(w, http.StatusOK, out, err)
}

type recipePromoteHTTPRequest struct {
	Direct bool   `json:"direct,omitempty" doc:"Commit to the branch itself rather than open a pull request"`
	Branch string `json:"branch,omitempty" doc:"The branch to change; the default branch without it"`
}

type recipePromoteHTTPResponse struct {
	Branch      string          `json:"branch" doc:"The branch the commit is on"`
	Commit      string          `json:"commit"`
	PullRequest string          `json:"pull_request,omitempty"`
	Note        string          `json:"note,omitempty" doc:"Why there's no pull request, when the commit was pushed but opening one failed"`
	Environment api.Environment `json:"environment"`
}

func (s *Server) httpEnvironmentRecipePromote(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[recipePromoteHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	out, err := s.promoteRecipe(r.Context(), e.ID, req)
	writeResult(w, http.StatusOK, out, err)
}

// promoteRecipe commits the recipe kept here to the root repository's .hutch/ in
// one commit and makes the repository the environment's recipe source.
func (s *Server) promoteRecipe(ctx context.Context, id string, req recipePromoteHTTPRequest) (recipePromoteHTTPResponse, error) {
	var out recipePromoteHTTPResponse
	defer s.environmentEdit.lock(id)()
	e, err := s.store.environment(id)
	if err != nil {
		return out, err
	}
	if e.RecipeSource != api.RecipeHutch {
		return out, rpc.Errorf(rpc.Invalid, "%s already keeps its recipe in its repository", e.Slug)
	}
	if e.RootRepo() == "" {
		return out, rpc.Errorf(rpc.Invalid, "%s has no repository at %q to keep a recipe in", e.Slug, api.RootPath)
	}
	files, _, err := s.store.allRecipeFiles(e.ID)
	if err != nil {
		return out, err
	}
	if len(files) == 0 {
		return out, rpc.Errorf(rpc.Invalid, "%s has no recipe files to commit", e.Slug)
	}
	r, err := s.pushRepo(ctx, e.RootRepo(), e.GitHub)
	if err != nil {
		return out, err
	}
	base := cmp.Or(strings.TrimSpace(req.Branch), r.branch)
	head, err := r.head(ctx, base)
	if err != nil {
		return out, err
	}
	token := r.account.Secret.Real
	var parent struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if _, _, err := githubGet(ctx, token, r.path+"/git/commits/"+head, &parent); err != nil {
		return out, err
	}
	var entries []map[string]string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		entries = append(entries, map[string]string{"path": ".hutch/" + name, "mode": "100644", "type": "blob", "content": string(files[name])})
	}
	var tree, commit struct {
		SHA string `json:"sha"`
	}
	if _, err := githubSend(ctx, token, http.MethodPost, r.path+"/git/trees", map[string]any{"base_tree": parent.Tree.SHA, "tree": entries}, &tree); err != nil {
		return out, fmt.Errorf("commit .hutch/: %w", err)
	}
	const title = "Add the .hutch/ recipe"
	body := map[string]any{"message": title, "tree": tree.SHA, "parents": []string{head}}
	r.signCommit(body)
	if _, err := githubSend(ctx, token, http.MethodPost, r.path+"/git/commits", body, &commit); err != nil {
		return out, fmt.Errorf("commit .hutch/: %w", err)
	}
	out.Branch, out.Commit = base, commit.SHA
	if req.Direct {
		if _, err := githubSend(ctx, token, http.MethodPatch, r.path+"/git/refs/heads/"+escapeBranch(base), map[string]any{"sha": commit.SHA}, nil); err != nil {
			return out, rpc.Errorf(rpc.Conflict, "GitHub refused the commit to %s, which may have changed or be protected: %v", base, err)
		}
	} else {
		if out.Branch, err = r.newBranch(ctx, commit.SHA); err != nil {
			return out, err
		}
		out.PullRequest, out.Note = r.openPull(ctx, title, out.Branch, base)
	}
	e.RecipeSource = api.RecipeRepo
	if err := s.store.updateEnvironment(e); err != nil {
		return out, err
	}
	out.Environment, err = s.environment(e.ID)
	return out, err
}
