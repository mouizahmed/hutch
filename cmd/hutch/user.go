package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/userlayer"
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
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return c, err
	}
	root, err := os.OpenRoot(realHome)
	if err != nil {
		return c, err
	}
	defer root.Close()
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
	var excluded, protected []string
	for _, adapters := range []agents.Set{agents.Builtin(), set} {
		for _, a := range adapters.Sorted() {
			excluded = append(excluded, a.ConfigExclude...)
			for _, src := range a.Credentials {
				excluded = append(excluded, src.File)
			}
			for _, src := range a.Config {
				if len(src.Keys) > 0 || len(src.Gateway) > 0 || a.MCP != nil && a.MCP.Matches(src.File) {
					protected = append(protected, src.File)
				}
			}
		}
	}
	excluded = uniquePaths(excluded)
	protected = uniquePaths(append(protected, excluded...))
	total := 0
	for _, a := range set.Sorted() {
		if warning := scopedMCPWarning(home, a); warning != "" {
			c.warnings = append(c.warnings, warning)
		}
		var referenced []string
		seen := map[string]bool{}
		for _, src := range a.Config {
			files, err := readLocal(root, src, excluded, false, &c.warnings)
			if err != nil {
				return c, err
			}
			for _, f := range files {
				if len(src.CommandPaths) > 0 {
					paths, warnings, err := configCommandPaths(f, src.CommandPaths, home)
					if err != nil {
						return c, fmt.Errorf("%s: %w", f.Path, err)
					}
					referenced = append(referenced, paths...)
					c.warnings = append(c.warnings, warnings...)
				}
				if len(src.Gateway) > 0 {
					var note string
					if f, note, err = dropLocalGateway(f, src.Gateway); err != nil {
						return c, fmt.Errorf("%s: %w", src.File, err)
					}
					if note != "" {
						c.warnings = append(c.warnings, note)
					}
					if f, note, err = userlayer.DropEnvSecrets(f, src.Gateway); err != nil {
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
				if a.MCP != nil && a.MCP.Matches(f.Path) {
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
				seen[f.Path] = true
			}
		}
		for _, name := range uniquePaths(referenced) {
			if seen[name] {
				continue
			}
			files, err := readLocal(root, agents.Source{File: name}, protected, true, &c.warnings)
			if err != nil {
				return c, err
			}
			for _, f := range files {
				if seen[f.Path] {
					continue
				}
				f.Data = bytes.ReplaceAll(f.Data, []byte(filepath.ToSlash(home)+"/"), []byte(boxHome+"/"))
				total += len(f.Data)
				c.layer.Files[a.Name] = append(c.layer.Files[a.Name], f)
				seen[f.Path] = true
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
			if a.MCP.Matches(f.Path) {
				for name, server := range agents.MCPServers(f.Path, f.Data, a.MCP.Key) {
					urls[a.MCP.ServerID(f.Path, name)] = a.MCP.URL(server)
				}
			}
		}
		for _, f := range files {
			for name, server := range agents.MCPServers(f.Path, f.Data, a.MCP.Key) {
				configured, _ := hosts[name].Value.([]string)
				raw := len(agents.MCPSecretValues(server, a.MCP.RawSecrets)) > 0
				if seen[name] || !raw && (len(keys.MCPHosts(urls[a.MCP.ServerID(f.Path, name)], configured)) > 0 || len(agents.MCPSecretValues(server, a.MCP.Secrets)) == 0) {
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

// skipLocal applies to both the source path and the resolved symlink target.
func skipLocal(name string, excluded []string) bool {
	for component := range strings.SplitSeq(name, "/") {
		if component == ".trash" || component == ".in_use" {
			return true
		}
	}
	for current := name; current != "." && current != "/"; current = path.Dir(current) {
		for _, pattern := range excluded {
			pattern = strings.TrimSuffix(pattern, "/")
			candidate := "~/" + current
			if prefix, tail, ok := strings.Cut(pattern, "/**/"); ok {
				if !strings.HasPrefix(candidate, prefix+"/") {
					continue
				}
				pattern, candidate = tail, path.Base(candidate)
			}
			if matched, _ := path.Match(pattern, candidate); matched {
				return true
			}
		}
	}
	return false
}

func uniquePaths(paths []string) []string {
	sort.Strings(paths)
	return slices.Compact(paths)
}

// readLocal reads an adapter source, keeping the original paths of symlinked
// entries while copying their content from inside home.
func readLocal(root *os.Root, src agents.Source, excluded []string, referenced bool, warnings *[]string) ([]guestproto.File, error) {
	name := path.Clean(strings.TrimPrefix(src.File, "~/"))
	var files []guestproto.File
	active := map[string]bool{}
	var walk func(string) error
	walk = func(name string) error {
		if skipLocal(name, excluded) {
			return nil
		}
		resolved, err := filepath.EvalSymlinks(filepath.Join(root.Name(), filepath.FromSlash(name)))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if info, err := root.Lstat(name); err != nil || info.Mode()&os.ModeSymlink == 0 {
					if referenced {
						*warnings = append(*warnings, fmt.Sprintf("referenced command path ~/%s does not exist", name))
					}
					return nil
				}
			}
			*warnings = append(*warnings, fmt.Sprintf("skipping ~/%s: cannot resolve path (%v)", name, err))
			return nil
		}
		rel, err := filepath.Rel(root.Name(), resolved)
		if err != nil || !filepath.IsLocal(rel) {
			*warnings = append(*warnings, fmt.Sprintf("skipping ~/%s: symlink leaves home", name))
			return nil
		}
		target := filepath.ToSlash(rel)
		if skipLocal(target, excluded) {
			return nil
		}
		if target == "." || active[target] || strings.HasPrefix(name, target+"/") {
			*warnings = append(*warnings, fmt.Sprintf("skipping ~/%s: symlink loop", name))
			return nil
		}
		info, err := root.Stat(target)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if !src.Dir() && !referenced {
				return fmt.Errorf("~/%s is a directory", name)
			}
			entries, err := fs.ReadDir(root.FS(), target)
			if err != nil {
				return err
			}
			active[target] = true
			defer delete(active, target)
			for _, entry := range entries {
				if err := walk(path.Join(name, entry.Name())); err != nil {
					return err
				}
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := root.ReadFile(target)
		if err != nil {
			return err
		}
		mode := uint32(0o600)
		if src.Dir() || referenced {
			mode = uint32(info.Mode().Perm())
		}
		f := guestproto.File{Path: "~/" + name, Mode: mode, Data: data}
		if len(src.Keys) > 0 {
			subset, err := agents.JSONKeys(data, src.Keys)
			if err != nil || subset == nil {
				return err
			}
			f.Data, f.Merge = subset, true
		}
		files = append(files, f)
		return nil
	}
	err := walk(name)
	return files, err
}

// The secret splitting is shared with hutchd's user layer editor.
func splitSecrets(f guestproto.File, key string, fields []string) (guestproto.File, *guestproto.File, error) {
	return userlayer.SplitMCPSecrets(f, key, fields)
}

func dropLocalGateway(f guestproto.File, fields []string) (guestproto.File, string, error) {
	return userlayer.DropLocalGateway(f, fields)
}

func splitGatewaySecrets(f guestproto.File, fields []string) (guestproto.File, *guestproto.File, string, error) {
	return userlayer.SplitGatewaySecrets(f, fields)
}

func configPaths(f guestproto.File) [][]byte {
	if ext := filepath.Ext(f.Path); ext != ".json" && ext != ".jsonc" && ext != ".toml" {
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
			delete(set, "gh") // hutch github ls
			for _, a := range set.Sorted() {
				line := fmt.Sprintf("%-8s config: %d files", a.Name, len(st.Layer.Files[a.Name]))
				if a.OAuth != nil {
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

// missingLogins is the adapters hutchd can sign in to that aren't logged in, or
// whose provider refuses the login. An expired one refreshes by itself. GitHub
// has accounts instead, so it's never among them.
func missingLogins(set agents.Set, entries []api.AuthEntry) []string {
	works := map[string]bool{}
	for _, e := range entries {
		switch e.Health {
		case auth.HealthMissing, auth.HealthRevoked:
		default:
			works[e.Name] = true
		}
	}
	var missing []string
	for _, a := range set.Sorted() {
		if a.OAuth != nil && a.Name != "gh" && !works[a.Name] {
			missing = append(missing, a.Name)
		}
	}
	return missing
}

func loginCommand() *cobra.Command {
	var profile string
	cmd := &cobra.Command{
		Use:   "login [<agent>...]",
		Short: "Log in to agents and GitHub: hutchd signs in to each one itself",
		Long: "Log in to agents and GitHub: hutchd signs in to each one itself.\n\n" +
			"gh signs in to a GitHub account, and again to another one (hutch github lists them).",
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
				var status api.AuthStatusResult
				if err := rpc.Call(ctx, sess, api.AuthStatus, api.AuthStatusParams{Profile: profile}, &status); err != nil {
					return err
				}
				var accounts api.GitHubAccounts
				if err := rpc.Call(ctx, sess, api.GitHubList, api.GitHubParams{}, &accounts); err != nil {
					return err
				}
				if names = missingLogins(set, status.Entries); len(accounts.Accounts) == 0 {
					names = append(names, "gh")
				}
				if len(names) == 0 {
					fmt.Println("Everything is logged in. hutch login <agent> logs in to one again.")
					return nil
				}
			}
			for _, n := range names {
				a := set[n]
				if a == nil {
					return fmt.Errorf("no agent %q", n)
				}
				if a.OAuth == nil {
					return fmt.Errorf("%s has no sign-in through hutchd; seal an API key for it instead: hutch auth set %s", n, n)
				}
			}
			for _, n := range names {
				p := api.AuthOAuthStartParams{Adapter: n, Profile: profile}
				if n == "gh" {
					p.Profile = "" // an account, which no profile holds
				}
				if err := runHostOAuth(ctx, sess, p); err != nil {
					return fmt.Errorf("%s: %w", n, err)
				}
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile to sign in to agents in (default: the default profile)")
	return cmd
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
