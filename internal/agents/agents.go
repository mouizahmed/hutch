// Package agents loads adapters: declarative files that tell Hutch how to install,
// start, resume, and log in to an agent, and which of its files are config and
// which are credentials. Built-in adapters use the same format as users' own.
package agents

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/tailscale/hujson"
)

// Autonomy is how far an agent acts before asking you.
type Autonomy string

const (
	// AutonomyFull: the agent runs its tools without asking (the default).
	AutonomyFull Autonomy = "full"
	// AutonomyAsk: the agent asks before it acts.
	AutonomyAsk Autonomy = "ask"
)

// ParseAutonomy checks a requested mode; empty is the default, full.
func ParseAutonomy(s Autonomy) (Autonomy, error) {
	switch s {
	case "":
		return AutonomyFull, nil
	case AutonomyFull, AutonomyAsk:
		return s, nil
	}
	return "", fmt.Errorf("invalid autonomy %q: want full or ask", s)
}

type Adapter struct {
	Name     string                `toml:"name"`
	Install  string                `toml:"install"` // shell, as dev, at template build and in login boxes
	Start    string                `toml:"start"`   // command; {prompt} is filled in
	Autonomy map[Autonomy][]string `toml:"autonomy"`

	DisplayName  string `toml:"display_name"`
	DisplayOrder int    `toml:"display_order"`

	// Model is the arguments that choose a model, with {model}. Models are the
	// model list when the agent has none of its own, and the aliases it defines
	// itself (Claude Code's opus). ListModels is the agent's own list: shell, as
	// dev, run in default template builds with no login, printing one model ID a line.
	Model      string   `toml:"model"`
	Models     []string `toml:"models"`
	ListModels string   `toml:"list_models"`
	// ModelsFrom, for an agent with no list command, takes its list from other
	// agents' own lists: the IDs every one of them that has a list names under
	// Prefix, without it (Claude Code's from pi's and OpenCode's anthropic/...).
	ModelsFrom *ModelsFrom `toml:"models_from"`
	// ModelEnv, when set, chooses the model of an interactive start instead of
	// Model: one NAME=value environment variable with {model}, for an agent whose
	// interactive command takes no model argument (OpenCode 2).
	ModelEnv string `toml:"model_env"`
	// ModelEnvFlags go with ModelEnv on an interactive start, for an agent that
	// would otherwise take its config from a process the variable doesn't reach:
	// OpenCode 2's TUI joins a background server, already running in a box, that
	// read its config before this thread's model was chosen.
	ModelEnvFlags []string `toml:"model_env_flags"`
	// ProviderArgs, by protocol, are the arguments that point the agent at a
	// custom provider (hutch new --provider), with {name} and {base_url}, for an
	// agent that doesn't take the provider's base URL from its environment.
	ProviderArgs map[string]string `toml:"provider_args"`
	// ProviderEnv, by protocol, replaces the environment a custom provider gets
	// (NAME=value fields with {base_url} and {key}, the key's placeholder), for an
	// agent that reads the provider differently from the protocol's usual names.
	ProviderEnv map[string]string `toml:"provider_env"`
	// Pick is the agent's own conversation picker, run in a thread whose agent
	// exited; Resume continues one session by id ({session_id}), for hutch cloud.
	Pick           string   `toml:"pick"`
	Resume         string   `toml:"resume"`
	Headless       string   `toml:"headless"`
	HeadlessResume string   `toml:"headless_resume"`
	HeadlessFormat string   `toml:"headless_format"`
	Sessions       string   `toml:"sessions"`
	Credentials    []Source `toml:"credentials"`
	// Hosts are where its logins are used (and their subdomains): the only hosts the
	// keys proxy swaps their placeholders for real values toward.
	Hosts []string `toml:"hosts"`
	// TokenURL is where its login refreshes (OAuth 2, grant_type=refresh_token);
	// the keys proxy handles refreshes there, and only there.
	TokenURL string `toml:"token_url"`
	// APIKey declares first-class API-key / env-var auth for this adapter.
	APIKey *APIKeySpec `toml:"api_key"`
	// APIKeys declares named provider API-key slots (e.g. openai, openrouter, gemini)
	// for multi-provider agents that can hold several provider keys simultaneously.
	APIKeys map[string]APIKeySpec `toml:"api_keys"`
	// APIKeySlotOrder preserves the TOML declaration order for display.
	APIKeySlotOrder []string `toml:"-" json:"-"`
	// OAuth declares native host-side OAuth (device or pkce) on hutchd.
	OAuth *OAuthSpec `toml:"oauth"`
	// Providers maps native provider IDs to the credential kinds this agent accepts.
	Providers map[string][]CredentialKind `toml:"providers"`
	// Protocols names the LLM wire protocols this agent speaks ("anthropic", "openai").
	Protocols []string `toml:"protocols"`
	Config    []Source `toml:"config"`
	// ConfigExclude lists home-relative paths and path.Match patterns excluded
	// from user sync, including when another adapter links to them. A /**/
	// between a directory and a filename pattern also matches descendants.
	ConfigExclude []string `toml:"config_exclude"`
	// RestoreClaudePlugins restores synced Claude plugin records after installation.
	RestoreClaudePlugins bool   `toml:"restore_claude_plugins"`
	MCP                  *MCP   `toml:"mcp"`
	Transcript           string `toml:"transcript"`
	Seed                 []Seed `toml:"seed"`

	// NoCustomProviders opts out of --provider. Empty Protocols alone allows any protocol.
	NoCustomProviders bool `toml:"no_custom_providers"`
	// ProviderNeedsModel makes --provider without --model an error, for an agent
	// that can't pick a model from a custom provider's endpoint.
	ProviderNeedsModel bool `toml:"provider_needs_model"`
}

// CredentialKind identifies how an agent can authenticate to a native provider.
type CredentialKind string

const (
	CredentialKey    CredentialKind = "key"
	CredentialSignIn CredentialKind = "sign-in"
)

// ModelsFrom names the agents whose own model lists another agent's comes from,
// and the prefix those lists give its models.
type ModelsFrom struct {
	Agents []string `toml:"agents"`
	Prefix string   `toml:"prefix"`
}

// APIKeySpec declares env-var API key auth for an adapter, keeping real keys
// sealed on hutchd while boxes receive shape-preserving placeholders in /etc/hutch/env.
type APIKeySpec struct {
	Env        string   `toml:"env"`
	Hosts      []string `toml:"hosts"`
	BaseURLEnv string   `toml:"base_url_env"`
	Header     string   `toml:"header"`
	Label      string   `toml:"label" json:",omitempty"`
	KeyURL     string   `toml:"key_url" json:",omitempty"`
}

// OAuthFlow is how hutchd signs in to a provider on your behalf.
type OAuthFlow string

const (
	// OAuthDevice: you enter a code on the provider's page; hutchd polls.
	OAuthDevice OAuthFlow = "device"
	// OAuthPKCE: you sign in and paste back the redirect URL.
	OAuthPKCE OAuthFlow = "pkce"
)

// OAuthSpec declares native host-side OAuth 2.0/2.1 parameters (device or pkce)
// executed directly on hutchd without booting a scratch login VM.
type OAuthSpec struct {
	Flow         OAuthFlow `toml:"flow"`
	ClientID     string    `toml:"client_id"`
	ClientSecret string    `toml:"client_secret"`
	DeviceURL    string    `toml:"device_url"`
	AuthURL      string    `toml:"auth_url"`
	TokenURL     string    `toml:"token_url"`
	Scope        string    `toml:"scope"`
	// RedirectURI is where a PKCE sign-in ends; a provider page that shows the
	// code to paste back works without a listener.
	RedirectURI string `toml:"redirect_uri"`
	// Params are extra authorize-link parameters the provider expects.
	Params map[string]string `toml:"params"`
	// TokenBody is "json" when the token endpoint takes a JSON body rather
	// than a form.
	TokenBody string `toml:"token_body"`
	// DeviceAPI "openai" runs OpenAI's own device sign-in: device_url issues
	// the code, poll_url is polled until approval, the user enters the code at
	// verification_uri, and the code it yields is exchanged with redirect_uri.
	DeviceAPI       string `toml:"device_api"`
	PollURL         string `toml:"poll_url"`
	VerificationURI string `toml:"verification_uri"`
}

// Source is a file or directory under ~, or with Keys only those top-level keys of
// a JSON file. In credentials, Secrets names the keys whose values are secrets,
// anywhere in the file; boxes get placeholders for them. In config, Gateway names
// the dotted fields that route the agent through a gateway: when a URL among them
// points at this computer, sync leaves all of them out, since a box can't reach it.
type Source struct {
	File    string   `toml:"file"`
	Keys    []string `toml:"keys"`
	Secrets []string `toml:"secrets"`
	Gateway []string `toml:"gateway"`
	// CommandPaths are dotted JSON paths to shell commands whose literal home
	// paths get copied. "*" visits each key or array item.
	CommandPaths []string `toml:"command_paths"`
}

func (m MCP) Matches(path string) bool {
	return path == m.File || slices.Contains(m.AlternateFiles, path)
}

// ServerID keeps same-named servers in different files from sharing keys.
// Primary-file IDs are unchanged so existing stored placeholders stay valid.
func (m MCP) ServerID(path, name string) string {
	if path == m.File {
		return name
	}
	return path + ":" + name
}

func (m MCP) URL(server map[string]any) string {
	if value, _ := server[m.Fields.URL].(string); m.Fields.URL != "" && value != "" {
		return value
	}
	value, _ := server["url"].(string)
	return value
}

func (m MCP) SecretFields() []string {
	return append(append([]string{}, m.Secrets...), m.RawSecrets...)
}

// MCPField reads a dotted path inside one server's configuration.
func MCPField(server map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		var ok bool
		server, ok = server[part].(map[string]any)
		if !ok {
			return nil, false
		}
	}
	v, ok := server[parts[len(parts)-1]]
	return v, ok
}

func TakeMCPField(server map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		var ok bool
		server, ok = server[part].(map[string]any)
		if !ok {
			return nil, false
		}
	}
	key := parts[len(parts)-1]
	v, ok := server[key]
	if ok && v != nil {
		delete(server, key)
	}
	return v, ok && v != nil
}

func SetMCPField(server map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		next, ok := server[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			server[part] = next
		}
		server = next
	}
	server[parts[len(parts)-1]] = value
}

func MCPSecretValues(server map[string]any, fields []string) map[string]string {
	out := map[string]string{}
	for _, field := range fields {
		value, _ := MCPField(server, field)
		switch value := value.(type) {
		case string:
			if value != "" {
				out[field] = value
			}
		case map[string]any:
			for key, v := range value {
				if s, ok := v.(string); ok && s != "" {
					out[field+"."+key] = s
				}
			}
		}
	}
	return out
}

func (s *Source) UnmarshalTOML(v any) error {
	switch v := v.(type) {
	case string:
		s.File = v
	case map[string]any:
		f, _ := v["file"].(string)
		s.File = f
		for name, list := range map[string]*[]string{"keys": &s.Keys, "secrets": &s.Secrets, "gateway": &s.Gateway, "command_paths": &s.CommandPaths} {
			raw, exists := v[name]
			if !exists {
				continue
			}
			items, ok := raw.([]any)
			if !ok {
				return fmt.Errorf("%s must be a list of strings", name)
			}
			for _, k := range items {
				ks, ok := k.(string)
				if !ok {
					return fmt.Errorf("%s must be strings", name)
				}
				*list = append(*list, ks)
			}
		}
		for k := range v {
			if k != "file" && k != "keys" && k != "secrets" && k != "gateway" && k != "command_paths" {
				return fmt.Errorf("unknown key %q", k)
			}
		}
	default:
		return fmt.Errorf("want a path or { file, keys, secrets, gateway, command_paths }, got %v", v)
	}
	if !strings.HasPrefix(s.File, "~/") {
		return fmt.Errorf("%q: paths must start with ~/", s.File)
	}
	return nil
}

// Dir reports whether the source is a whole directory.
func (s Source) Dir() bool { return strings.HasSuffix(s.File, "/") }

// MCP is where an agent keeps its MCP servers. Secrets are the fields of a
// server that hold keys; sync moves them into the credentials part.
type MCP struct {
	AlternateFiles []string `toml:"alternate_files"`
	File           string   `toml:"file"`
	Key            string   `toml:"key"`
	Format         string   `toml:"format"`
	Secrets        []string `toml:"secrets"`
	// RawSecrets are credential fields used outside HTTPS headers, such as an
	// OAuth client secret sent in a token request body. They are grant-gated but
	// cannot be replaced by this proxy. Fields may use dotted object paths.
	RawSecrets []string `toml:"raw_secrets"`
	// Scoped is a top-level map of the same file whose entries (one per project)
	// hold their own servers under Key; Hutch doesn't transfer those.
	Scoped string `toml:"scoped"`
	// Project is the file in a repository that declares project servers, with
	// its servers under Key.
	Project string `toml:"project"`
	// Fields name a server's settings the readiness check needs beyond the
	// common command, args, env, and url.
	Fields MCPFields `toml:"fields"`
}

// MCPFields are the names an agent uses for a server's HTTP headers, the
// environment variable holding a bearer token, whether it's enabled, and its
// transport type; empty when it has none.
type MCPFields struct {
	URL       string `toml:"url" json:"url,omitempty"`
	Headers   string `toml:"headers" json:"headers,omitempty"`
	BearerEnv string `toml:"bearer_env" json:"bearer_env,omitempty"`
	Enabled   string `toml:"enabled" json:"enabled,omitempty"`
	Type      string `toml:"type" json:"type,omitempty"`
}

// Seed is merged into a box's file after the user layer, to get past first-run prompts.
type Seed struct {
	File  string         `toml:"file"`
	Merge map[string]any `toml:"merge"`
	// MinGuest and BelowGuest limit it to boxes whose hutch-guest speaks at
	// least, or less than, that protocol version (guestproto.Version): a box
	// keeps the guest its template was built with. Zero is no limit.
	MinGuest   int `toml:"min_guest"`
	BelowGuest int `toml:"below_guest"`
}

// For reports whether the seed applies to a box whose hutch-guest speaks guest.
func (s Seed) For(guest int) bool {
	return guest >= s.MinGuest && (s.BelowGuest == 0 || guest < s.BelowGuest)
}

// Agent reports whether the adapter starts threads; some only log in (gh).
func (a *Adapter) Agent() bool { return a.Start != "" }

//go:embed builtin/*.toml
var builtinFS embed.FS

// Tools installs agent-browser and tuistory for agents: in the default image,
// and wherever agents are installed.
//
//go:embed tools.sh
var Tools []byte

var builtins = func() map[string]*Adapter {
	m := map[string]*Adapter{}
	entries, _ := builtinFS.ReadDir("builtin")
	for _, e := range entries {
		data, _ := builtinFS.ReadFile(path.Join("builtin", e.Name()))
		a, err := Parse(e.Name(), data)
		if err != nil {
			panic(err)
		}
		m[a.Name] = a
	}
	return m
}()

// Parse reads an adapter file; unknown keys are errors.
func Parse(source string, data []byte) (*Adapter, error) {
	var a Adapter
	md, err := toml.Decode(string(data), &a)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	var unknown []string
	for _, k := range md.Undecoded() {
		// Seed contents are free-form.
		if len(k) > 2 && k[0] == "seed" && k[1] == "merge" {
			continue
		}
		unknown = append(unknown, k.String())
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("%s: unknown keys: %s", source, strings.Join(unknown, ", "))
	}
	if a.Name == "" {
		return nil, fmt.Errorf("%s: name is required", source)
	}
	if a.Start == "" && a.APIKey == nil && len(a.APIKeys) == 0 && a.OAuth == nil {
		return nil, fmt.Errorf("%s: needs start (an agent), api_key, api_keys, or oauth", source)
	}
	if a.Model != "" && !strings.Contains(a.Model, "{model}") {
		return nil, fmt.Errorf("%s: model needs {model}, like \"--model {model}\"", source)
	}
	if name, _, ok := strings.Cut(a.ModelEnv, "="); a.ModelEnv != "" && (!ok || !validEnvName(name) || !strings.Contains(a.ModelEnv, "{model}") || a.Model == "") {
		return nil, fmt.Errorf("%s: model_env needs NAME=value with {model}, and model for headless runs", source)
	}
	if len(a.ModelEnvFlags) > 0 && a.ModelEnv == "" {
		return nil, fmt.Errorf("%s: model_env_flags needs model_env", source)
	}
	if m := a.ModelsFrom; m != nil && (len(m.Agents) == 0 || m.Prefix == "" || a.ListModels != "" || a.Model == "") {
		return nil, fmt.Errorf("%s: models_from needs agents and prefix, and model; not with list_models", source)
	}
	if len(a.Models) > 0 && a.Model == "" {
		return nil, fmt.Errorf("%s: models needs model, the arguments that choose one", source)
	}
	if a.APIKey != nil {
		if err := validateAPIKeySpec(source, "api_key", *a.APIKey); err != nil {
			return nil, err
		}
	}
	for slot, spec := range a.APIKeys {
		if !validSlotName(slot) {
			return nil, fmt.Errorf("%s: api_keys slot %q must be a lowercase identifier (not default)", source, slot)
		}
		if err := validateAPIKeySpec(source, "api_keys."+slot, spec); err != nil {
			return nil, err
		}
	}
	for _, key := range md.Keys() {
		if len(key) >= 2 && key[0] == "api_keys" && !slices.Contains(a.APIKeySlotOrder, key[1]) {
			a.APIKeySlotOrder = append(a.APIKeySlotOrder, key[1])
		}
	}
	if a.OAuth != nil {
		if a.OAuth.ClientID == "" || a.OAuth.TokenURL == "" {
			return nil, fmt.Errorf("%s: oauth requires client_id and token_url", source)
		}
		switch a.OAuth.Flow {
		case OAuthDevice:
			if a.OAuth.DeviceURL == "" {
				return nil, fmt.Errorf("%s: oauth device flow requires device_url", source)
			}
			switch a.OAuth.DeviceAPI {
			case "":
			case "openai":
				if a.OAuth.PollURL == "" || a.OAuth.VerificationURI == "" || a.OAuth.RedirectURI == "" {
					return nil, fmt.Errorf("%s: oauth device_api openai requires poll_url, verification_uri, and redirect_uri", source)
				}
			default:
				return nil, fmt.Errorf("%s: oauth device_api must be empty or openai, not %q", source, a.OAuth.DeviceAPI)
			}
		case OAuthPKCE:
			if a.OAuth.AuthURL == "" {
				return nil, fmt.Errorf("%s: oauth pkce flow requires auth_url", source)
			}
		default:
			return nil, fmt.Errorf("%s: oauth flow must be device or pkce, not %q", source, a.OAuth.Flow)
		}
		for _, raw := range []string{a.OAuth.DeviceURL, a.OAuth.AuthURL, a.OAuth.TokenURL, a.OAuth.PollURL, a.OAuth.VerificationURI} {
			if raw == "" {
				continue
			}
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" {
				return nil, fmt.Errorf("%s: oauth URL %q must be https", source, raw)
			}
		}
	}
	for provider, kinds := range a.Providers {
		if _, ok := builtinProviders[provider]; !ok {
			return nil, fmt.Errorf("%s: unknown built-in provider %q", source, provider)
		}
		for _, kind := range kinds {
			if kind != CredentialKey && kind != CredentialSignIn {
				return nil, fmt.Errorf("%s: provider %q has unsupported credential kind %q (want key or sign-in)", source, provider, kind)
			}
		}
	}
	for _, proto := range a.Protocols {
		if proto != "anthropic" && proto != "openai" {
			return nil, fmt.Errorf("%s: unsupported protocol %q (want anthropic or openai)", source, proto)
		}
	}
	if len(a.Credentials) > 0 {
		secrets := false
		for _, c := range a.Credentials {
			secrets = secrets || len(c.Secrets) > 0
		}
		// Without them, a login's real values would go into boxes as they are.
		if u, err := url.Parse(a.TokenURL); a.TokenURL != "" && (err != nil || u.Scheme != "https" || !slices.ContainsFunc(a.Hosts, func(h string) bool {
			return strings.EqualFold(u.Hostname(), h) || strings.HasSuffix(strings.ToLower(u.Hostname()), "."+strings.ToLower(h))
		})) {
			return nil, fmt.Errorf("%s: token_url must be an https URL on one of its hosts", source)
		}
		if !secrets || len(a.Hosts) == 0 {
			return nil, fmt.Errorf("%s: credentials need secrets (the keys holding tokens, like { file = \"~/.x/auth.json\", secrets = [\"access_token\"] }) and hosts (where they're used)", source)
		}
	}
	if a.MCP != nil && len(a.MCP.Secrets) == 0 && len(a.MCP.RawSecrets) == 0 {
		return nil, fmt.Errorf("%s: mcp needs secrets, the server fields that hold keys, like [\"env\"]", source)
	}
	for _, pattern := range a.ConfigExclude {
		if _, err := path.Match(pattern, ""); err != nil || !strings.HasPrefix(pattern, "~/") {
			return nil, fmt.Errorf("%s: invalid config_exclude pattern %q", source, pattern)
		}
	}
	for mode := range a.Autonomy {
		if mode != AutonomyFull && mode != AutonomyAsk {
			return nil, fmt.Errorf("%s: autonomy modes are full and ask, not %q", source, mode)
		}
	}
	return &a, nil
}

func validateAPIKeySpec(source, field string, spec APIKeySpec) error {
	if !validEnvName(spec.Env) {
		return fmt.Errorf("%s: %s.env %q must be a valid environment variable name", source, field, spec.Env)
	}
	if spec.BaseURLEnv != "" && !validEnvName(spec.BaseURLEnv) {
		return fmt.Errorf("%s: %s.base_url_env %q must be a valid environment variable name", source, field, spec.BaseURLEnv)
	}
	if len(spec.Hosts) == 0 {
		return fmt.Errorf("%s: %s requires at least one host", source, field)
	}
	return nil
}

func validSlotName(s string) bool {
	if s == "" || s == "default" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (i > 0 && (c == '-' || c == '_'))
		if !ok {
			return false
		}
	}
	return true
}

func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter || i > 0 && !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// SortedAPIKeySlots returns the adapter's declared multi-provider key slot names in sorted order.
func (a *Adapter) SortedAPIKeySlots() []string {
	if len(a.APIKeys) == 0 {
		return nil
	}
	out := make([]string, 0, len(a.APIKeys))
	for name := range a.APIKeys {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// EffectiveHosts returns all allowed hosts declared by the adapter (hosts + api_key.hosts + api_keys.*.hosts).
func (a *Adapter) EffectiveHosts() []string {
	var out []string
	seen := map[string]bool{}
	add := func(hosts []string) {
		for _, h := range hosts {
			if h != "" && !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	add(a.Hosts)
	if a.APIKey != nil {
		add(a.APIKey.Hosts)
	}
	for _, slot := range a.SortedAPIKeySlots() {
		add(a.APIKeys[slot].Hosts)
	}
	return out
}

// Set is the adapters in use: the built-ins, overridden by the user's own.
type Set map[string]*Adapter

// Load combines the built-ins with user adapter files (name → contents).
func Load(user map[string]string) (Set, error) {
	s := Set{}
	for n, a := range builtins {
		s[n] = a
	}
	for name, data := range user {
		a, err := Parse(name, []byte(data))
		if err != nil {
			return nil, err
		}
		s[a.Name] = a
	}
	return s, nil
}

// Builtin is the set without user adapters.
func Builtin() Set {
	s, _ := Load(nil)
	return s
}

// Names lists the adapters that start threads.
func (s Set) Names() []string {
	var names []string
	for n, a := range s {
		if a.Agent() {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// Sorted lists every adapter by name.
func (s Set) Sorted() []*Adapter {
	var out []*Adapter
	for _, a := range s {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ProviderFlags are the agent's arguments for a custom provider of protocol, or
// none when it takes the provider from its environment alone.
func (a *Adapter) ProviderFlags(protocol, name, baseURL string) []string {
	var out []string
	for _, f := range strings.Fields(a.ProviderArgs[protocol]) {
		out = append(out, strings.NewReplacer("{name}", name, "{base_url}", baseURL).Replace(f))
	}
	return out
}

// Argv returns a thread's command: the agent with its autonomy flags, model,
// extra flags and prompt, or a generic command run by bash when cmd is set.
func (s Set) Argv(agent, cmd, prompt string, autonomy Autonomy, model string, extra ...string) ([]string, error) {
	if cmd != "" {
		return []string{"bash", "-lc", cmd}, nil
	}
	a, err := s.agent(agent)
	if err != nil {
		return nil, err
	}
	flags := append(slices.Clone(a.Autonomy[autonomy]), extra...)
	if model != "" && a.ModelEnv != "" {
		env := strings.ReplaceAll(a.ModelEnv, "{model}", model)
		return append([]string{"env", env}, fill(a.Start, append(flags, a.ModelEnvFlags...), prompt, "")...), nil
	}
	if model != "" {
		if a.Model == "" {
			return nil, fmt.Errorf("the %s adapter has no model setting, so a model can't be chosen", agent)
		}
		for _, f := range strings.Fields(a.Model) {
			flags = append(flags, strings.ReplaceAll(f, "{model}", model))
		}
	}
	return fill(a.Start, flags, prompt, ""), nil
}

// PickArgv restarts an agent that exited in its thread: its conversation picker,
// or without one, the agent fresh.
func (s Set) PickArgv(agent string, autonomy Autonomy) ([]string, error) {
	a, err := s.agent(agent)
	if err != nil {
		return nil, err
	}
	cmd := a.Pick
	if cmd == "" {
		cmd = a.Start
	}
	return fill(cmd, a.Autonomy[autonomy], "", ""), nil
}

// ResumeArgv continues one session by id: hutch cloud's, from the laptop.
func (s Set) ResumeArgv(agent string, autonomy Autonomy, sessionID string) ([]string, error) {
	a, err := s.agent(agent)
	if err != nil {
		return nil, err
	}
	if a.Resume == "" {
		return nil, fmt.Errorf("the %s adapter has no resume command", agent)
	}
	return fill(a.Resume, a.Autonomy[autonomy], "", sessionID), nil
}

// HeadlessArgv returns a non-interactive / structured command for the agent,
// choosing headless_resume when sessionID is non-empty and headless otherwise.
func (s Set) HeadlessArgv(agent, prompt string, autonomy Autonomy, model, sessionID string, extra ...string) ([]string, error) {
	a, err := s.agent(agent)
	if err != nil {
		return nil, err
	}
	tmpl := a.Headless
	if sessionID != "" {
		if a.HeadlessResume == "" {
			return nil, fmt.Errorf("the %s adapter has no headless_resume command", agent)
		}
		tmpl = a.HeadlessResume
	} else if tmpl == "" {
		return nil, fmt.Errorf("the %s adapter has no headless command", agent)
	}
	flags := append(slices.Clone(a.Autonomy[autonomy]), extra...)
	if model != "" {
		if a.Model == "" {
			return nil, fmt.Errorf("the %s adapter has no model setting, so a model can't be chosen", agent)
		}
		for _, f := range strings.Fields(a.Model) {
			flags = append(flags, strings.ReplaceAll(f, "{model}", model))
		}
	}
	return fill(tmpl, flags, prompt, sessionID), nil
}

// HeadlessFormat returns the structured output parser format identifier for
// agent, or "" if unknown or unset.
func (s Set) HeadlessFormat(agent string) string {
	a, ok := s[agent]
	if !ok {
		return ""
	}
	return a.HeadlessFormat
}

func (s Set) agent(name string) (*Adapter, error) {
	a, ok := s[name]
	if !ok || !a.Agent() {
		return nil, fmt.Errorf("unknown agent %q (known: %s; or use --cmd)", name, strings.Join(s.Names(), ", "))
	}
	return a, nil
}

// fill splits a command template into argv. Flags go where {prompt} is, before
// the prompt, or at the end. A word holding {prompt}, like --prompt={prompt}, is
// left out when there's no prompt.
func fill(template string, flags []string, prompt, sessionID string) []string {
	var argv []string
	placed := false
	for _, f := range strings.Fields(template) {
		switch {
		case f == "{session_id}":
			argv = append(argv, sessionID)
		case strings.Contains(f, "{prompt}"):
			argv = append(argv, flags...)
			placed = true
			if prompt != "" {
				argv = append(argv, strings.Replace(f, "{prompt}", prompt, 1))
			}
		default:
			argv = append(argv, f)
		}
	}
	if !placed {
		argv = append(argv, flags...)
	}
	return argv
}

// JSONKeys returns a JSON object of only the given top-level keys of data, or nil
// if none of them are present. The output is canonical (sorted, compact), so the
// same values always give the same bytes however the file was formatted.
func JSONKeys(data []byte, keys []string) ([]byte, error) {
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return json.Marshal(out)
}

// Title is the thread's name in lists: the first line of the prompt.
func Title(agent, cmd, prompt string) string {
	t := prompt
	if t == "" {
		t = cmd
	}
	if t == "" {
		t = agent
	}
	t, _, _ = strings.Cut(t, "\n")
	if r := []rune(t); len(r) > 60 {
		t = string(r[:59]) + "…"
	}
	return t
}

// MCPServers reads the servers under key in an MCP config file, by name.
func MCPServers(path string, data []byte, key string) map[string]map[string]any {
	servers, _ := ParseMCPServers(path, data, key)
	return servers
}

// DecodeConfig reads an adapter config document.
func DecodeConfig(path string, data []byte) (map[string]any, error) {
	var doc map[string]any
	switch filepath.Ext(path) {
	case ".toml":
		_, err := toml.Decode(string(data), &doc)
		return doc, err
	case ".jsonc":
		var err error
		data, err = hujson.Standardize(data)
		if err != nil {
			return nil, err
		}
	}
	err := json.Unmarshal(data, &doc)
	return doc, err
}

// MCPServerKey recognizes OpenCode v2's nested server map alongside the v1
// map. A v1 server named "servers" is still an individual server.
func MCPServerKey(doc map[string]any, key string) string {
	if key == "mcp" {
		if servers, _ := MCPField(doc, "mcp.servers"); servers != nil {
			if entry, ok := servers.(map[string]any); ok {
				if _, isServer := entry["type"].(string); !isServer {
					return "mcp.servers"
				}
			}
		}
	}
	return key
}

// ParseMCPServers also reports malformed config rather than treating it as an
// empty server list, for readiness checks.
func ParseMCPServers(path string, data []byte, key string) (map[string]map[string]any, error) {
	doc, err := DecodeConfig(path, data)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, fmt.Errorf("MCP config is not an object")
	}
	out := map[string]map[string]any{}
	collection, _ := MCPField(doc, MCPServerKey(doc, key))
	servers, _ := collection.(map[string]any)
	if collection != nil && servers == nil {
		return nil, fmt.Errorf("MCP server collection is not an object")
	}
	for name, v := range servers {
		if m, ok := v.(map[string]any); ok {
			out[name] = m
		} else {
			return nil, fmt.Errorf("MCP server configuration is not an object")
		}
	}
	return out, nil
}
