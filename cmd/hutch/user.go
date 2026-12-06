package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// maxConfigBytes bounds what `hutch user sync` uploads, so a stray cache directory
// in an agent's config doesn't end up in every box.
const maxConfigBytes = 50 << 20

const boxHome = "/home/dev"

// collected is what `hutch user sync` reads from this machine.
type collected struct {
	layer          api.UserLayer
	secrets        map[string][]guestproto.File
	gatewaySecrets map[string][]guestproto.File
	warnings       []string
}

// notInBoxes matches paths that won't exist in a Linux box.
var notInBoxes = regexp.MustCompile(`/Users/[^/"'\s]+|/opt/homebrew[^"'\s]*|/Applications/[^"'\s]+|C:\\\\[^"'\s]+`)

func collectLayer() (collected, error) {
	c := collected{
		layer:          api.UserLayer{Adapters: map[string]string{}, Files: map[string][]guestproto.File{}},
		secrets:        map[string][]guestproto.File{},
		gatewaySecrets: map[string][]guestproto.File{},
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return c, err
	}
	dir := filepath.Join(filepath.Dir(config.UserPath()), "agents")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".toml" {
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return c, err
			}
			c.layer.Adapters[e.Name()] = string(data)
		}
	}
	set, err := agents.Load(c.layer.Adapters)
	if err != nil {
		return c, err
	}
	total := 0
	for _, a := range set.Sorted() {
		if warning := scopedMCPWarning(home, a); warning != "" {
			c.warnings = append(c.warnings, warning)
		}
		for _, src := range a.Config {
			files, err := readLocal(home, src)
			if err != nil {
				return c, err
			}
			for _, f := range files {
				if len(src.Gateway) > 0 {
					var note string
					if f, note, err = dropLocalGateway(f, src.Gateway); err != nil {
						return c, fmt.Errorf("%s: %w", src.File, err)
					}
					if note != "" {
						c.warnings = append(c.warnings, note)
					}
					var gwSecret *guestproto.File
					if f, gwSecret, note, err = splitGatewaySecrets(f, src.Gateway); err != nil {
						return c, fmt.Errorf("%s: %w", src.File, err)
					}
					if note != "" {
						c.warnings = append(c.warnings, note)
					}
					if gwSecret != nil {
						c.gatewaySecrets[a.Name] = append(c.gatewaySecrets[a.Name], *gwSecret)
					}
				}
				if a.MCP != nil && a.MCP.File == src.File {
					var secret *guestproto.File
					if f, secret, err = splitSecrets(f, a.MCP.Key, a.MCP.SecretFields()); err != nil {
						return c, fmt.Errorf("%s: %w", src.File, err)
					}
					if secret != nil {
						c.secrets[a.Name] = append(c.secrets[a.Name], *secret)
					}
				}
				f.Data = bytes.ReplaceAll(f.Data, []byte(filepath.ToSlash(home)+"/"), []byte(boxHome+"/"))
				// Only config files: docs and scripts mention macOS paths harmlessly.
				for _, m := range configPaths(f) {
					c.warnings = append(c.warnings, fmt.Sprintf("%s mentions %s, which won't exist in a box", f.Path, m))
				}
				total += len(f.Data)
				c.layer.Files[a.Name] = append(c.layer.Files[a.Name], f)
			}
		}
	}
	if total > maxConfigBytes {
		return c, fmt.Errorf("agent config adds up to %d MB, over the %d MB limit; check the directories adapters list under config", total>>20, maxConfigBytes>>20)
	}
	c.layer.GitName = gitGlobal("user.name")
	c.layer.GitEmail = gitGlobal("user.email")
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(config.UserPath()), "user-setup.sh")); err == nil {
		c.layer.UserSetup = string(b)
	}
	return c, nil
}

// scopedMCPWarning says when the adapter's file has per-project servers (its
// mcp.scoped map), which sync doesn't transfer, so they aren't thought synced.
func scopedMCPWarning(home string, a *agents.Adapter) string {
	if a.MCP == nil || a.MCP.Scoped == "" {
		return ""
	}
	path := filepath.Join(home, strings.TrimPrefix(a.MCP.File, "~/"))
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	projects := agents.MCPServers(path, data, a.MCP.Scoped)
	for _, project := range projects {
		if servers, ok := project[a.MCP.Key].(map[string]any); ok && len(servers) > 0 {
			fix := "use user-scoped MCP configuration"
			if a.MCP.Project != "" {
				fix += " or a project " + a.MCP.Project + " in Git"
			}
			return a.MCP.File + " contains project-local MCP servers that this adapter does not transfer; " + fix
		}
	}
	return ""
}

// ensureGitIdentity gives the user layer this machine's git name and email when it
// has none, so commits in boxes work before the first hutch user sync.
func ensureGitIdentity(ctx context.Context, sess *yamux.Session) {
	var st api.UserState
	if rpc.Call(ctx, sess, api.UserGet, struct{}{}, &st) != nil || st.Layer.GitName != "" || st.Layer.GitEmail != "" {
		return
	}
	st.Layer.GitName, st.Layer.GitEmail = gitGlobal("user.name"), gitGlobal("user.email")
	if st.Layer.GitName == "" && st.Layer.GitEmail == "" {
		return
	}
	rpc.Call(ctx, sess, api.UserPutConfig, api.UserPutConfigParams{BaseVersion: st.Version, Layer: st.Layer, KeepSecrets: true}, nil)
}

func gitGlobal(key string) string {
	out, _ := exec.Command("git", "config", "--global", "--get", key).Output()
	return strings.TrimSpace(string(out))
}

// realMCPKeys lists the MCP servers whose keys boxes get as they are: servers that
// run in the box (no URL) without mcp_hosts naming where they use their keys.
func realMCPKeys(c collected, cfg *config.Config) []string {
	set, err := agents.Load(c.layer.Adapters)
	if err != nil {
		return nil
	}
	hosts := cfg.Named("mcp_hosts.*")
	seen := map[string]bool{}
	var out []string
	for adapter, files := range c.secrets {
		a := set[adapter]
		if a == nil || a.MCP == nil {
			continue
		}
		urls := map[string]string{}
		for _, f := range c.layer.Files[adapter] {
			if f.Path == a.MCP.File {
				for name, server := range agents.MCPServers(f.Path, f.Data, a.MCP.Key) {
					urls[name], _ = server["url"].(string)
				}
			}
		}
		for _, f := range files {
			for name, server := range agents.MCPServers(f.Path, f.Data, a.MCP.Key) {
				configured, _ := hosts[name].Value.([]string)
				raw := len(agents.MCPSecretValues(server, a.MCP.RawSecrets)) > 0
				if seen[name] || !raw && (len(keys.MCPHosts(urls[name], configured)) > 0 || !hasKey(server, a.MCP.Secrets)) {
					continue
				}
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

func hasKey(server map[string]any, fields []string) bool {
	for _, value := range agents.MCPSecretValues(server, fields) {
		if keys.LooksSecret(value) {
			return true
		}
	}
	return false
}

// readLocal reads one adapter source from this machine; missing paths are skipped.
func readLocal(home string, src agents.Source) ([]guestproto.File, error) {
	path := filepath.Join(home, strings.TrimPrefix(src.File, "~/"))
	if src.Dir() {
		var files []guestproto.File
		err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			// Claude Code marks plugins in use by running processes here.
			if strings.Contains(filepath.ToSlash(p), "/.in_use/") {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			info, _ := d.Info()
			rel, _ := filepath.Rel(home, p)
			files = append(files, guestproto.File{Path: "~/" + filepath.ToSlash(rel), Mode: uint32(info.Mode().Perm()), Data: data})
			return nil
		})
		return files, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f := guestproto.File{Path: src.File, Mode: 0o600, Data: data}
	if len(src.Keys) > 0 {
		subset, err := agents.JSONKeys(data, src.Keys)
		if err != nil || subset == nil {
			return nil, err
		}
		f.Data, f.Merge = subset, true
	}
	return []guestproto.File{f}, nil
}

// splitSecrets moves the secret fields of MCP servers under key out of a config
// file, into a separate file merged into the same path from the credentials part.
func splitSecrets(f guestproto.File, key string, fields []string) (guestproto.File, *guestproto.File, error) {
	doc, err := decodeConfig(f)
	if err != nil {
		return f, nil, err
	}
	servers, _ := doc[key].(map[string]any)
	envs := map[string]any{}
	for name, s := range servers {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		secret := map[string]any{}
		for _, k := range fields {
			if value, ok := agents.TakeMCPField(sm, k); ok {
				agents.SetMCPField(secret, k, value)
			}
		}
		if len(secret) > 0 {
			envs[name] = secret
		}
	}
	if len(envs) == 0 {
		return f, nil, nil
	}
	if f.Data, err = encodeConfig(f.Path, doc); err != nil {
		return f, nil, err
	}
	data, err := encodeConfig(f.Path, map[string]any{key: envs})
	if err != nil {
		return f, nil, err
	}
	return f, &guestproto.File{Path: f.Path, Mode: 0o600, Data: data, Merge: true}, nil
}

func decodeConfig(f guestproto.File) (map[string]any, error) {
	var doc map[string]any
	if strings.HasSuffix(f.Path, ".toml") {
		_, err := toml.Decode(string(f.Data), &doc)
		return doc, err
	}
	return doc, json.Unmarshal(f.Data, &doc)
}

func encodeConfig(path string, v any) ([]byte, error) {
	if strings.HasSuffix(path, ".toml") {
		var b bytes.Buffer
		err := toml.NewEncoder(&b).Encode(v)
		return b.Bytes(), err
	}
	return json.MarshalIndent(v, "", "  ")
}

// dropLocalGateway leaves a config file's gateway fields out when one of them is
// a URL on this computer's loopback, which a box can't reach; it says what it left out.
func dropLocalGateway(f guestproto.File, fields []string) (guestproto.File, string, error) {
	doc, err := decodeConfig(f)
	if err != nil {
		return f, "", err
	}
	local := ""
	for _, field := range fields {
		v, _ := agents.MCPField(doc, field)
		s, _ := v.(string)
		if u, err := url.Parse(s); err == nil && u.Host != "" && loopbackHost(u.Hostname()) {
			local = fmt.Sprintf("%s points at %s on this computer", field, u.Host)
			break
		}
	}
	if local == "" {
		return f, "", nil
	}
	var left []string
	for _, field := range fields {
		if _, ok := agents.TakeMCPField(doc, field); ok {
			left = append(left, field)
		}
		if parent, _, ok := strings.Cut(field, "."); ok {
			if m, isMap := doc[parent].(map[string]any); isMap && len(m) == 0 {
				delete(doc, parent)
			}
		}
	}
	if f.Data, err = encodeConfig(f.Path, doc); err != nil {
		return f, "", err
	}
	return f, fmt.Sprintf("%s: %s, so boxes leave out %s and use their own login", f.Path, local, strings.Join(left, ", ")), nil
}

// splitGatewaySecrets removes secret-looking remote gateway fields (such as
// ANTHROPIC_AUTH_TOKEN, ANTHROPIC_API_KEY, and secret custom headers) from a
// synced config file into a separate sealed merge file so real gateway keys
// never enter boxes. Plain http:// remote gateways are dropped outright because
// the HTTPS keys proxy cannot protect credentials sent over unencrypted HTTP.
func splitGatewaySecrets(f guestproto.File, fields []string) (guestproto.File, *guestproto.File, string, error) {
	doc, err := decodeConfig(f)
	if err != nil {
		return f, nil, "", err
	}
	for _, field := range fields {
		v, _ := agents.MCPField(doc, field)
		s, _ := v.(string)
		if u, err := url.Parse(s); err == nil && u.Scheme == "http" && u.Host != "" && !loopbackHost(u.Hostname()) {
			var left []string
			for _, gf := range fields {
				if _, ok := agents.TakeMCPField(doc, gf); ok {
					left = append(left, gf)
				}
				if parent, _, ok := strings.Cut(gf, "."); ok {
					if m, isMap := doc[parent].(map[string]any); isMap && len(m) == 0 {
						delete(doc, parent)
					}
				}
			}
			if f.Data, err = encodeConfig(f.Path, doc); err != nil {
				return f, nil, "", err
			}
			return f, nil, fmt.Sprintf("%s: %s uses plain http:// (%s), which the HTTPS keys proxy cannot protect; leaving out %s", f.Path, field, u.Host, strings.Join(left, ", ")), nil
		}
	}
	secretDoc := map[string]any{}
	found := false
	for _, field := range fields {
		v, ok := agents.MCPField(doc, field)
		if !ok {
			continue
		}
		str, ok := v.(string)
		if !ok || strings.TrimSpace(str) == "" {
			continue
		}
		isSecret := false
		if strings.HasSuffix(strings.ToUpper(field), "CUSTOM_HEADERS") {
			for _, line := range strings.Split(str, "\n") {
				if _, val, ok := strings.Cut(line, ":"); ok && keys.LooksSecret(strings.TrimSpace(val)) {
					isSecret = true
					break
				}
			}
		} else if keys.LooksSecret(str) {
			isSecret = true
		}
		if !isSecret {
			continue
		}
		agents.TakeMCPField(doc, field)
		agents.SetMCPField(secretDoc, field, str)
		found = true
		if parent, _, ok := strings.Cut(field, "."); ok {
			if m, isMap := doc[parent].(map[string]any); isMap && len(m) == 0 {
				delete(doc, parent)
			}
		}
	}
	if !found {
		return f, nil, "", nil
	}
	if f.Data, err = encodeConfig(f.Path, doc); err != nil {
		return f, nil, "", err
	}
	secData, err := encodeConfig(f.Path, secretDoc)
	if err != nil {
		return f, nil, "", err
	}
	return f, &guestproto.File{Path: f.Path, Mode: 0o600, Data: secData, Merge: true}, "", nil
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func configPaths(f guestproto.File) [][]byte {
	if ext := filepath.Ext(f.Path); ext != ".json" && ext != ".toml" {
		return nil
	}
	return notInBoxes.FindAll(f.Data, 3)
}

func fileKey(adapter string, f guestproto.File) string { return adapter + " " + f.Path }

func sumBytes(b []byte) [32]byte { return sha256.Sum256(b) }

// layerDiff describes how next differs from cur, one line per change.
func layerDiff(cur, next api.UserLayer) []string {
	var lines []string
	old := map[string][32]byte{}
	for a, files := range cur.Files {
		for _, f := range files {
			old[fileKey(a, f)] = sumBytes(f.Data)
		}
	}
	seen := map[string]bool{}
	for a, files := range next.Files {
		for _, f := range files {
			k := fileKey(a, f)
			seen[k] = true
			if prev, ok := old[k]; !ok {
				lines = append(lines, "+ "+f.Path)
			} else if prev != sumBytes(f.Data) {
				lines = append(lines, "~ "+f.Path)
			}
		}
	}
	for k := range old {
		if !seen[k] {
			_, path, _ := strings.Cut(k, " ")
			lines = append(lines, "- "+path)
		}
	}
	for name, data := range next.Adapters {
		if prev, ok := cur.Adapters[name]; !ok {
			lines = append(lines, "+ adapter "+name)
		} else if prev != data {
			lines = append(lines, "~ adapter "+name)
		}
	}
	for name := range cur.Adapters {
		if _, ok := next.Adapters[name]; !ok {
			lines = append(lines, "- adapter "+name)
		}
	}
	if cur.GitName != next.GitName || cur.GitEmail != next.GitEmail {
		lines = append(lines, fmt.Sprintf("~ git identity: %s <%s>", next.GitName, next.GitEmail))
	}
	if cur.UserSetup != next.UserSetup {
		lines = append(lines, "~ user-setup.sh (baked in at the next template build)")
	}
	sort.Strings(lines)
	return lines
}

// MCP rotation can leave ordinary configuration unchanged. Compare the sealed
// part's digest as well, without displaying or downloading its secret values.
func userSyncDiff(st api.UserState, next collected) []string {
	lines := layerDiff(st.Layer, next.layer)
	oldMCP := map[string]string{}
	oldGW := map[string]string{}
	for _, c := range st.Credentials {
		if name, ok := strings.CutSuffix(c.Part, "/mcp"); ok {
			oldMCP[name] = c.Digest
		}
		if name, ok := strings.CutSuffix(c.Part, "/gateway"); ok {
			oldGW[name] = c.Digest
		}
	}
	for name, files := range next.secrets {
		if digest, exists := oldMCP[name]; !exists || digest != api.SecretsDigest(files) {
			lines = append(lines, "~ MCP credentials for "+name)
		}
		delete(oldMCP, name)
	}
	for name := range oldMCP {
		lines = append(lines, "- MCP credentials for "+name)
	}
	for name, files := range next.gatewaySecrets {
		if digest, exists := oldGW[name]; !exists || digest != api.SecretsDigest(files) {
			lines = append(lines, "~ gateway credentials for "+name)
		}
		delete(oldGW, name)
	}
	for name := range oldGW {
		lines = append(lines, "- gateway credentials for "+name)
	}
	sort.Strings(lines)
	return lines
}

func userCommands() *cobra.Command {
	userCmd := &cobra.Command{Use: "user", Short: "Your agent config, MCP servers, and logins for every box", GroupID: "setup"}

	var yes bool
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Copy agent config and MCP servers from this computer into the user layer",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			c, err := collectLayer()
			if err != nil {
				return err
			}
			var st api.UserState
			if err := rpc.Call(ctx, sess, api.UserGet, struct{}{}, &st); err != nil {
				return err
			}
			for _, w := range c.warnings {
				fmt.Fprintln(os.Stderr, "warning:", w)
			}
			diff := userSyncDiff(st, c)
			if len(diff) == 0 && st.Version > 0 {
				fmt.Println("The user layer is up to date.")
				return nil
			}
			fmt.Println("Changes to the user layer:")
			for _, l := range diff {
				fmt.Println("  " + l)
			}
			for a, s := range c.secrets {
				fmt.Printf("  MCP secrets for %s kept apart from config (%d file)\n", a, len(s))
			}
			for a, s := range c.gatewaySecrets {
				fmt.Printf("  gateway secrets for %s kept apart from config (%d file; boxes receive placeholders)\n", a, len(s))
			}
			if cfg, err := loadConfig(ctx, sess); err == nil {
				for _, server := range realMCPKeys(c, cfg) {
					fmt.Printf("  MCP server %s has credentials that stay real in granted boxes. Header tokens need HTTPS targets: hutch config set mcp_hosts.%s <hosts[:port]>. Plain HTTP and native OAuth client secrets cannot use header substitution.\n", server, server)
				}
			}
			if !yes {
				if !term.IsTerminal(int(os.Stdin.Fd())) {
					return errors.New("not a terminal; pass --yes to apply")
				}
				if !confirm("Apply?") {
					return errors.New("not applied")
				}
			}
			p := api.UserPutConfigParams{BaseVersion: st.Version, Layer: c.layer, Secrets: c.secrets, GatewaySecrets: c.gatewaySecrets}
			if err := rpc.Call(ctx, sess, api.UserPutConfig, p, nil); err != nil {
				return err
			}
			fmt.Println("Applied. New boxes get it; running boxes keep what they have.")
			return nil
		}),
	}
	syncCmd.Flags().BoolVar(&yes, "yes", false, "apply without asking")

	status := &cobra.Command{
		Use:   "status",
		Short: "Show what the user layer holds",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var st api.UserState
			if err := rpc.Call(ctx, sess, api.UserGet, struct{}{}, &st); err != nil {
				return err
			}
			set, err := agents.Load(st.Layer.Adapters)
			if err != nil {
				return err
			}
			logins := map[string]api.Credentials{}
			for _, c := range st.Credentials {
				logins[c.Part] = c
			}
			for _, a := range set.Sorted() {
				line := fmt.Sprintf("%-8s config: %d files", a.Name, len(st.Layer.Files[a.Name]))
				if a.Login != "" {
					switch state := loginState(a, logins); state {
					case "":
						line += fmt.Sprintf(", logged in (updated %s)", ago(logins[a.Name].Updated))
					default:
						line += ", " + state + ": hutch login " + a.Name
					}
				}
				if _, ok := logins[a.Name+"/mcp"]; ok {
					line += ", MCP secrets"
				}
				fmt.Println(line)
			}
			if st.Layer.GitName != "" || st.Layer.GitEmail != "" {
				fmt.Printf("git      %s <%s>\n", st.Layer.GitName, st.Layer.GitEmail)
			}
			if st.Layer.UserSetup != "" {
				fmt.Println("user-setup.sh present")
			}
			if st.Version == 0 {
				fmt.Println("\nNothing synced yet: hutch user sync")
			}
			return nil
		}),
	}

	userCmd.AddCommand(syncCmd, status)
	return userCmd
}

// loginState is "" when the user layer holds an adapter's login with every file
// the adapter declares, else "not logged in" or "login incomplete".
func loginState(a *agents.Adapter, logins map[string]api.Credentials) string {
	c, ok := logins[a.Name]
	if !ok {
		return "not logged in"
	}
	have := map[string]bool{}
	for _, f := range c.Files {
		have[f.Path] = true
	}
	for _, src := range a.Credentials {
		if !have[src.File] {
			return "login incomplete"
		}
	}
	return ""
}

// missingLogins lists the adapters with a login that the user layer lacks.
func missingLogins(st api.UserState) ([]string, error) {
	set, err := agents.Load(st.Layer.Adapters)
	if err != nil {
		return nil, err
	}
	logins := map[string]api.Credentials{}
	for _, c := range st.Credentials {
		logins[c.Part] = c
	}
	var missing []string
	for _, a := range set.Sorted() {
		if a.Login != "" && loginState(a, logins) != "" {
			missing = append(missing, a.Name)
		}
	}
	return missing, nil
}

func loginCommand() *cobra.Command {
	var from string
	var useBox bool
	cmd := &cobra.Command{
		Use:     "login [<agent>...]",
		Short:   "Log in to agents and GitHub; uses host-side OAuth when supported, else a scratch box",
		GroupID: "setup",
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			ensureGitIdentity(ctx, sess)
			var st api.UserState
			if err := rpc.Call(ctx, sess, api.UserGet, struct{}{}, &st); err != nil {
				return err
			}
			set, err := agents.Load(st.Layer.Adapters)
			if err != nil {
				return err
			}
			// With no names, only what isn't logged in yet.
			names := args
			if len(names) == 0 {
				if names, err = missingLogins(st); err != nil {
					return err
				}
				if len(names) == 0 {
					fmt.Println("Everything is logged in. hutch login <agent> logs in to one again.")
					return nil
				}
			}
			for _, n := range names {
				if a := set[n]; a == nil || (a.Login == "" && a.OAuth == nil) {
					return fmt.Errorf("no login for %q", n)
				}
			}
			if from != "" {
				var failed []string
				for _, n := range names {
					var c api.Credentials
					if err := rpc.Call(ctx, sess, api.UserCapture, api.CaptureParams{Box: from, Adapter: n}, &c); err != nil {
						fmt.Fprintf(os.Stderr, "%s: %v\n", n, err)
						failed = append(failed, n)
						continue
					}
					fmt.Printf("Saved the %s login from %s.\n", n, from)
				}
				if len(failed) > 0 {
					return fmt.Errorf("no login saved for %s", strings.Join(failed, ", "))
				}
				return nil
			}
			// Run adapters with native host-side OAuth (e.g. gh Device Flow) directly
			// on hutchd without booting a scratch VM unless --box was explicitly asked.
			var boxNames []string
			for _, n := range names {
				if !useBox && set[n].OAuth != nil {
					if err := runHostOAuth(ctx, sess, api.AuthOAuthStartParams{Adapter: n}); err != nil {
						return fmt.Errorf("%s host oauth: %w", n, err)
					}
					continue
				}
				boxNames = append(boxNames, n)
			}
			if len(boxNames) == 0 {
				return nil
			}
			var b api.Box
			if err := rpc.CallOutput(ctx, sess, api.UserLoginBox, api.LoginParams{Adapters: boxNames}, &b, os.Stdout, os.Stderr); err != nil {
				return err
			}
			defer rpc.Call(context.Background(), sess, api.BoxRm, api.IDParams{ID: b.ID}, nil)
			for _, n := range boxNames {
				fmt.Printf("\n==> %s: %s\n", n, set[n].Login)
				stop := forwardNewPorts(ctx, sess, b.ID)
				err := terminal(ctx, sess, b.ID, []string{"bash", "-lc", set[n].Login})
				stop()
				if err != nil {
					return fmt.Errorf("%s login: %w", n, err)
				}
				var c api.Credentials
				if err := rpc.Call(ctx, sess, api.UserCapture, api.CaptureParams{Box: b.ID, Adapter: n}, &c); err != nil {
					return err
				}
				fmt.Printf("Saved the %s login; new boxes get it.\n", n)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&from, "from", "", "save logins already made in this box instead of logging in again")
	cmd.Flags().BoolVar(&useBox, "box", false, "force logging in inside a scratch box even when host-side OAuth is available")
	return cmd
}

// forwardNewPorts makes ports that start listening in the box reachable on this
// machine's localhost, so a login's browser callback reaches the box.
func forwardNewPorts(ctx context.Context, sess *yamux.Session, box string) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	ports := func() map[int]bool {
		var st guestproto.Status
		if err := rpc.Call(ctx, sess, api.BoxStatus, api.IDParams{ID: box}, &st); err != nil {
			return nil
		}
		m := map[int]bool{}
		for _, p := range st.Ports {
			m[p.Port] = true
		}
		return m
	}
	before := ports()
	var mu sync.Mutex
	var listeners []net.Listener
	go func() {
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
			for port := range ports() {
				if before[port] {
					continue
				}
				before[port] = true
				ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
				if err != nil {
					fmt.Fprintf(os.Stderr, "\r\n[hutch] can't forward localhost:%d: %v\r\n", port, err)
					continue
				}
				mu.Lock()
				listeners = append(listeners, ln)
				mu.Unlock()
				fmt.Fprintf(os.Stderr, "\r\n[hutch] localhost:%d now reaches the box\r\n", port)
				go serveForward(ctx, sess, box, port, ln)
			}
		}
	}()
	return func() {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		for _, ln := range listeners {
			ln.Close()
		}
	}
}

func serveForward(ctx context.Context, sess *yamux.Session, box string, port int, ln net.Listener) {
	serveForwardTo(ctx, sess, box, port, ln, os.Stderr)
}

func serveForwardTo(ctx context.Context, sess *yamux.Session, box string, port int, ln net.Listener, errOut io.Writer) {
	if errOut == nil {
		errOut = io.Discard
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			conn, err := rpc.OpenStream(ctx, sess, api.BoxDial, api.DialParams{ID: box, Port: port})
			if err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(errOut, "%s:%d: %v\n", box, port, err)
				}
				return
			}
			var r guestproto.Response
			if err := wire.Read(conn, &r); err != nil || r.Type != guestproto.RespOK {
				if err == nil {
					err = errors.New(r.Error)
				}
				fmt.Fprintf(errOut, "%s:%d: %v\n", box, port, err)
				conn.Close()
				return
			}
			rpc.Splice(c, conn)
		}()
	}
}
