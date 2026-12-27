// Package keys keeps agent and GitHub logins out of boxes. Boxes hold
// placeholders; the proxy swaps in the real values on the way out, toward the hosts
// each login is for, and handles the agents' token refreshes itself.
package keys

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Port is where the proxy listens in each box's network, at its gateway address.
// It's part of what a box's saved memory remembers, so it doesn't change.
const Port = 3128

// Gateway is a box's gateway address, the same in every box.
const Gateway = "169.254.0.21"

// CAPath is where a box keeps the machine's CA, which signs the proxy's certificates.
const CAPath = "/usr/local/share/ca-certificates/hutch.crt"

// Table is everything the proxy needs, from the server.
type Table struct {
	Logins []Login `json:"logins"`
	// Grants lists, per box, the logins it may use; "*" means all of them.
	Grants map[string][]string `json:"grants"`
	CACert []byte              `json:"ca_cert"`
	// CAKey and IdentitySeed are in the lead's own table only; a worker's proxy
	// has the lead sign with them.
	CAKey []byte `json:"ca_key,omitempty"`
	// Reuse: a refresh this soon after the last one is answered from it.
	Reuse time.Duration `json:"reuse"`
	// RefreshTimeout bounds a refresh upstream and storing its result, which
	// carry on when the box stops waiting.
	RefreshTimeout time.Duration `json:"refresh_timeout"`
	// Identity is opt-in by exact host.
	IdentitySeed  []byte   `json:"identity_seed,omitempty"`
	IdentityHosts []string `json:"identity_hosts,omitempty"`
	// IdentityRenew: a token from the lead is renewed this long before it expires.
	IdentityRenew time.Duration     `json:"identity_renew,omitempty"`
	Environments  map[string]string `json:"environments,omitempty"` // box → environment
}

// Login is a set of secrets and the hosts they're for: an adapter's login (Name
// is the adapter's), or one of its MCP servers' keys (Name is
// "<adapter>/mcp/<server>"). A box may use it if it's granted Adapter's logins.
type Login struct {
	Name    string   `json:"name"`
	Adapter string   `json:"adapter"`
	Hosts   []string `json:"hosts"`
	Secrets []Secret `json:"secrets"`
	// TokenURL is where the login refreshes its tokens (OAuth 2); empty for one
	// that doesn't.
	TokenURL string `json:"token_url,omitempty"`
	// RefreshGroup identifies projections of the same rotating OAuth tokens.
	RefreshGroup string `json:"refresh_group,omitempty"`
	// Headers are the request headers its placeholders are swapped in, besides
	// AuthHeaders: an MCP server's own key headers.
	Headers []string `json:"headers,omitempty"`
	// SetHeaders are set, on a request its placeholders were swapped in, in
	// place of the values the box sent: account details that go with its
	// tokens, like the ChatGPT account ID Codex sends beside its token. A box
	// holding another sign-in's files then still reaches the active one's
	// account.
	SetHeaders map[string]string `json:"set_headers,omitempty"`
	// ExactHost matches Hosts by exact hostname only (no subdomains), and
	// matches path prefixes on whole path segments. Used for MCP OAuth sign-ins
	// on shared hosts such as workers.dev.
	ExactHost bool `json:"exact_host,omitempty"`
	// Inject sets Authorization: Bearer <access_token> unconditionally on
	// matching requests, replacing any value the box sent, and skips the
	// usage-tracking body wrapper so SSE streams aren't buffered or parsed.
	Inject bool `json:"inject,omitempty"`
}

// AuthHeaders are the headers every login's placeholders are swapped in.
var AuthHeaders = []string{"Authorization", "X-Api-Key"}

// Refreshes reports whether the login refreshes its tokens through the proxy.
func (l Login) Refreshes() bool { return l.TokenURL != "" }

func (l Login) refreshName() string {
	if l.RefreshGroup != "" {
		return l.RefreshGroup
	}
	return l.Name
}

// refreshStoreName carries the view that owns the newly issued placeholders.
func (l Login) refreshStoreName() string {
	if l.RefreshGroup == "" {
		return l.Name
	}
	_, view, _ := strings.Cut(l.Name, ":")
	return l.RefreshGroup + ":" + view
}

// refreshSecret is the login's refresh token, if it has one.
func (l Login) refreshSecret() (Secret, bool) {
	for _, s := range l.Secrets {
		if s.Key == Norm("refresh_token") {
			return s, true
		}
	}
	return Secret{}, false
}

// ApplyChanges updates secrets with a refresh's changes. Every placeholder a
// secret had keeps standing for it, so copies boxes hold stay valid.
func ApplyChanges(secrets []Secret, changes []Change) []Secret {
	secrets = slices.Clone(secrets)
	for _, c := range changes {
		i := slices.IndexFunc(secrets, func(x Secret) bool { return x.Key == c.Key && x.Real == c.Old })
		if i < 0 {
			// An acknowledgement can be lost after a successful store. A retry
			// adds any missing alias, without duplicating or reverting a token.
			i = slices.IndexFunc(secrets, func(x Secret) bool { return x.Key == c.Key && x.Real == c.New })
		}
		if i < 0 {
			if slices.ContainsFunc(secrets, func(x Secret) bool { return x.Key == c.Key }) {
				continue // This change belongs to an older login or refresh.
			}
			secrets = append(secrets, Secret{Key: c.Key, Real: c.New, Placeholders: []string{c.Placeholder}})
			continue
		}
		sec := secrets[i]
		sec.Real = c.New
		if c.Placeholder != "" && !slices.Contains(sec.Placeholders, c.Placeholder) {
			sec.Placeholders = append([]string{c.Placeholder}, sec.Placeholders...)
		}
		secrets[i] = sec
	}
	return secrets
}

// Secret is one value in a login's files. Every placeholder it was ever given
// stands for its current real value; the first is the newest.
type Secret struct {
	Key          string   `json:"key"`
	Real         string   `json:"real"`
	Placeholders []string `json:"placeholders"`
}

// Change is a secret's new real value after a refresh, with the placeholder that
// now stands for it.
type Change struct {
	Key         string `json:"key"`
	Old         string `json:"old"`
	New         string `json:"new"`
	Placeholder string `json:"placeholder"`
}

// Norm is a key name as secrets are matched by it: accessToken, access_token
// and access-token are one key.
func Norm(key string) string {
	return strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(key))
}

func matchesHostMode(host, allowed string, exact bool) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	allowed = strings.TrimSuffix(strings.ToLower(allowed), ".")
	if exact {
		return host == allowed
	}
	return host == allowed || strings.HasSuffix(host, "."+allowed)
}

// splitTarget splits a hosts entry: host, then an optional :port (443 if none),
// then an optional path prefix, as in www.googleapis.com/oauth2/.
func splitTarget(target string) (host, port, prefix string) {
	if i := strings.IndexByte(target, '/'); i >= 0 {
		target, prefix = target[:i], target[i:]
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		host, port = target, "443"
	}
	return host, port, prefix
}

// ForTarget includes the HTTPS port in a login's boundary. Bare host declarations
// mean 443; a nonstandard port must be explicitly declared as host:port. A
// connection is for the login if any of its entries names the host, with or
// without a path; ForRequest then decides each request.
func (l Login) ForTarget(host, port string) bool {
	for _, target := range l.Hosts {
		allowed, wantPort, _ := splitTarget(target)
		if port == wantPort && matchesHostMode(host, allowed, l.ExactHost) {
			return true
		}
	}
	return false
}

// matchPrefix reports whether a request to host:port for path matches one of
// l's hosts entries, returning the longest matching prefix length. For ExactHost
// logins (MCP OAuth), prefixes match whole path segments (/mcp matches /mcp and
// /mcp/foo, not /mcp-other).
func (l Login) matchPrefix(host, port, path string) (bool, int) {
	matched, best := false, -1
	for _, target := range l.Hosts {
		allowed, wantPort, prefix := splitTarget(target)
		if port != wantPort || !matchesHostMode(host, allowed, l.ExactHost) {
			continue
		}
		if prefix == "" {
			if best < 0 {
				matched, best = true, 0
			}
			continue
		}
		if !plainPath(path) || !strings.HasPrefix(path, prefix) {
			continue
		}
		if l.ExactHost && !strings.HasSuffix(prefix, "/") && len(path) > len(prefix) && path[len(prefix)] != '/' {
			continue
		}
		if len(prefix) > best {
			matched, best = true, len(prefix)
		}
	}
	return matched, best
}

// ForRequest reports whether a request to host:port for path gets the login's
// secrets: an entry with a path prefix covers only paths under it, so a token
// for one API on a shared host doesn't reach the others. path is the request's
// escaped path; one with escapes, dot segments or doubled slashes matches no
// prefix, so it can't step out of one.
func (l Login) ForRequest(host, port, path string) bool {
	ok, _ := l.matchPrefix(host, port, path)
	return ok
}

// accessToken returns the login's real access token value, if present.
func (l Login) accessToken() string {
	for _, s := range l.Secrets {
		if s.Key == Norm("access_token") && s.Real != "" {
			return s.Real
		}
	}
	return ""
}

func plainPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "%\\") && !strings.Contains(p, "//") &&
		!strings.Contains(p+"/", "/./") && !strings.Contains(p+"/", "/../")
}

// Granted reports whether grants include a login's adapter. A box's grants
// name one credential profile: "work:claude" or "work:*" (every login in work).
// A login stored in a profile has its profile in Adapter ("work:claude",
// "work:provider/openrouter"); a login from the user layer, like an MCP
// server's key, has none and goes with the adapter in any profile.
func Granted(grants []string, adapter string) bool {
	ap, aname, profiled := strings.Cut(adapter, ":")
	for _, g := range grants {
		if g == adapter {
			return true
		}
		gp, gname, ok := strings.Cut(g, ":")
		if !ok {
			// An unqualified grant reaches only unprofiled logins.
			if !profiled && g == "*" {
				return true
			}
			continue
		}
		if profiled {
			if gp == ap && (gname == "*" || gname == aname) {
				return true
			}
			continue
		}
		if gname == "*" || gname == adapter {
			return true
		}
	}
	return false
}

// GrantProfile is the credential profile grants name, or "" for none.
func GrantProfile(grants []string) string {
	for _, g := range grants {
		if p, _, ok := strings.Cut(g, ":"); ok {
			return p
		}
	}
	return ""
}

const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func random(n int) string {
	b := make([]byte, max(n, 0))
	for i := range b {
		k, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alnum))))
		b[i] = alnum[k.Int64()]
	}
	return string(b)
}

// Placeholder makes a stand-in for a secret with its shape: a JWT keeps its
// header and claims under a fake signature, since clients read the claims; any
// other value keeps its prefix (sk-ant-oat01-, gho_) and length.
func Placeholder(real string) string {
	if IsJWT(real) {
		p := strings.Split(real, ".")
		return p[0] + "." + p[1] + ".hutch" + random(len(p[2])-5)
	}
	prefix := ""
	if i := strings.LastIndexAny(real[:min(len(real), 16)], "-_"); i >= 0 {
		prefix = real[:i+1]
	}
	return prefix + "hutch" + random(max(len(real)-len(prefix)-5, 16))
}

// IsPlaceholder reports whether a login's value is a [Placeholder].
func IsPlaceholder(v string) bool { return strings.Contains(v, "hutch") }

// IsJWT reports whether a value is a JWT, whose placeholder carries its claims.
func IsJWT(s string) bool {
	p := strings.Split(s, ".")
	if len(p) != 3 || len(p[2]) <= 5 {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(p[1])
	return err == nil && json.Valid(b)
}

// LooksSecret reports whether a configured value is a key rather than a setting:
// a token of at least 16 characters with no spaces, after an optional auth
// scheme ("Bearer …"), and not a path or URL.
func LooksSecret(v string) bool {
	for _, scheme := range []string{"Bearer ", "Basic ", "Token ", "token ", "bearer "} {
		v = strings.TrimPrefix(v, scheme)
	}
	if len(v) < 16 || strings.ContainsAny(v, " \t\n") || strings.ContainsAny(v[:1], "/~.") || strings.Contains(v, "://") {
		return false
	}
	return true
}

// Find returns the string values under any of keys, anywhere in a JSON or TOML
// file; in other files (gh's YAML), values on "key: value" lines.
func Find(path string, data []byte, keys []string) map[string]string {
	want := map[string]bool{}
	for _, k := range keys {
		want[Norm(k)] = true
	}
	found := map[string]string{}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if s, ok := x.(string); ok && s != "" && want[Norm(k)] {
					found[s] = Norm(k)
				}
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		case []map[string]any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	var doc any
	switch {
	case (strings.HasSuffix(path, ".json") || isJSONObject(data)) && json.Unmarshal(data, &doc) == nil:
		walk(doc)
	case strings.HasSuffix(path, ".toml"):
		var m map[string]any
		if _, err := toml.Decode(string(data), &m); err == nil {
			walk(m)
		}
	default:
		for _, m := range yamlLine.FindAllSubmatch(data, -1) {
			if want[Norm(string(m[1]))] {
				found[string(m[2])] = Norm(string(m[1]))
			}
		}
	}
	return found
}

var yamlLine = regexp.MustCompile(`(?m)^[ \t-]*([A-Za-z0-9_-]+):[ \t]*["']?([^\s"'#]+)`)

// Replace swaps every old value in data for its new one.
func Replace(data []byte, swaps map[string]string) []byte {
	var old []string
	for value := range swaps {
		if value != "" {
			old = append(old, value)
		}
	}
	sort.Slice(old, func(i, j int) bool {
		if len(old[i]) != len(old[j]) {
			return len(old[i]) > len(old[j])
		}
		return old[i] < old[j]
	})
	var pairs []string
	for _, value := range old {
		pairs = append(pairs, value, swaps[value])
	}
	return []byte(strings.NewReplacer(pairs...).Replace(string(data)))
}

func isJSONObject(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

// ReplaceFile substitutes decoded string values so escaped JSON/TOML tokens
// cannot escape replacement. Numbers and unrelated metadata retain their types.
func ReplaceFile(path string, data []byte, swaps map[string]string) ([]byte, error) {
	if len(swaps) == 0 {
		return bytes.Clone(data), nil
	}
	isJSON := strings.HasSuffix(path, ".json") || (!strings.HasSuffix(path, ".toml") && isJSONObject(data))
	var doc any
	switch {
	case isJSON:
		if !json.Valid(data) {
			return nil, fmt.Errorf("invalid JSON credential file")
		}
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		if err := d.Decode(&doc); err != nil {
			return nil, fmt.Errorf("invalid JSON credential file")
		}
	case strings.HasSuffix(path, ".toml"):
		var m map[string]any
		if _, err := toml.Decode(string(data), &m); err != nil {
			return nil, fmt.Errorf("invalid TOML credential file")
		}
		doc = m
	default:
		return Replace(data, swaps), nil
	}
	var walk func(any) any
	walk = func(value any) any {
		switch value := value.(type) {
		case string:
			return string(Replace([]byte(value), swaps))
		case map[string]any:
			for key, item := range value {
				value[key] = walk(item)
			}
		case []any:
			for i, item := range value {
				value[i] = walk(item)
			}
		case []map[string]any:
			for _, item := range value {
				walk(item)
			}
		}
		return value
	}
	doc = walk(doc)
	if isJSON {
		return json.Marshal(doc)
	}
	var out bytes.Buffer
	err := toml.NewEncoder(&out).Encode(doc)
	return out.Bytes(), err
}
