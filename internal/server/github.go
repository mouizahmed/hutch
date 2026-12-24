package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// GitHub accounts. Each is known by its GitHub username and holds its login,
// the name and email its commits carry, and optionally the credential profile
// its projects take. A project is linked to one account. A box's account is
// looked up from its project each time, the main one without a project, and is
// never kept on the box: the keys proxy's table grants a box that account's
// login and no other's.
const (
	// githubPart holds every account, so a change to them is one write.
	githubPart = "github/accounts"
	// githubAdapter is GitHub's name among the adapters, and in the credentials
	// setting, which decides whether a box gets GitHub at all.
	githubAdapter = "gh"
)

// githubAPIBase is GitHub's REST API; tests point it at a fake.
var githubAPIBase = "https://api.github.com"

type githubAccount struct {
	api.GitHubAccount
	Secret keys.Secret `json:"secret"`
}

// loginName is the account's name in the keys proxy's table and usage. grant is
// what a box is granted to use it: its slash keeps it apart from any credential
// profile's grants ("work:*").
func (a githubAccount) loginName() string { return "github/" + a.Login }
func (a githubAccount) grant() string     { return profLogin(a.loginName(), githubAdapter) }

type githubAccounts struct {
	Main     string          `json:"main"`
	Accounts []githubAccount `json:"accounts"`
}

// find is the account called login, nil for none. GitHub ignores case in usernames.
func (c *githubAccounts) find(login string) *githubAccount {
	login = strings.TrimSpace(login)
	i := slices.IndexFunc(c.Accounts, func(a githubAccount) bool { return login != "" && strings.EqualFold(a.Login, login) })
	if i < 0 {
		return nil
	}
	return &c.Accounts[i]
}

func (c *githubAccounts) named(login string) (*githubAccount, error) {
	if a := c.find(login); a != nil {
		return a, nil
	}
	return nil, rpc.Errorf(rpc.NotFound, "no GitHub account %q (hutch github ls)", login)
}

// forBox is the account a box of project uses: the one the project is linked
// to, or the main one without a project. nil is none.
func (c *githubAccounts) forBox(project string, links map[string]string) *githubAccount {
	if project == "" {
		return c.find(c.Main)
	}
	return c.find(links[project])
}

func (c *githubAccounts) encode() []byte {
	data, _ := json.Marshal(c)
	return data
}

func (s *Server) githubAccounts() (*githubAccounts, error) {
	p, err := s.store.layerPart(githubPart)
	if err != nil || len(p.content) == 0 {
		return &githubAccounts{}, err
	}
	var c githubAccounts
	return &c, json.Unmarshal(p.content, &c)
}

// changeGitHub applies fn to the accounts and stores them.
func (s *Server) changeGitHub(fn func(*githubAccounts) error) error {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	c, err := s.githubAccounts()
	if err == nil {
		err = fn(c)
	}
	if err != nil {
		return err
	}
	_, _, err = s.store.putLayerPart(githubPart, -1, c.encode())
	return err
}

// grantsGitHub reports whether a box's grants include GitHub, in whichever
// credential profile they are.
func grantsGitHub(creds []string) bool {
	prof := keys.GrantProfile(creds)
	return prof != "" && granted(creds, profLogin(prof, githubAdapter))
}

// projectAccount is the account a project's boxes use, nil for none.
func (s *Server) projectAccount(project string) (*githubAccount, error) {
	c, err := s.githubAccounts()
	if err != nil {
		return nil, err
	}
	links, err := s.store.projectAccounts()
	if err != nil {
		return nil, err
	}
	return c.forBox(project, links), nil
}

// projectLogin names the account whose login a project's box granted creds
// gets, "" for none.
func (s *Server) projectLogin(project string, creds []string) (string, error) {
	a, err := s.projectAccount(project)
	if a == nil || !grantsGitHub(creds) {
		return "", err
	}
	return a.Login, nil
}

// boxGitHub is the account a box uses, and whether it's granted its login.
func (s *Server) boxGitHub(box string) (*githubAccount, bool, error) {
	b, err := s.store.box(box)
	if err != nil {
		return nil, false, err
	}
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return nil, false, err
	}
	a, err := s.projectAccount(b.Project)
	return a, grantsGitHub(creds), err
}

// githubLogins adds each account's login to the keys proxy's table, and to each
// box's grants only its own account's. Called with keysMu.
func (s *Server) githubLogins(t *keys.Table, boxes []api.Box) error {
	c, err := s.githubAccounts()
	if err != nil || len(c.Accounts) == 0 {
		return err
	}
	set := agents.Builtin()
	links, err := s.store.projectAccounts()
	if err != nil {
		return err
	}
	for _, a := range c.Accounts {
		t.Logins = append(t.Logins, keys.Login{Name: a.loginName(), Adapter: a.grant(), Hosts: set[githubAdapter].Hosts, Secrets: []keys.Secret{a.Secret}})
	}
	for _, b := range boxes {
		if a := c.forBox(b.Project, links); a != nil && grantsGitHub(t.Grants[b.ID]) {
			t.Grants[b.ID] = append(t.Grants[b.ID], a.grant())
		}
	}
	return nil
}

// githubScript gives a box its account's login ($1, gh's hosts.yml holding a
// placeholder) and commit identity ($2, $3). Without a login it removes one
// Hutch wrote before, and leaves one made by hand in the box. The identity is
// written to a new box ($5), and to another when it changed: $4 is the account's,
// kept in git's config as hutch.github. So a name set by hand in a box lasts
// until then, and an account that's gone leaves none behind.
const githubScript = `hosts=~/.config/gh/hosts.yml had= was=
grep -qs 'oauth_token: .*hutch' "$hosts" && had=1
if [ -n "$1" ]; then
  mkdir -p ~/.config/gh
  (umask 077 && printf %s "$1" > "$hosts.new")
  mv "$hosts.new" "$hosts"
elif [ -n "$had" ]; then
  rm -f "$hosts"
fi
command -v git >/dev/null || exit 0
was=$(git config --global --get hutch.github || :)
if [ -n "$5" ] || [ "$was" != "$4" ] || [ -n "$had" -a -z "$4" ]; then
  ident() {
    if [ -n "$2" ]; then git config --global --replace-all "$1" "$2"
    elif [ -n "$had$was" ]; then git config --global --unset-all "$1" || :; fi
  }
  ident user.name "$2"
  ident user.email "$3"
  ident hutch.github "$4"
fi
[ -n "$1" ] || exit 0
git config --global --get-all credential.https://github.com.helper >/dev/null && exit 0
` + gitHubHelper

// writeGitHub writes a box's GitHub login and commit identity as its account is
// now. gh and git read both each time they run, so a running box switches at
// once. Writes to one box are ordered, so the last one has the latest account.
func (s *Server) writeGitHub(ctx context.Context, w *workerConn, box string, fresh, proxied bool) error {
	defer s.githubWrites.lock(box)()
	l, _, err := s.userLayerMeta()
	if err != nil {
		return err
	}
	acct, login, err := s.boxGitHub(box)
	if err != nil {
		return err
	}
	hosts, name, email, mark, isNew := "", l.GitName, l.GitEmail, "", ""
	if acct != nil {
		name, email = acct.GitName, acct.GitEmail
		mark = fmt.Sprintf("%s: %s <%s>", acct.Login, name, email)
		if login && proxied {
			hosts = ghHosts(acct.Secret.Placeholders[0], acct.Login)
		}
	}
	if fresh {
		isNew = "1"
	}
	err = s.run(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-ec", githubScript, "sh", hosts, name, email, mark, isNew}}, io.Discard, io.Discard)
	if err == nil {
		s.githubMissed.Delete(box)
	}
	return err
}

// ghHosts is gh's hosts.yml for a token, as gh's own login leaves it.
func ghHosts(token, user string) string {
	return fmt.Sprintf("github.com:\n    oauth_token: %s\n    git_protocol: https\n    user: %s\n", token, user)
}

// pushGitHub gives running boxes their account as it is now, and drops a
// GH_TOKEN left in their environment by an earlier version. Sleeping ones get it
// when they wake (refreshCredentials), and ones that can't be reached when their
// machine connects again.
func (s *Server) pushGitHub(ctx context.Context, which func(api.Box) bool) {
	boxes, err := s.store.boxes()
	if err != nil {
		log.Printf("github: %v", err)
		return
	}
	// The change is made: a caller that stops waiting doesn't undo it.
	ctx = context.WithoutCancel(ctx)
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, b := range boxes {
		if b.State != api.BoxRunning || !which(b) {
			continue
		}
		s.githubMissed.Store(b.ID, true)
		w, err := s.worker(b.Worker)
		if err != nil {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			proxied := s.proxied(ctx, w, b.ID)
			if proxied {
				if err := s.boxKeys(ctx, w, b.ID); err != nil {
					log.Printf("github: update env on %s: %v", b.ID, err)
				}
			}
			if err := s.writeGitHub(ctx, w, b.ID, false, proxied); err != nil {
				log.Printf("github: update %s: %v", b.ID, err)
			}
		})
	}
	wg.Wait()
}

// pushMissedGitHub does pushGitHub for a worker's boxes that one missed.
func (s *Server) pushMissedGitHub(ctx context.Context, worker string) {
	s.pushGitHub(ctx, func(b api.Box) bool {
		_, missed := s.githubMissed.Load(b.ID)
		return missed && b.Worker == worker
	})
}

// usesGitHub picks the boxes that use the account login.
func (s *Server) usesGitHub(login string) (func(api.Box) bool, error) {
	c, err := s.githubAccounts()
	if err != nil {
		return nil, err
	}
	links, err := s.store.projectAccounts()
	if err != nil {
		return nil, err
	}
	return func(b api.Box) bool {
		a := c.forBox(b.Project, links)
		return a != nil && a.Login == login
	}, nil
}

// githubGet asks GitHub for path as token and decodes its answer into v. status
// is 0 when GitHub couldn't be reached.
func githubGet(ctx context.Context, token, path string, v any) (status int, header http.Header, err error) {
	return githubDo(ctx, token, http.MethodGet, path, nil, v)
}

// githubSend changes something on GitHub, sending body as JSON; v may be nil.
func githubSend(ctx context.Context, token, method, path string, body, v any) (status int, err error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	status, _, err = githubDo(ctx, token, method, path, raw, v)
	return status, err
}

func githubDo(ctx context.Context, token, method, path string, body []byte, v any) (status int, header http.Header, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(githubAPIBase, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "hutchd")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, errors.New("GitHub can't be reached")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
	case resp.StatusCode == http.StatusUnauthorized:
		return resp.StatusCode, resp.Header, errors.New("GitHub rejected this login; sign in again")
	default:
		err := fmt.Errorf("GitHub answered %s", resp.Status)
		// Why a change was refused, such as a protected branch.
		var why struct {
			Message string `json:"message"`
		}
		if method != http.MethodGet && json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&why) == nil && why.Message != "" {
			err = fmt.Errorf("%w: %s", err, why.Message)
		}
		return resp.StatusCode, resp.Header, err
	}
	if v == nil {
		return resp.StatusCode, resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return resp.StatusCode, resp.Header, errors.New("GitHub's answer can't be read")
	}
	return resp.StatusCode, resp.Header, nil
}

// repoAccess is what an account can do with a repository.
type repoAccess string

const (
	accessPush repoAccess = "push"
	accessRead repoAccess = "read"
	accessNone repoAccess = "none"
	// accessUnknown is when GitHub couldn't be asked.
	accessUnknown repoAccess = "unknown"
)

// githubRepoAccess is what a token's account can do with owner/name on GitHub.
func githubRepoAccess(ctx context.Context, token, repo string) (repoAccess, error) {
	access, _, err := githubRepoInfo(ctx, token, repo)
	return access, err
}

// githubRepoInfo is githubRepoAccess with the repository's default branch.
func githubRepoInfo(ctx context.Context, token, repo string) (access repoAccess, branch string, err error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", errors.New("not a GitHub owner/repository")
	}
	var r struct {
		Private       bool   `json:"private"`
		DefaultBranch string `json:"default_branch"`
		Permissions   struct {
			Push bool `json:"push"`
		} `json:"permissions"`
	}
	status, header, err := githubGet(ctx, token, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name), &r)
	if status == http.StatusNotFound {
		// GitHub answers the same for a repository the account can't see and
		// one that doesn't exist.
		return accessNone, "", nil
	}
	if err != nil {
		return "", "", err
	}
	// permissions is the account's role. A classic token or an OAuth login also
	// needs a scope to push, and lists its scopes; other tokens send no header.
	if r.Permissions.Push && pushScope(header, r.Private) {
		return accessPush, r.DefaultBranch, nil
	}
	return accessRead, r.DefaultBranch, nil
}

func pushScope(h http.Header, private bool) bool {
	vals, ok := h["X-Oauth-Scopes"]
	if !ok {
		return true
	}
	var scopes []string
	for _, v := range strings.Split(strings.Join(vals, ","), ",") {
		scopes = append(scopes, strings.TrimSpace(v))
	}
	return slices.Contains(scopes, "repo") || (!private && slices.Contains(scopes, "public_repo"))
}

// githubRepo is a project's owner/name on GitHub; ok is false for other hosts.
func githubRepo(project string) (repo string, ok bool) {
	return strings.CutPrefix(project, "github.com/")
}

// accountForRepo picks the account a new project is linked to: one that can push
// to its repository, the main one first. note says which, or why none.
func (s *Server) accountForRepo(ctx context.Context, project string) (login, note string, err error) {
	repo, ok := githubRepo(project)
	if !ok {
		return "", "", nil
	}
	c, err := s.githubAccounts()
	if err != nil {
		return "", "", err
	}
	if len(c.Accounts) == 0 {
		return "", "no GitHub account is signed in, so its boxes get no GitHub login: hutch login gh", nil
	}
	accounts := slices.Clone(c.Accounts)
	slices.SortStableFunc(accounts, func(a, b githubAccount) int {
		switch {
		case a.Login == c.Main:
			return -1
		case b.Login == c.Main:
			return 1
		}
		return 0
	})
	var failed string
	for _, a := range accounts {
		access, err := githubRepoAccess(ctx, a.Secret.Real, repo)
		if err != nil {
			failed += fmt.Sprintf("; %s couldn't be checked: %v", a.Login, err)
		}
		if access == accessPush {
			return a.Login, fmt.Sprintf("linked to the GitHub account %s, which can push to it%s", a.Login, failed), nil
		}
	}
	return "", fmt.Sprintf("no signed-in GitHub account can push to it, so its boxes get no GitHub login%s; choose one with hutch project github <account>", failed), nil
}

// addGitHubAccount signs in to the account token belongs to, or replaces its
// login, and links the projects without an account that it can push to.
func (s *Server) addGitHubAccount(ctx context.Context, token string) (api.GitHubSignIn, error) {
	token = strings.TrimSpace(token)
	if err := validateAPIKeyValue(token); err != nil {
		return api.GitHubSignIn{}, rpc.Errorf(rpc.Invalid, "GitHub token: %v", err)
	}
	var u struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if status, _, err := githubGet(ctx, token, "/user", &u); status == http.StatusUnauthorized {
		return api.GitHubSignIn{}, rpc.Errorf(rpc.Invalid, "GitHub rejected this token")
	} else if err != nil {
		return api.GitHubSignIn{}, fmt.Errorf("ask GitHub whose login this is: %w", err)
	}
	if u.Login == "" || strings.ContainsAny(u.Login, " /:\r\n") {
		return api.GitHubSignIn{}, errors.New("GitHub didn't say whose login this is")
	}
	l, _, err := s.userLayerMeta()
	if err != nil {
		return api.GitHubSignIn{}, err
	}
	var out api.GitHubSignIn
	err = s.changeGitHub(func(c *githubAccounts) error {
		a := c.find(u.Login)
		if a == nil {
			a = &githubAccount{GitHubAccount: api.GitHubAccount{Login: u.Login, GitName: gitLine(u.Name), Created: time.Now().UTC(),
				GitEmail: fmt.Sprintf("%d+%s@users.noreply.github.com", u.ID, u.Login)}}
			if a.GitName == "" {
				a.GitName = u.Login
			}
			if len(c.Accounts) == 0 {
				c.Main = u.Login
				if l.GitName != "" {
					a.GitName = l.GitName
				}
				if l.GitEmail != "" {
					a.GitEmail = l.GitEmail
				}
			}
			a.Secret = keys.Secret{Key: keys.Norm("oauth_token"), Placeholders: []string{keys.Placeholder(token)}}
			c.Accounts = append(c.Accounts, *a)
			a = &c.Accounts[len(c.Accounts)-1]
		}
		// Boxes' placeholder stands for the new login.
		a.Secret.Real, a.Updated = token, time.Now().UTC()
		out.GitHubAccount = a.GitHubAccount
		out.Main = a.Login == c.Main
		return nil
	})
	if err != nil {
		return api.GitHubSignIn{}, err
	}
	if out.Linked, err = s.linkProjects(ctx, out.Login, token); err != nil {
		return out, err
	}
	which, err := s.usesGitHub(out.Login)
	if err != nil {
		return out, err
	}
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, which)
	return out, nil
}

// gitLine is a name safe for one line of git's config.
func gitLine(v string) string { return strings.Join(strings.Fields(v), " ") }

// linkProjects links every project without an account whose repository login's
// account can push to, and returns them.
func (s *Server) linkProjects(ctx context.Context, login, token string) ([]string, error) {
	links, err := s.store.projectAccounts()
	if err != nil {
		return nil, err
	}
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		linked = []string{}
		sem    = make(chan struct{}, 8)
	)
	for project, has := range links {
		repo, ok := githubRepo(project)
		if has != "" || !ok {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			access, err := githubRepoAccess(ctx, token, repo)
			if err != nil {
				log.Printf("github: can %s push to %s: %v", login, repo, err)
			}
			if access != accessPush {
				return
			}
			if done, err := s.linkProject(project, login); err != nil {
				log.Printf("github: link %s to %s: %v", project, login, err)
			} else if done {
				mu.Lock()
				linked = append(linked, project)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.Sort(linked)
	return linked, nil
}

// linkProject links a project that has no account to login, if it's still signed in.
func (s *Server) linkProject(project, login string) (bool, error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	c, err := s.githubAccounts()
	if err != nil || c.find(login) == nil {
		return false, err
	}
	return s.store.linkProject(project, login)
}

// accountSees refuses an account ("" for none) that can't see a project's
// repository. One GitHub can't be asked about is let through.
func (s *Server) accountSees(ctx context.Context, project, login string) error {
	repo, ok := githubRepo(project)
	if strings.TrimSpace(login) == "" || !ok {
		return nil
	}
	c, err := s.githubAccounts()
	if err != nil {
		return err
	}
	a, err := c.named(login)
	if err != nil {
		return err
	}
	if access, err := githubRepoAccess(ctx, a.Secret.Real, repo); err == nil && access == accessNone {
		return rpc.Errorf(rpc.Invalid, "the GitHub account %s can't see %s", a.Login, project)
	}
	return nil
}

// setProjectGitHub links a project to an account that can see its repository
// ("" for none) and switches its running boxes to it.
func (s *Server) setProjectGitHub(ctx context.Context, project, login string) (api.Project, error) {
	if err := s.accountSees(ctx, project, login); err != nil {
		return api.Project{}, err
	}
	return s.useGitHub(ctx, project, login)
}

// useGitHub is setProjectGitHub for an account already checked.
func (s *Server) useGitHub(ctx context.Context, project, login string) (api.Project, error) {
	err := func() error {
		// So the account can't be removed in between.
		s.keysMu.Lock()
		defer s.keysMu.Unlock()
		if login = strings.TrimSpace(login); login != "" {
			c, err := s.githubAccounts()
			if err != nil {
				return err
			}
			a, err := c.named(login)
			if err != nil {
				return err
			}
			login = a.Login
		}
		return s.store.setProjectGitHub(project, login)
	}()
	if err != nil {
		return api.Project{}, err
	}
	// The old account's login stops working before the new one is written.
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, func(b api.Box) bool { return b.Project == project })
	return s.project(project)
}

func (s *Server) projectGitHub(ctx context.Context, p api.ProjectParams, _ *rpc.Out) (any, error) {
	return s.setProjectGitHub(ctx, s.resolveProjectRef(p.Project), p.GitHub)
}

func (s *Server) githubList(_ context.Context, _ api.GitHubParams, _ *rpc.Out) (any, error) {
	return s.listGitHub()
}

func (s *Server) listGitHub() (api.GitHubAccounts, error) {
	c, err := s.githubAccounts()
	if err != nil {
		return api.GitHubAccounts{}, err
	}
	out := api.GitHubAccounts{Main: c.Main, Accounts: []api.GitHubAccount{}}
	for _, a := range c.Accounts {
		a.Main = a.Login == c.Main
		out.Accounts = append(out.Accounts, a.GitHubAccount)
	}
	return out, nil
}

func (s *Server) githubAdd(ctx context.Context, p api.GitHubParams, _ *rpc.Out) (any, error) {
	return s.addGitHubAccount(ctx, p.Token)
}

// githubUpdate edits an account's commit name and email, and the credential
// profile its projects take.
func (s *Server) githubUpdate(ctx context.Context, p api.GitHubParams, _ *rpc.Out) (any, error) {
	if err := validGitIdentity(p.GitName, p.GitEmail); err != nil {
		return nil, err
	}
	for _, v := range []*string{p.GitName, p.GitEmail} {
		if v != nil && strings.TrimSpace(*v) == "" {
			return nil, rpc.Errorf(rpc.Invalid, "a GitHub account's commits need a name and an email")
		}
	}
	var out api.GitHubAccount
	err := s.changeGitHub(func(c *githubAccounts) error {
		a, err := c.named(p.Login)
		if err != nil {
			return err
		}
		if p.GitName != nil {
			a.GitName = strings.TrimSpace(*p.GitName)
		}
		if p.GitEmail != nil {
			a.GitEmail = strings.TrimSpace(*p.GitEmail)
		}
		if p.Profile != nil {
			if a.Profile = strings.TrimSpace(*p.Profile); a.Profile != "" {
				if _, err := s.resolveProfile(a.Profile); err != nil {
					return err
				}
			}
		}
		out = a.GitHubAccount
		out.Main = a.Login == c.Main
		return nil
	})
	if err != nil {
		return nil, err
	}
	if p.GitName != nil || p.GitEmail != nil {
		which, err := s.usesGitHub(out.Login)
		if err != nil {
			return nil, err
		}
		s.pushGitHub(ctx, which)
	}
	return out, nil
}

// githubMain chooses the main account, which boxes without a project use.
func (s *Server) githubMain(ctx context.Context, p api.GitHubParams, _ *rpc.Out) (any, error) {
	err := s.changeGitHub(func(c *githubAccounts) error {
		a, err := c.named(p.Login)
		if err == nil {
			c.Main = a.Login
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, func(b api.Box) bool { return b.Project == "" })
	return s.listGitHub()
}

// githubRm signs out of an account. One that projects use stays, and so does the
// main one while there are others.
func (s *Server) githubRm(ctx context.Context, p api.GitHubParams, _ *rpc.Out) (any, error) {
	err := s.changeGitHub(func(c *githubAccounts) error {
		a, err := c.named(p.Login)
		if err != nil {
			return err
		}
		login := a.Login
		links, err := s.store.projectAccounts()
		if err != nil {
			return err
		}
		var users []string
		for project, l := range links {
			if l == login {
				users = append(users, project)
			}
		}
		if len(users) > 0 {
			slices.Sort(users)
			return rpc.Errorf(rpc.Conflict, "the GitHub account %s is used by %s; give them another first (hutch project github <account> --project <project>)", login, strings.Join(users, ", "))
		}
		if login == c.Main && len(c.Accounts) > 1 {
			return rpc.Errorf(rpc.Conflict, "%s is the main GitHub account; make another the main one first (hutch github main <account>)", login)
		}
		c.Accounts = slices.DeleteFunc(c.Accounts, func(a githubAccount) bool { return a.Login == login })
		if len(c.Accounts) == 0 {
			c.Main = ""
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, func(b api.Box) bool { return b.Project == "" })
	return nil, nil
}

// --- /v1 ---

func (s *Server) registerGitHubRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/github/oauth", s.withMachineAuth("admin", s.httpGitHubOAuth))
	mux.HandleFunc("GET /v1/github/accounts", s.withMachineAuth("admin", s.httpGitHubList))
	mux.HandleFunc("POST /v1/github/accounts", s.withMachineAuth("admin", s.httpGitHubAdd))
	mux.HandleFunc("PATCH /v1/github/accounts/{login}", s.withMachineAuth("admin", s.httpGitHubUpdate))
	mux.HandleFunc("DELETE /v1/github/accounts/{login}", s.withMachineAuth("admin", s.httpGitHubRm))
	mux.HandleFunc("POST /v1/github/accounts/{login}/main", s.withMachineAuth("admin", s.httpGitHubMain))
	mux.HandleFunc("GET /v1/projects/github", s.withMachineAuth("admin", s.httpProjectGitHubList))
	mux.HandleFunc("PUT /v1/projects/github", s.withMachineAuth("admin", s.httpProjectGitHub))
}

func (s *Server) httpGitHubOAuth(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	s.serveOAuthStart(w, r, api.AuthOAuthStartParams{Adapter: "gh"})
}

func (s *Server) httpGitHubList(w http.ResponseWriter, _ *http.Request, _ *api.APIToken) {
	res, err := s.listGitHub()
	writeResult(w, http.StatusOK, res, err)
}

type githubAddHTTPRequest struct {
	Token string `json:"token" doc:"A GitHub token; its account is whoever GitHub says it belongs to. POST /v1/github/oauth signs in with a code instead."`
}

func (s *Server) httpGitHubAdd(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[githubAddHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.addGitHubAccount(r.Context(), p.Token)
	writeResult(w, http.StatusCreated, res, err)
}

// githubUpdateHTTPRequest is a PATCH of an account: the fields it names change.
type githubUpdateHTTPRequest struct {
	GitName  *string `json:"git_name,omitempty" doc:"Author name of commits in its boxes"`
	GitEmail *string `json:"git_email,omitempty" doc:"Author email of commits in its boxes"`
	Profile  *string `json:"profile,omitempty" doc:"Credential profile its projects take when they name none; empty is the default profile"`
}

func (s *Server) httpGitHubUpdate(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[githubUpdateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.githubUpdate(r.Context(), api.GitHubParams{Login: r.PathValue("login"), GitName: p.GitName, GitEmail: p.GitEmail, Profile: p.Profile}, nil)
	writeResult(w, http.StatusOK, res, err)
}

type githubRemovedHTTPResponse struct {
	Removed string `json:"removed"`
}

func (s *Server) httpGitHubRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	login := r.PathValue("login")
	_, err := s.githubRm(r.Context(), api.GitHubParams{Login: login}, nil)
	writeResult(w, http.StatusOK, githubRemovedHTTPResponse{Removed: login}, err)
}

func (s *Server) httpGitHubMain(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.githubMain(r.Context(), api.GitHubParams{Login: r.PathValue("login")}, nil)
	writeResult(w, http.StatusOK, res, err)
}

type projectGitHubHTTPRequest struct {
	Project string `json:"project" doc:"Project ID or slug"`
	GitHub  string `json:"github" doc:"Username of the GitHub account its boxes use; empty is none"`
}

type projectGitHubAccount struct {
	Login  string     `json:"login"`
	Main   bool       `json:"main,omitempty"`
	Access repoAccess `json:"access" doc:"What it can do with the project's repository: push, read, none (it can't see it), or unknown (GitHub couldn't be asked)"`
}

type projectGitHubHTTPResponse struct {
	Accounts []projectGitHubAccount `json:"accounts"`
}

// httpProjectGitHubList lists every account with what it can do with a
// project's repository, so a client offers only those that can see it.
func (s *Server) httpProjectGitHubList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	proj, err := s.store.project(s.resolveProjectRef(r.URL.Query().Get("id")))
	if err != nil {
		writeErr(w, err)
		return
	}
	c, err := s.githubAccounts()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := projectGitHubHTTPResponse{Accounts: make([]projectGitHubAccount, len(c.Accounts))}
	repo, ok := githubRepo(proj.ID)
	var wg sync.WaitGroup
	for i, a := range c.Accounts {
		out.Accounts[i] = projectGitHubAccount{Login: a.Login, Main: a.Login == c.Main, Access: accessUnknown}
		if !ok {
			continue
		}
		wg.Go(func() {
			if access, err := githubRepoAccess(r.Context(), a.Secret.Real, repo); err == nil {
				out.Accounts[i].Access = access
			}
		})
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) httpProjectGitHub(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[projectGitHubHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.setProjectGitHub(r.Context(), s.resolveProjectRef(p.Project), p.GitHub)
	writeResult(w, http.StatusOK, res, err)
}

func writeResult(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, status, v)
}

// repos is every repository an account's login lists, the latest pushed first.
func (a githubAccount) repos(ctx context.Context) ([]httpGitRepo, error) {
	var out []httpGitRepo
	for page := 1; page <= 2; page++ {
		var got []struct {
			httpGitRepo
			ID    json.RawMessage `json:"id"` // GitHub's number, not ours
			Owner struct {
				Login string `json:"login"`
			} `json:"owner"`
		}
		path := fmt.Sprintf("/user/repos?sort=pushed&direction=desc&per_page=100&affiliation=owner,collaborator,organization_member&page=%d", page)
		if _, _, err := githubGet(ctx, a.Secret.Real, path, &got); err != nil {
			return out, err
		}
		for _, g := range got {
			if g.FullName == "" {
				continue
			}
			r := g.httpGitRepo
			r.ID, r.Owner, r.Account = "github.com/"+g.FullName, g.Owner.Login, a.Login
			out = append(out, r)
		}
		if len(got) < 100 {
			break
		}
	}
	return out, nil
}

// httpProjectRepos lists every account's repositories in one list. One that two
// accounts can see is there twice, once for each.
func (s *Server) httpProjectRepos(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	c, err := s.githubAccounts()
	if err != nil {
		writeErr(w, err)
		return
	}
	existing := map[string]bool{}
	if ids, err := s.store.projects(); err == nil {
		for _, id := range ids {
			existing[strings.ToLower(id)] = true
		}
	}
	lists, errs := make([][]httpGitRepo, len(c.Accounts)), make([]string, len(c.Accounts))
	var wg sync.WaitGroup
	for i, a := range c.Accounts {
		wg.Go(func() {
			var err error
			if lists[i], err = a.repos(r.Context()); err != nil {
				errs[i] = a.Login + ": " + err.Error()
			}
		})
	}
	wg.Wait()
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	out := httpGitReposResp{Connected: len(c.Accounts) > 0, Repos: []httpGitRepo{}}
	for _, repo := range slices.Concat(lists...) {
		if q != "" && !strings.Contains(strings.ToLower(repo.FullName), q) && !strings.Contains(strings.ToLower(repo.Description), q) {
			continue
		}
		repo.Registered = existing[strings.ToLower(repo.ID)]
		out.Repos = append(out.Repos, repo)
	}
	slices.SortStableFunc(out.Repos, func(a, b httpGitRepo) int { return strings.Compare(b.PushedAt, a.PushedAt) })
	out.Error = strings.Join(slices.DeleteFunc(errs, func(e string) bool { return e == "" }), "; ")
	writeJSON(w, http.StatusOK, out)
}

type projectRecipeHTTPResponse struct {
	Checked bool     `json:"checked" doc:"Whether GitHub could be asked; without it, files says nothing"`
	Files   []string `json:"files" doc:"The recipe files in .hutch/, such as Dockerfile and on-create.sh; empty when the repository has no recipe"`
	Note    string   `json:"note,omitempty" doc:"Why it wasn't checked"`
}

// httpProjectRecipe says which recipe files a repository has, so a project
// without any can be set up in a template box rather than built from nothing.
func (s *Server) httpProjectRecipe(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	id, err := normalizeProjectRepo(q.Get("repo"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	files, err := s.recipeOnGitHub(r.Context(), id, strings.TrimSpace(q.Get("ref")), strings.TrimSpace(q.Get("github")))
	out := projectRecipeHTTPResponse{Checked: err == nil, Files: files}
	if err != nil {
		out.Files, out.Note = []string{}, err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

// recipeOnGitHub lists the recipe files in a repository's .hutch/ at ref. It
// asks as reachRepo says: GitHub answers 404 for a repository the account can't
// see, a ref that isn't there and a missing .hutch/ alike, so the first two are
// ruled out before.
func (s *Server) recipeOnGitHub(ctx context.Context, project, ref, login string) ([]string, error) {
	r, err := s.reachRepo(ctx, project, login)
	if err != nil {
		return nil, err
	}
	token, path := r.account.Secret.Real, r.path
	query := ""
	if ref != "" {
		var commit struct{}
		switch status, _, err := githubGet(ctx, token, path+"/commits/"+url.PathEscape(ref), &commit); {
		case status == http.StatusNotFound || status == http.StatusUnprocessableEntity:
			return nil, fmt.Errorf("the repository has no branch, tag or commit %q", ref)
		case err != nil:
			return nil, err
		}
		query = "?ref=" + url.QueryEscape(ref)
	}
	var entries []struct {
		Name string `json:"name"`
	}
	files := []string{}
	status, _, err := githubGet(ctx, token, path+"/contents/.hutch"+query, &entries)
	if status == http.StatusNotFound {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if slices.Contains(recipeFiles, e.Name) {
			files = append(files, e.Name)
		}
	}
	return files, nil
}
