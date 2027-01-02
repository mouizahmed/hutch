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

// A box's account is looked up each time: its environment's, or without an
// environment the one chosen for it, else the main one. The keys proxy's table
// grants a box that account's login and no other's.
const (
	// githubPart holds every account, so a change to them is one write.
	githubPart = "github/accounts"
	// In the credentials setting, which decides whether a box gets GitHub at all.
	githubAdapter = "gh"
	// What's chosen for a box that has no account; no account may have the name.
	noGitHub = "none"
)

// githubAPIBase is GitHub's REST API; tests point it at a fake.
var githubAPIBase = "https://api.github.com"

type githubAccount struct {
	api.GitHubAccount
	Secret keys.Secret `json:"secret"`
}

// The keys proxy's name for the account; its slash keeps it apart from a profile's grants.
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
	return nil, rpc.Errorf(rpc.NotFound, "no GitHub account %q is signed in", login)
}

// nil is none. b is as the store has it, with what was chosen for it.
func (c *githubAccounts) forBox(b api.Box, links map[string]string) *githubAccount {
	if b.Environment == "" {
		return c.find(cmp.Or(b.GitHub, c.Main))
	}
	return c.find(links[b.Environment])
}

// choose is what's recorded for a box given login, and the account that is, nil for
// none: "" follows the main account, and noGitHub is none.
func (c *githubAccounts) choose(login string) (choice string, a *githubAccount, err error) {
	switch login = strings.TrimSpace(login); {
	case login == "":
		return "", c.find(c.Main), nil
	case strings.EqualFold(login, noGitHub):
		return noGitHub, nil, nil
	}
	if a, err = c.named(login); err != nil {
		return "", nil, err
	}
	return a.Login, a, nil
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

func grantsGitHub(creds []string) bool {
	prof := keys.GrantProfile(creds)
	return prof != "" && granted(creds, profLogin(prof, githubAdapter))
}

func (s *Server) accountOf(b api.Box) (*githubAccount, error) {
	c, err := s.githubAccounts()
	if err != nil {
		return nil, err
	}
	links, err := s.store.environmentAccounts()
	if err != nil {
		return nil, err
	}
	return c.forBox(b, links), nil
}

// "" for none.
func (s *Server) environmentLogin(environment string, creds []string) (string, error) {
	a, err := s.accountOf(api.Box{Environment: environment})
	if a == nil || !grantsGitHub(creds) {
		return "", err
	}
	return a.Login, nil
}

func (s *Server) boxGitHub(box string) (*githubAccount, bool, error) {
	b, err := s.store.box(box)
	if err != nil {
		return nil, false, err
	}
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return nil, false, err
	}
	a, err := s.accountOf(b)
	return a, grantsGitHub(creds), err
}

// Each box's grants get only its own account's login. Called with keysMu.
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
		if a := c.forBox(b, links); a != nil && grantsGitHub(t.Grants[b.ID]) {
			t.Grants[b.ID] = append(t.Grants[b.ID], a.grant())
		}
	}
	return nil
}

// githubScript gives a box its account's login ($1, gh's hosts.yml holding a
// placeholder) and commit identity ($2, $3). Without a login it removes one
// Hutch wrote before, with git's credential helper, and leaves one made by hand
// in the box. The identity is written to a new box ($5), and to another when it
// changed: $4 is the account's, kept in git's config as hutch.github. So a name
// set by hand in a box lasts until then, and an account that's gone leaves none
// behind.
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
if [ -z "$1" ]; then
  [ -z "$had" ] || for host in github.com gist.github.com; do
    git config --global --unset-all "credential.https://$host.helper" '^$|gh auth git-credential|oauth_token' || :
  done
  exit 0
fi
git config --global --get-all credential.https://github.com.helper >/dev/null && exit 0
` + gitHubHelper

const githubMarkScript = `git config --global --get hutch.github || :`

func (s *Server) githubMark(ctx context.Context, w *workerConn, box string) (string, error) {
	var out bytes.Buffer
	if err := s.run(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-c", githubMarkScript}}, &out, io.Discard); err != nil {
		return "", fmt.Errorf("read the GitHub account of %s: %w", box, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// gh and git read both each time they run, so a running box switches at once.
// once. Writes to one box are ordered, so the last one has the latest account.
func (s *Server) writeGitHub(ctx context.Context, w *workerConn, box string, fresh, proxied bool) error {
	defer s.githubWrites.lock(box)()
	ctx = withoutWake(ctx, box)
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

func ghHosts(token, user string) string {
	return fmt.Sprintf("github.com:\n    oauth_token: %s\n    git_protocol: https\n    user: %s\n", token, user)
}

// Sleeping boxes get it when they wake (refreshCredentials); unreachable ones when their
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

func (s *Server) pushMissedGitHub(ctx context.Context, worker string) {
	s.pushGitHub(ctx, func(b api.Box) bool {
		_, missed := s.githubMissed.Load(b.ID)
		return missed && b.Worker == worker
	})
}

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
		a := c.forBox(b, links)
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

type repoAccess string

const (
	accessPush repoAccess = "push"
	accessRead repoAccess = "read"
	accessNone repoAccess = "none"
	// accessUnknown is when GitHub couldn't be asked.
	accessUnknown repoAccess = "unknown"
)

func githubRepoAccess(ctx context.Context, token, repo string) (repoAccess, error) {
	access, _, err := githubRepoInfo(ctx, token, repo)
	return access, err
}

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

func githubReposOf(repos []api.EnvironmentRepo) (names []string) {
	for _, r := range repos {
		if name, ok := githubRepo(r.Repo); ok {
			names = append(names, name)
		}
	}
	return names
}

// accountAccess is the least token can do with any of names, and the ones that's
// so of: accessUnknown for no names, or when GitHub can't be asked about one.
func accountAccess(ctx context.Context, token string, names []string) (least repoAccess, at []string) {
	rank := map[repoAccess]int{accessPush: 0, accessUnknown: 1, accessRead: 2, accessNone: 3}
	for i, n := range names {
		access, err := githubRepoAccess(ctx, token, n)
		if err != nil {
			access = accessUnknown
		}
		if i == 0 || rank[access] > rank[least] {
			least, at = access, nil
		}
		if access == least {
			at = append(at, n)
		}
	}
	return cmp.Or(least, accessUnknown), at
}

// accountSees refuses an account ("" for none) that can't see every one of an
// environment's repositories, naming those that can. One GitHub can't be asked
// about is let through. note says when it can't push to one.
func (s *Server) accountSees(ctx context.Context, repos []api.EnvironmentRepo, login string) (note string, err error) {
	names := githubReposOf(repos)
	if strings.TrimSpace(login) == "" {
		return "", nil
	}
	c, err := s.githubAccounts()
	if err != nil {
		return "", err
	}
	a, err := c.named(login)
	if err != nil {
		return "", err
	}
	access, at := accountAccess(ctx, a.Secret.Real, names)
	if access != accessNone && access != accessRead {
		return "", nil
	}
	var better []string
	for _, b := range c.Accounts {
		if got, _ := accountAccess(ctx, b.Secret.Real, names); b.Login != a.Login && (got == accessPush || got == accessRead && access == accessNone) {
			better = append(better, b.Login)
		}
	}
	others := strings.Join(better, " and ")
	if access == accessRead {
		note = fmt.Sprintf("%s can read github.com/%s but not push to it", a.Login, at[0])
		if others != "" {
			note += "; " + others + " can"
		}
		return note, nil
	}
	invite := fmt.Sprintf("invite %s to it on GitHub", a.Login)
	switch {
	case others != "":
		invite = fmt.Sprintf("but %s can: name that account instead, or %s", others, invite)
	case len(names) > 1:
		invite = "and no signed-in account can see every repository here: " + invite
	default:
		invite = "and no other signed-in account can: check its name, or " + invite
	}
	return "", rpc.Errorf(rpc.Invalid, "the GitHub account %s can't see github.com/%s, %s", a.Login, at[0], invite)
}

// The first one takes the environments made without an account.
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
	if strings.EqualFold(u.Login, noGitHub) {
		return api.GitHubSignIn{}, rpc.Errorf(rpc.Invalid, "the GitHub account %s can't be used here, where that name means no account", u.Login)
	}
	l, _, err := s.userLayerMeta()
	if err != nil {
		return api.GitHubSignIn{}, err
	}
	out, first := api.GitHubSignIn{Linked: []string{}}, false
	err = s.changeGitHub(func(c *githubAccounts) error {
		first = len(c.Accounts) == 0
		a := c.find(u.Login)
		if a == nil {
			a = &githubAccount{GitHubAccount: api.GitHubAccount{Login: u.Login, GitName: gitLine(u.Name), Created: time.Now().UTC(),
				GitEmail: fmt.Sprintf("%d+%s@users.noreply.github.com", u.ID, u.Login)}}
			if a.GitName == "" {
				a.GitName = u.Login
			}
			if first {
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
	if first {
		if out.Linked, err = s.linkEnvironments(ctx, out.Login); err != nil {
			return out, err
		}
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

func (s *Server) linkEnvironments(ctx context.Context, login string) ([]string, error) {
	links, err := s.store.environmentAccounts()
	if err != nil {
		return nil, err
	}
	linked := []string{}
	for environment, has := range links {
		e, err := s.store.environment(environment)
		if err != nil {
			return nil, err
		}
		if has != "" || e.Isolated {
			continue
		}
		if _, err := s.setEnvironmentGitHub(ctx, environment, login); err != nil {
			log.Printf("github: link %s to %s: %v", e.Slug, login, err)
			continue
		}
		linked = append(linked, e.Slug)
	}
	slices.Sort(linked)
	return linked, nil
}

// "" for none.
func (s *Server) setEnvironmentGitHub(ctx context.Context, environment, login string) (api.Environment, error) {
	e, err := s.store.environment(environment)
	if err != nil {
		return api.Environment{}, err
	}
	if _, err := s.accountSees(ctx, e.Repos, login); err != nil {
		return api.Environment{}, err
	}
	return s.useEnvironmentGitHub(ctx, environment, login)
}

func (s *Server) useEnvironmentGitHub(ctx context.Context, environment, login string) (api.Environment, error) {
	if err := s.useGitHub(ctx, func(c *githubAccounts) error {
		if login = strings.TrimSpace(login); login != "" {
			if s.isolatedEnvironment(environment) {
				return errIsolatedAccounts
			}
			a, err := c.named(login)
			if err != nil {
				return err
			}
			login = a.Login
		}
		return s.store.setEnvironmentGitHub(environment, login)
	}, func(b api.Box) bool { return b.Environment == environment }); err != nil {
		return api.Environment{}, err
	}
	return s.environment(environment)
}

func (s *Server) useBoxGitHub(ctx context.Context, id, login string) error {
	return s.useGitHub(ctx, func(c *githubAccounts) error {
		choice, _, err := c.choose(login)
		if err != nil {
			return err
		}
		return s.store.setBoxGitHub(id, choice)
	}, func(b api.Box) bool { return b.ID == id })
}

func (s *Server) useGitHub(ctx context.Context, set func(*githubAccounts) error, which func(api.Box) bool) error {
	err := func() error {
		// So the account can't be removed in between.
		s.keysMu.Lock()
		defer s.keysMu.Unlock()
		c, err := s.githubAccounts()
		if err != nil {
			return err
		}
		return set(c)
	}()
	if err != nil {
		return err
	}
	// The old account's login stops working before the new one is written.
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, which)
	return nil
}

func refuseGitHub(login, environment, source string) error {
	switch {
	case strings.TrimSpace(login) == "":
		return nil
	case environment != "":
		return rpc.Errorf(rpc.Invalid, "a box of an environment uses its environment's GitHub account: change it there, or leave github out")
	case source != "":
		return rpc.Errorf(rpc.Invalid, "a copy keeps its source's GitHub account: leave github out, and change the copy's once it's made")
	}
	return nil
}

// chooseGitHub is githubAccounts.choose for a box granted creds, by ctx's token.
func (s *Server) chooseGitHub(ctx context.Context, login string, creds []string) (choice string, a *githubAccount, err error) {
	c, err := s.githubAccounts()
	if err != nil {
		return "", nil, err
	}
	if choice, a, err = c.choose(login); err != nil || choice == "" || a == nil {
		return choice, a, err
	}
	if err := needLogins(ctx); err != nil {
		return "", nil, err
	}
	if !grantsGitHub(creds) {
		return "", nil, rpc.Errorf(rpc.Invalid, "the box isn't granted the gh login, which a GitHub account needs: its credentials, or the credentials setting, leave it out")
	}
	return choice, a, nil
}

// boxGitHubChoice is chooseGitHub for box id, and refuses a token that may not
// change its account, and a box that has none of its own.
func (s *Server) boxGitHubChoice(ctx context.Context, tok *api.APIToken, id, login string) (*githubAccount, error) {
	if len(tok.Boxes) > 0 {
		return nil, errBoxLimitedLogins
	}
	if err := needLogins(ctx); err != nil {
		return nil, err
	}
	b, err := s.store.box(id)
	if err != nil {
		return nil, err
	}
	if b.Environment != "" {
		return nil, rpc.Errorf(rpc.Invalid, "%s uses the GitHub account of its environment, %s: change it there", id, s.environmentSlug(b.Environment))
	}
	if _, err := s.settable(id, "GitHub account"); err != nil {
		return nil, err
	}
	creds, err := s.store.boxCredentials(id)
	if err != nil {
		return nil, err
	}
	if prof := keys.GrantProfile(creds); prof != "" {
		if err := s.allowProfile(ctx, prof); err != nil {
			return nil, err
		}
	}
	_, a, err := s.chooseGitHub(ctx, login, creds)
	return a, err
}

// checkBoxGitHub is boxGitHubChoice, and refuses an account that can't see a
// repository in the box. One asleep isn't woken to ask it which it has.
func (s *Server) checkBoxGitHub(ctx context.Context, tok *api.APIToken, id, login string) error {
	to, err := s.boxGitHubChoice(ctx, tok, id, login)
	if err != nil {
		return err
	}
	b, err := s.store.box(id)
	if err != nil || b.State != api.BoxRunning || to == nil {
		return err
	}
	w, err := s.worker(b.Worker)
	if err != nil {
		return err
	}
	_, err = s.boxAccountSees(ctx, w, id, to)
	return err
}

// boxAccountSees is accountSees of more for box id, and when to, nil for none, is
// another account than it has, of its own repositories too.
func (s *Server) boxAccountSees(ctx context.Context, w *workerConn, id string, to *githubAccount, more ...api.EnvironmentRepo) (note string, err error) {
	now, granted, err := s.boxGitHub(id)
	if err != nil || to == nil || !granted {
		return "", err
	}
	if now == nil || now.Login != to.Login {
		has, err := s.origins(ctx, w, id)
		if err != nil {
			return "", err
		}
		more = append(more, has...)
	}
	return s.accountSees(ctx, more, to.Login)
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

func (s *Server) githubUpdate(ctx context.Context, login string, p githubUpdateHTTPRequest) (api.GitHubAccount, error) {
	var out api.GitHubAccount
	if err := validGitIdentity(p.GitName, p.GitEmail); err != nil {
		return out, err
	}
	for _, v := range []*string{p.GitName, p.GitEmail} {
		if v != nil && strings.TrimSpace(*v) == "" {
			return out, rpc.Errorf(rpc.Invalid, "a GitHub account's commits need a name and an email")
		}
	}
	err := s.changeGitHub(func(c *githubAccounts) error {
		a, err := c.named(login)
		if err != nil {
			return err
		}
		if p.GitName != nil {
			a.GitName = strings.TrimSpace(*p.GitName)
		}
		if p.GitEmail != nil {
			a.GitEmail = strings.TrimSpace(*p.GitEmail)
		}
		out = a.GitHubAccount
		out.Main = a.Login == c.Main
		return nil
	})
	if err != nil {
		return out, err
	}
	if p.GitName != nil || p.GitEmail != nil {
		which, err := s.usesGitHub(out.Login)
		if err != nil {
			return out, err
		}
		s.pushGitHub(ctx, which)
	}
	return out, nil
}

func followsMain(b api.Box) bool { return b.Environment == "" && b.GitHub == "" }

func (s *Server) githubMain(ctx context.Context, login string) (api.GitHubAccounts, error) {
	err := s.changeGitHub(func(c *githubAccounts) error {
		a, err := c.named(login)
		if err == nil {
			c.Main = a.Login
		}
		return err
	})
	if err != nil {
		return api.GitHubAccounts{}, err
	}
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, followsMain)
	return s.listGitHub()
}

// An account that environments use or boxes were given stays, and so does the main one while there are others.
func (s *Server) githubRm(ctx context.Context, name string) error {
	err := s.changeGitHub(func(c *githubAccounts) error {
		a, err := c.named(name)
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
		slices.Sort(users)
		boxes, err := s.store.boxes()
		if err != nil {
			return err
		}
		for _, b := range boxes {
			if b.GitHub != login {
				continue
			}
			if b.Kind == api.BoxSnapshot {
				users = append(users, "snapshot "+b.ID)
			} else {
				users = append(users, "box "+b.ID)
			}
		}
		if len(users) > 0 {
			return rpc.Errorf(rpc.Conflict, "the GitHub account %s is used by %s; give those environments and boxes another account, or delete them, first", login, strings.Join(users, ", "))
		}
		if login == c.Main && len(c.Accounts) > 1 {
			return rpc.Errorf(rpc.Conflict, "%s is the main GitHub account; make another the main one first", login)
		}
		c.Accounts = slices.DeleteFunc(c.Accounts, func(a githubAccount) bool { return a.Login == login })
		if len(c.Accounts) == 0 {
			c.Main = ""
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.pushKeys(context.WithoutCancel(ctx), nil)
	s.pushGitHub(ctx, followsMain)
	return nil
}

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

type githubUpdateHTTPRequest struct {
	GitName  *string `json:"git_name,omitempty" doc:"Author name of commits in its boxes"`
	GitEmail *string `json:"git_email,omitempty" doc:"Author email of commits in its boxes"`
}

func (s *Server) httpGitHubUpdate(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[githubUpdateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.githubUpdate(r.Context(), r.PathValue("login"), p)
	writeResult(w, http.StatusOK, res, err)
}

type githubRemovedHTTPResponse struct {
	Removed string `json:"removed"`
}

func (s *Server) httpGitHubRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	login := r.PathValue("login")
	writeResult(w, http.StatusOK, githubRemovedHTTPResponse{Removed: login}, s.githubRm(r.Context(), login))
}

func (s *Server) httpGitHubMain(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.githubMain(r.Context(), r.PathValue("login"))
	writeResult(w, http.StatusOK, res, err)
}

type environmentGitHubAccount struct {
	Login  string     `json:"login"`
	Main   bool       `json:"main,omitempty"`
	Access repoAccess `json:"access" doc:"The least it can do with any of the environment's repositories: push, read, none (it can't see one), or unknown (GitHub couldn't be asked)"`
	Repos  []string   `json:"repos,omitempty" doc:"With read, the repositories it can't push to; with none, those it can't see. Each as owner/name"`
}

type environmentGitHubHTTPResponse struct {
	Accounts []environmentGitHubAccount `json:"accounts"`
}

// So a client offers only the accounts that can see the environment's repository.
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
	names := githubReposOf(environment.Repos)
	var wg sync.WaitGroup
	for i, a := range c.Accounts {
		out.Accounts[i] = environmentGitHubAccount{Login: a.Login, Main: a.Login == c.Main, Access: accessUnknown}
		if len(names) == 0 {
			continue
		}
		wg.Go(func() {
			access, at := accountAccess(r.Context(), a.Secret.Real, names)
			out.Accounts[i].Access = access
			if access == accessRead || access == accessNone {
				out.Accounts[i].Repos = at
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

func (a githubAccount) repos(ctx context.Context) ([]httpGitRepo, error) {
	var out []httpGitRepo
	for page := 1; page <= 2; page++ {
		var got []struct {
			httpGitRepo
			ID    json.RawMessage `json:"id"` // GitHub's number, not ours
			Owner struct {
				Login string `json:"login"`
			} `json:"owner"`
			Permissions struct {
				Push bool `json:"push"`
			} `json:"permissions"`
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
			r.ID, r.Owner, r.Account, r.CanPush = "github.com/"+g.FullName, g.Owner.Login, a.Login, g.Permissions.Push
			out = append(out, r)
		}
		if len(got) < 100 {
			break
		}
	}
	return out, nil
}

// A repository two accounts can see is listed twice, once for each.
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

type githubRepoAs struct {
	account githubAccount
	path    string // its path in GitHub's API
	branch  string // its default branch
}

func (s *Server) reachRepo(ctx context.Context, repo, login string) (githubRepoAs, error) {
	full, ok := githubRepo(repo)
	if !ok {
		return githubRepoAs{}, rpc.Errorf(rpc.Invalid, "%s isn't on github.com", repo)
	}
	c, err := s.githubAccounts()
	if err != nil {
		return githubRepoAs{}, err
	}
	a, err := c.named(cmp.Or(login, c.Main))
	if err != nil {
		return githubRepoAs{}, err
	}
	access, branch, err := githubRepoInfo(ctx, a.Secret.Real, full)
	if err != nil {
		return githubRepoAs{}, err
	}
	if access == accessNone {
		return githubRepoAs{}, rpc.Errorf(rpc.NotFound, "the GitHub account %s can't see %s", a.Login, repo)
	}
	owner, name, _ := strings.Cut(full, "/")
	return githubRepoAs{account: *a, branch: branch, path: "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)}, nil
}

type githubBranchesHTTPResponse struct {
	Default  string   `json:"default"`
	Branches []string `json:"branches" doc:"The default branch first, then the others by name; at most 500"`
	Tags     []string `json:"tags" doc:"At most 100"`
}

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
