package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// request resolves a key that an environment may only request: the environment gets what it
// asks for up to the user's own value plus what the user granted it.
func (c *Config) request(name string, k *Key) Setting {
	base := c.plain(name, k, User)
	pd := c.docs[Environment]
	if pd == nil {
		return base
	}
	req, ok := pd.values[name]
	if !ok {
		return base
	}
	var grant any
	if c.EnvironmentID != "" && c.docs[User] != nil {
		if g, ok := c.docs[User].values[FormatPath(append([]string{"grants", c.EnvironmentID}, req.path...))]; ok {
			grant = g.parsed
		}
	}
	s := Setting{Path: name, Key: k, Layer: Environment, Source: pd.Source, Requested: req.raw}
	switch k.Kind {
	case Enum:
		allowed := slices.Index(k.Enum, asString(base.Value))
		if grant != nil {
			allowed = max(allowed, slices.Index(k.Enum, grant.(string)))
		}
		if slices.Index(k.Enum, req.parsed.(string)) <= allowed {
			s.Raw, s.Value = req.raw, req.parsed
		} else {
			s.Raw, s.Value, s.Withheld = k.Enum[allowed], k.Enum[allowed], req.raw
		}
	case List:
		if k.Path == "network.domains" {
			c.requestDomains(&s, asList(base.Value), req.parsed.([]string), asList(grant))
			break
		}
		allowed := asList(base.Value)
		if grant != nil {
			allowed = append(slices.Clone(allowed), grant.([]string)...)
		}
		got, withheld := intersect(req.parsed.([]string), allowed)
		s.Raw, s.Value = anyList(got), got
		if len(withheld) > 0 {
			s.Withheld = anyList(withheld)
		}
	case String, Bool, Int, Duration, Size, Percent, Float, Cron:
		// Nothing to do for these.
	}
	return s
}

// requestDomains is request for network.domains. They're only held to the
// user's where the user restricts the network: to the list of an allowlist,
// plus what's granted. A domain under an allowed one is allowed.
func (c *Config) requestDomains(s *Setting, mine, asked, granted []string) {
	egress := exactKeys["network.egress"]
	mode := asString(c.plain(egress.Path, egress, User).Value)
	allowed := slices.Clone(granted)
	if mode == "allowlist" {
		allowed = append(allowed, mine...)
	}
	got, withheld := []string{}, []string{}
	for _, d := range asked {
		if mode == "open" || slices.ContainsFunc(allowed, func(a string) bool { return underDomain(d, a) }) {
			got = append(got, d)
		} else {
			withheld = append(withheld, d)
		}
	}
	s.Raw, s.Value = anyList(got), got
	// Under deny the domains aren't used, so there's nothing to ask about.
	if v, ok := c.docs[Environment].values[egress.Path]; ok {
		mode = asString(v.parsed)
	}
	if mode != "deny" && len(withheld) > 0 {
		s.Withheld = anyList(withheld)
	}
}

// underDomain reports whether every host domain d names, a domain covers: its
// own name and subdomains, "*." or not (keys.EgressPolicy.AllowsHost).
func underDomain(d, domain string) bool {
	name := func(s string) string {
		return strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "."), "*.")
	}
	d, domain = name(d), name(domain)
	return d == domain || strings.HasSuffix(d, "."+domain)
}

// intersect keeps the requested items that are allowed; "*" means every item.
func intersect(req, allowed []string) (got, withheld []string) {
	if slices.Contains(allowed, "*") {
		return req, nil
	}
	got = []string{}
	for _, r := range req {
		switch {
		case r == "*":
			for _, a := range allowed {
				if !slices.Contains(got, a) {
					got = append(got, a)
				}
			}
			withheld = append(withheld, r)
		case slices.Contains(allowed, r):
			if !slices.Contains(got, r) {
				got = append(got, r)
			}
		default:
			withheld = append(withheld, r)
		}
	}
	return got, withheld
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asList(v any) []string {
	l, _ := v.([]string)
	return l
}

func anyList(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

// Unsupported reports settings boxes can't start with: credentials that name a
// credential profile. A repository's config could then choose whose logins its
// boxes get; only you do, with the environment's profile or --profile.
func (c *Config) Unsupported() error {
	logins := c.List("credentials")
	for _, s := range c.Withheld() {
		if s.Key.Path == "credentials" {
			withheld, _ := s.Withheld.([]any)
			for _, v := range withheld {
				logins = append(logins, fmt.Sprint(v))
			}
		}
	}
	for _, l := range logins {
		if prof, login, ok := strings.Cut(l, ":"); ok {
			return fmt.Errorf("credentials: %q names a credential profile; list only the login (%q), and choose the profile with hutch env profile %s, or --profile for one box", l, login, prof)
		}
	}
	return nil
}

// Withheld lists the environment's requests that its grants don't cover.
func (c *Config) Withheld() []Setting {
	var out []Setting
	for _, k := range Keys {
		if k.Request {
			if s := c.request(k.Path, k); s.Withheld != nil {
				out = append(out, s)
			}
		}
	}
	return out
}

// Grant adds grants covering the given withheld requests to the user config text.
func (c *Config) Grant(userText []byte, withheld []Setting) ([]byte, error) {
	if c.EnvironmentID == "" {
		return nil, errors.New("no environment to grant to")
	}
	for _, s := range withheld {
		path := append([]string{"grants", c.EnvironmentID}, strings.Split(s.Key.Path, ".")...)
		raw := s.Requested
		if s.Key.Kind == List {
			merged := anyList(asList(c.grantValue(path)))
			for _, r := range raw.([]any) {
				if !slices.Contains(merged, r) {
					merged = append(merged, r)
				}
			}
			raw = merged
		}
		var err error
		if userText, err = Set(userText, path, raw); err != nil {
			return nil, err
		}
	}
	return userText, nil
}

func (c *Config) grantValue(path []string) any {
	if d := c.docs[User]; d != nil {
		if v, ok := d.values[FormatPath(path)]; ok {
			return v.parsed
		}
	}
	return nil
}

// Repo is the environment repository a command runs in.
type Repo struct {
	Root string
	// ID names the environment in grants: its origin remote without scheme, user, or
	// ".git", like "github.com/me/my-app", or "local:<root>" without a remote.
	ID string
}

// FindRepo walks up from dir to the root of a Git repository; nil if there is none.
func FindRepo(dir string) (*Repo, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return &Repo{Root: d, ID: environmentID(d)}, nil
		}
		if filepath.Dir(d) == d {
			return nil, nil
		}
	}
}

func environmentID(root string) string {
	out, err := exec.Command("git", "-C", root, "config", "--get", "remote.origin.url").Output()
	if url := strings.TrimSpace(string(out)); err == nil && url != "" {
		return NormalizeRemote(url)
	}
	return "local:" + root
}

// NormalizeRemote turns any form of a Git remote URL into host/path.
func NormalizeRemote(url string) string {
	if i := strings.Index(url, "://"); i >= 0 {
		url = url[i+3:]
	} else if i := strings.Index(url, ":"); i >= 0 && !strings.Contains(url[:i], "/") {
		url = url[:i] + "/" + url[i+1:] // scp-like: git@host:me/repo
	}
	if i := strings.Index(url, "@"); i >= 0 && i < strings.Index(url+"/", "/") {
		url = url[i+1:]
	}
	url = strings.TrimSuffix(strings.TrimSuffix(url, "/"), ".git")
	if host, rest, ok := strings.Cut(url, "/"); ok {
		return strings.ToLower(host) + "/" + rest
	}
	return strings.ToLower(url)
}
