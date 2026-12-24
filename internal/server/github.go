package server

import (
	"bytes"
	"cmp"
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
// its environments take. An environment is linked to one account. A box's account is
// looked up from its environment each time, the main one without an environment, and is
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

// forBox is the account a box of environment uses: the one the environment is linked
// to, or the main one without an environment. nil is none.
func (c *githubAccounts) forBox(environment string, links map[string]string) *githubAccount {
	if environment == "" {
		return c.find(c.Main)
	}
	return c.find(links[environment])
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

// environmentAccount is the account an environment's boxes use, nil for none.
func (s *Server) environmentAccount(environment string) (*githubAccount, error) {
	c, err := s.githubAccounts()
	if err != nil {
		return nil, err
	}
	links, err := s.store.environmentAccounts()
	if err != nil {
		return nil, err
	}
	return c.forBox(environment, links), nil
}

// environmentLogin names the account whose login an environment's box granted creds
// gets, "" for none.
func (s *Server) environmentLogin(environment string, creds []string) (string, error) {
	a, err := s.environmentAccount(environment)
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
	a, err := s.environmentAccount(b.Environment)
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
	links, err := s.store.environmentAccounts()
	if err != nil {
		return err
	}
	for _, a := range c.Accounts {
		t.Logins = append(t.Logins, keys.Login{Name: a.loginName(), Adapter: a.grant(), Hosts: set[githubAdapter].Hosts, Secrets: []keys.Secret{a.Secret}})
	}
	for _, b := range boxes {
		if a := c.forBox(b.Environment, links); a != nil && grantsGitHub(t.Grants[b.ID]) {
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

// githubMarkScript prints the account githubScript last gave a box.
const githubMarkScript = `git config --global --get hutch.github || :`

// githubMark is the GitHub account and identity box has from Hutch.
func (s *Server) githubMark(ctx context.Context, w *workerConn, box string) (string, error) {
	var out bytes.Buffer
	if err := s.run(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-c", githubMarkScript}}, &out, io.Discard); err != nil {
		return "", fmt.Errorf("read the GitHub account of %s: %w", box, err)
	}
	return strings.TrimSpace(out.String()), nil
}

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
	if s.isolatedBox(box) {
		name, email = "", ""
	}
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
	links, err := s.store.environmentAccounts()
	if err != nil {
		return nil, err
	}
	return func(b api.Box) bool {
		a := c.forBox(b.Environment, links)
		return a != nil && a.Login == login
	}, nil
}

// githubGet asks GitHub for path as token and decodes its answer into v. status
// is 0 when GitHub couldn't be reached.
func githubGet(ctx context.Context, token, path string, v any) (status int, header http.Header, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(githubAPIBase, "/")+path, nil)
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
		return resp.StatusCode, resp.Header, fmt.Errorf("GitHub answered %s", resp.Status)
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

// githubRepo is a repository's owner/name on GitHub; ok is false for other hosts.
func githubRepo(repo string) (name string, ok bool) {
	return strings.CutPrefix(repo, "github.com/")
}

// githubReposOf is the GitHub repositories of repos, the root one first.
func githubReposOf(repos []api.EnvironmentRepo) (names []string, rooted bool) {
	for _, r := range cloneOrder(repos) {
		if name, ok := githubRepo(r.Repo); ok {
			names = append(names, name)
			rooted = rooted || r.Path == api.RootPath
		}
	}
	return names, rooted
}

// accountAccess is what token can do with all of names: what it can with the
// first of them, when rooted, as long as it sees the rest; else the least of
// what it can with each. accessNone is that it can't see one of them.
func accountAccess(ctx context.Context, token string, names []string, rooted bool) (repoAccess, error) {
	all, unknown := accessPush, error(nil)
	for i, name := range names {
		access, err := githubRepoAccess(ctx, token, name)
		switch {
		case access == accessNone && err == nil:
			return accessNone, nil
		case err != nil || access == accessUnknown:
			all, unknown = accessUnknown, cmp.Or(err, unknown, errors.New("GitHub couldn't be asked"))
		case access == accessRead && all == accessPush && (!rooted || i == 0):
			all = accessRead
		}
	}
	return all, unknown
}

// accountForRepo picks the account a new environment is linked to: one that can push
// to its root repository and see the others, the main one first. Without one,
// an environment of several GitHub repositories takes one that sees them all.
// note says which, or why none.
func (s *Server) accountForRepo(ctx context.Context, repos []api.EnvironmentRepo) (login, note string, err error) {
	names, rooted := githubReposOf(repos)
	if len(names) == 0 {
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
	var failed, reader string
	for _, a := range accounts {
		access, err := accountAccess(ctx, a.Secret.Real, names, rooted)
		if err != nil {
			failed += fmt.Sprintf("; %s couldn't be checked: %v", a.Login, err)
		}
		switch {
		case access == accessPush:
			return a.Login, fmt.Sprintf("linked to the GitHub account %s, which can push to it%s", a.Login, failed), nil
		case access == accessRead && reader == "":
			reader = a.Login
		}
	}
	if reader != "" && (len(names) > 1 || !rooted) {
		return reader, fmt.Sprintf("linked to the GitHub account %s, which can see its repositories%s", reader, failed), nil
	}
	return "", fmt.Sprintf("no signed-in GitHub account can push to it, so its boxes get no GitHub login%s; choose one with hutch env github <account>", failed), nil
}

// addGitHubAccount signs in to the account token belongs to, or replaces its
// login, and links the environments without an account that it can push to.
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
	if out.Linked, err = s.linkEnvironments(ctx, out.Login, token); err != nil {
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

// linkEnvironments links every environment without an account whose root
// repository login's account can push to and whose others it sees, and returns
// them.
func (s *Server) linkEnvironments(ctx context.Context, login, token string) ([]string, error) {
	links, err := s.store.environmentAccounts()
	if err != nil {
		return nil, err
	}
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		linked = []string{}
		sem    = make(chan struct{}, 8)
	)
	for environment, has := range links {
		if has != "" {
			continue
		}
		e, err := s.store.environment(environment)
		if err != nil {
			return nil, err
		}
		names, rooted := githubReposOf(e.Repos)
		if len(names) == 0 || e.Isolated {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			access, err := accountAccess(ctx, token, names, rooted)
			if err != nil {
				log.Printf("github: can %s push to %s: %v", login, strings.Join(names, ", "), err)
			}
			if access != accessPush {
				return
			}
			if done, err := s.linkEnvironment(environment, login); err != nil {
				log.Printf("github: link %s to %s: %v", environment, login, err)
			} else if done {
				mu.Lock()
				linked = append(linked, s.environmentSlug(environment))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.Sort(linked)
	return linked, nil
}

// linkEnvironment links an environment that has no account to login, if it's still signed in.
func (s *Server) linkEnvironment(environment, login string) (bool, error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	c, err := s.githubAccounts()
	if err != nil || c.find(login) == nil {
		return false, err
	}
	return s.store.linkEnvironment(environment, login)
}

// accountSees refuses an account ("" for none) that can't see every one of an
// environment's repositories. One GitHub can't be asked about is let through.
func (s *Server) accountSees(ctx context.Context, repos []api.EnvironmentRepo, login string) error {
	names, _ := githubReposOf(repos)
	if strings.TrimSpace(login) == "" || len(names) == 0 {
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
	for _, name := range names {
		if access, err := githubRepoAccess(ctx, a.Secret.Real, name); err == nil && access == accessNone {
			return rpc.Errorf(rpc.Invalid, "the GitHub account %s can't see github.com/%s", a.Login, name)
		}
	}
	return nil
}

// setEnvironmentGitHub links an environment to an account that can see its repository
// ("" for none) and switches its running boxes to it.
func (s *Server) setEnvironmentGitHub(ctx context.Context, environment, login string) (api.Environment, error) {
	e, err := s.store.environment(environment)
	if err != nil {
		return api.Environment{}, err
	}
	if err := s.accountSees(ctx, e.Repos, login); err != nil {
		return api.Environment{}, err
	}
	return s.useGitHub(ctx, environment, login)
}

// useGitHub is setEnvironmentGitHub for an account already checked.
func (s *Server) useGitHub(ctx context.Context, environment, login string) (api.Environment, error) {
	err := func() error {
		// So the account can't be removed in between.
		s.keysMu.Lock()
		defer s.keysMu.Unlock()
		if login = strings.TrimSpace(login); login != "" {
			if s.isolatedEnvironment(environment) {
				return errIsolatedAccounts
			}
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
		return s.store.setEnvironmentGitHub(environment, login)
	}()
	if err != nil {
		return api.Environment{}, err
	}
	// The old account's login stops working before the new one is written.
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, func(b api.Box) bool { return b.Environment == environment })
	return s.environment(environment)
}

func (s *Server) environmentGitHub(ctx context.Context, p api.EnvironmentParams, _ *rpc.Out) (any, error) {
	id, err := s.resolveEnvironmentRef(p.Environment)
	if err != nil {
		return nil, err
	}
	return s.setEnvironmentGitHub(ctx, id, p.GitHub)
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
// profile its environments take.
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

// githubMain chooses the main account, which boxes without an environment use.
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
	s.pushGitHub(ctx, func(b api.Box) bool { return b.Environment == "" })
	return s.listGitHub()
}

// githubRm signs out of an account. One that environments use stays, and so does the
// main one while there are others.
func (s *Server) githubRm(ctx context.Context, p api.GitHubParams, _ *rpc.Out) (any, error) {
	err := s.changeGitHub(func(c *githubAccounts) error {
		a, err := c.named(p.Login)
		if err != nil {
			return err
		}
		login := a.Login
		links, err := s.store.environmentAccounts()
		if err != nil {
			return err
		}
		var users []string
		for environment, l := range links {
			if l == login {
				users = append(users, s.environmentSlug(environment))
			}
		}
		if len(users) > 0 {
			slices.Sort(users)
			return rpc.Errorf(rpc.Conflict, "the GitHub account %s is used by %s; give them another first (hutch env github <account> --env <environment>)", login, strings.Join(users, ", "))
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
	s.pushGitHub(ctx, func(b api.Box) bool { return b.Environment == "" })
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
	mux.HandleFunc("GET /v1/github/repos", s.withMachineAuth("boxes:read", s.httpGitHubRepos))
	mux.HandleFunc("GET /v1/github/branches", s.withMachineAuth("boxes:read", s.httpGitHubBranches))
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
	Profile  *string `json:"profile,omitempty" doc:"Credential profile its environments take when they name none; empty is the default profile"`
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

type environmentGitHubAccount struct {
	Login  string     `json:"login"`
	Main   bool       `json:"main,omitempty"`
	Access repoAccess `json:"access" doc:"What it can do with the environment's repository: push, read, none (it can't see it), or unknown (GitHub couldn't be asked)"`
}

type environmentGitHubHTTPResponse struct {
	Accounts []environmentGitHubAccount `json:"accounts"`
}

// httpEnvironmentGitHubList lists every account with what it can do with a
// environment's repository, so a client offers only those that can see it.
func (s *Server) httpEnvironmentGitHubList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	environment, err := s.lookupEnvironment(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	c, err := s.githubAccounts()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := environmentGitHubHTTPResponse{Accounts: make([]environmentGitHubAccount, len(c.Accounts))}
	names, rooted := githubReposOf(environment.Repos)
	var wg sync.WaitGroup
	for i, a := range c.Accounts {
		out.Accounts[i] = environmentGitHubAccount{Login: a.Login, Main: a.Login == c.Main, Access: accessUnknown}
		if len(names) == 0 {
			continue
		}
		wg.Go(func() {
			if access, err := accountAccess(r.Context(), a.Secret.Real, names, rooted); err == nil {
				out.Accounts[i].Access = access
			}
		})
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, out)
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

// httpGitHubRepos lists every account's repositories in one list. One that two
// accounts can see is there twice, once for each.
func (s *Server) httpGitHubRepos(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	c, err := s.githubAccounts()
	if err != nil {
		writeErr(w, err)
		return
	}
	users, roots, err := s.store.repoUsers()
	if err != nil {
		writeErr(w, err)
		return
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
		repo.Registered = roots[strings.ToLower(repo.ID)]
		repo.UsedBy = users[strings.ToLower(repo.ID)]
		out.Repos = append(out.Repos, repo)
	}
	slices.SortStableFunc(out.Repos, func(a, b httpGitRepo) int { return strings.Compare(b.PushedAt, a.PushedAt) })
	out.Error = strings.Join(slices.DeleteFunc(errs, func(e string) bool { return e == "" }), "; ")
	writeJSON(w, http.StatusOK, out)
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
