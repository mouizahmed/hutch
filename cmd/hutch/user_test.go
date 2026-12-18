package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

// A gateway on this computer's loopback can't be reached from a box: the
// built-in Claude adapter's gateway fields go, the rest of the file stays, and a
// remote gateway is synced as it is.
func TestDropLocalGateway(t *testing.T) {
	var fields []string
	for _, src := range agents.Builtin()["claude"].Config {
		if src.File == "~/.claude/settings.json" {
			fields = src.Gateway
		}
	}
	local := guestproto.File{Path: "~/.claude/settings.json", Data: []byte(`{"model": "opus", "env": {"ANTHROPIC_BASE_URL": "http://127.0.0.1:8317", "ANTHROPIC_AUTH_TOKEN": "tok"}}`)}
	f, note, err := dropLocalGateway(local, fields)
	if err != nil || note == "" || strings.Contains(string(f.Data), "ANTHROPIC") || strings.Contains(string(f.Data), `"env"`) || !strings.Contains(string(f.Data), `"opus"`) {
		t.Fatalf("local gateway: %s, %q, %v", f.Data, note, err)
	}
	remote := guestproto.File{Path: local.Path, Data: []byte(`{"env": {"ANTHROPIC_BASE_URL": "https://gateway.example", "ANTHROPIC_AUTH_TOKEN": "tok"}}`)}
	if f, note, err := dropLocalGateway(remote, fields); err != nil || note != "" || string(f.Data) != string(remote.Data) {
		t.Fatalf("remote gateway changed: %s, %q, %v", f.Data, note, err)
	}
}

// MCP env values and auth headers are secrets: with the built-in adapters'
// declarations they must leave the config part entirely.
func TestSplitSecrets(t *testing.T) {
	set := agents.Builtin()
	for agent, f := range map[string]guestproto.File{
		"claude": {Path: "~/.claude.json", Data: []byte(`{"mcpServers": {"db": {"command": "pg-mcp", "env": {"PGPASSWORD": "hunter2"}}, "api": {"type": "http", "url": "https://mcp.example", "headers": {"Authorization": "Bearer s3cret"}}, "fs": {"command": "fs"}}}`)},
		"codex":  {Path: "~/.codex/config.toml", Data: []byte("[mcp_servers.db]\ncommand = \"pg-mcp\"\n[mcp_servers.db.env]\nPGPASSWORD = \"hunter2\"\n[mcp_servers.api]\nurl = \"https://mcp.example\"\n[mcp_servers.api.http_headers]\nAuthorization = \"Bearer s3cret\"\n")},
	} {
		mcp := set[agent].MCP
		cfg, secret, err := splitSecrets(f, mcp.Key, mcp.Secrets)
		if err != nil {
			t.Fatal(err)
		}
		c := string(cfg.Data)
		if strings.Contains(c, "hunter2") || strings.Contains(c, "s3cret") || !strings.Contains(c, "pg-mcp") || !strings.Contains(c, "mcp.example") {
			t.Errorf("%s config: %s", agent, c)
		}
		if secret == nil || !secret.Merge || !strings.Contains(string(secret.Data), "hunter2") || !strings.Contains(string(secret.Data), "s3cret") {
			t.Errorf("%s secret: %+v", agent, secret)
		}
	}
}

func TestNestedOAuthSecretIsNotOrdinaryConfig(t *testing.T) {
	f := guestproto.File{Path: "~/.codex/config.toml", Data: []byte("[mcp_servers.api]\nurl=\"https://mcp.example\"\n[mcp_servers.api.oauth]\nclient_id=\"public-client\"\nclient_secret=\"private-client-secret\"\n")}
	plain, secrets, err := splitSecrets(f, "mcp_servers", []string{"oauth.client_secret"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain.Data), "private-client-secret") || !strings.Contains(string(plain.Data), "public-client") {
		t.Fatal("OAuth client secret leaked into ordinary config or public client ID was removed")
	}
	if secrets == nil || !secrets.Merge || !strings.Contains(string(secrets.Data), "private-client-secret") {
		t.Fatal("OAuth client secret was not retained in the credential layer")
	}
}

func TestUserSyncDetectsCredentialOnlyChanges(t *testing.T) {
	files := []guestproto.File{{Path: "~/.codex/config.toml", Data: []byte("private-token")}}
	next := collected{secrets: map[string][]guestproto.File{"codex": files}}
	state := api.UserState{Credentials: []api.Credentials{{Part: "codex/mcp", Digest: api.SecretsDigest(files)}}}
	if len(userSyncDiff(state, next)) != 0 {
		t.Fatal("unchanged credentials were reported as changed")
	}
	files[0].Data = []byte("rotated-private-token")
	if got := userSyncDiff(state, next); len(got) != 1 || got[0] != "~ MCP credentials for codex" {
		t.Fatalf("secret-only rotation was ignored or disclosed: %q", got)
	}
	if got := userSyncDiff(state, collected{}); len(got) != 1 || got[0] != "- MCP credentials for codex" {
		t.Fatalf("secret-only removal was ignored: %q", got)
	}
}

func TestScopedMCPWarning(t *testing.T) {
	home := t.TempDir()
	a := agents.Builtin()["claude"]
	path := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"global":{}},"projects":{"/private/project":{"mcpServers":{"local":{"env":{"TOKEN":"do-not-display"}}}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	warning := scopedMCPWarning(home, a)
	if warning == "" || strings.Contains(warning, "do-not-display") || strings.Contains(warning, "/private/project") {
		t.Fatalf("missing or unsafe warning: %q", warning)
	}
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"global":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if warning := scopedMCPWarning(home, a); warning != "" {
		t.Fatalf("user scope should transfer: %q", warning)
	}
}

func TestMissingLogins(t *testing.T) {
	set := agents.Builtin()
	got := missingLogins(set, []api.AuthEntry{
		{Name: "claude", Health: auth.HealthExpired}, // it refreshes by itself
		{Name: "codex", Health: auth.HealthRevoked},
		{Name: "agy", Health: auth.HealthMissing},
	})
	for name, want := range map[string]bool{"claude": false, "gh": false, "codex": true, "agy": true, "opencode": true} {
		if slices.Contains(got, name) != want {
			t.Errorf("%s missing = %v, want %v (%v)", name, !want, want, got)
		}
	}
}

func TestCollectPortableConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	link := func(name, target string) {
		t.Helper()
		p := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot create symlinks: %v", err)
			}
			t.Fatalf("symlink %s: %v", name, err)
		}
	}

	write(".claude/skills/native/SKILL.md", "native")
	write("dotfiles/skill/SKILL.md", "linked")
	write("dotfiles/skill/bin/run", "executable")
	write(".agents/skills/shared/SKILL.md", "shared")
	write(".config/opencode/plugins/fixture.ts", "plugin")
	write(".config/opencode/command/fixture.md", "legacy command")
	write(".pi/agent/extensions/fixture.ts", "extension")
	for _, excluded := range []string{".claude/skills/synced/large", ".claude/plugins/cache/large", ".claude/skills/.trash/large"} {
		if err := os.Truncate(write(excluded, ""), maxConfigBytes+1); err != nil {
			t.Fatal(err)
		}
	}
	link(".claude/skills/synced-alias", "../../.claude/skills/synced")
	link(".claude/skills/linked", "../../dotfiles/skill")
	link(".claude/skills/linked-again", filepath.Join(home, "dotfiles/skill"))
	link("dotfiles/skill/back", ".")
	link(".claude/skills/cycle", "cycle")
	link(".claude/skills/home-loop", "../..")
	link(".claude/skills/outside", t.TempDir())
	link(".claude/skills/credential", write(".codex/auth.json", "must not sync"))
	link(".claude/skills/state", write(".pi/agent/models.json", "must not sync"))

	c, err := collectLayer()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, files := range c.layer.Files {
		for _, f := range files {
			if _, duplicate := got[f.Path]; duplicate {
				t.Errorf("duplicate path %s", f.Path)
			}
			if runtime.GOOS != "windows" && strings.HasSuffix(f.Path, "/bin/run") && f.Mode != 0o700 {
				t.Errorf("mode of %s = %o", f.Path, f.Mode)
			}
			got[f.Path] = string(f.Data)
		}
	}
	want := map[string]string{
		"~/.claude/skills/native/SKILL.md":       "native",
		"~/.claude/skills/linked/SKILL.md":       "linked",
		"~/.claude/skills/linked/bin/run":        "executable",
		"~/.claude/skills/linked-again/SKILL.md": "linked",
		"~/.claude/skills/linked-again/bin/run":  "executable",
		"~/.agents/skills/shared/SKILL.md":       "shared",
		"~/.config/opencode/plugins/fixture.ts":  "plugin",
		"~/.config/opencode/command/fixture.md":  "legacy command",
		"~/.pi/agent/extensions/fixture.ts":      "extension",
	}
	if !maps.Equal(got, want) {
		t.Errorf("synced files = %v, want %v", got, want)
	}
	warnings := strings.Join(c.warnings, "\n")
	for _, expected := range []string{"linked/back: symlink loop", "home-loop: symlink loop", "cycle: cannot resolve path", "outside: symlink leaves home"} {
		if !strings.Contains(warnings, expected) {
			t.Errorf("missing warning %q in %q", expected, warnings)
		}
	}
}

func TestCollectMCPConfigSealsNewAdapters(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	for path, data := range map[string]string{
		".config/opencode/opencode.json": `{"mcp":{"fixture":{"type":"local","command":["node","fixture"],"environment":{"TOKEN":"private-env"}}}}`,
		".config/opencode/opencode.jsonc": `{// comment
		    "mcp":{"servers":{"fixture":{"type":"remote","url":"https://example.com/mcp","headers":{"Authorization":"private-header"},},},},
		  }`,
		".pi/agent/mcp.json": `{"mcpServers":{"fixture":{"url":"https://example.com/mcp","env":{"TOKEN":"private-env"},"headers":{"Authorization":"private-header"}}}}`,
	} {
		p := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := collectLayer()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"opencode", "pi"} {
		a := agents.Builtin()[name]
		files, sealed := c.layer.Files[name], c.secrets[name]
		if len(files) == 0 || len(files) != len(sealed) {
			t.Fatalf("%s: want one sealed part per config file", name)
		}
		for i, f := range files {
			if strings.Contains(string(f.Data), "private-") || len(agents.MCPServers(f.Path, f.Data, a.MCP.Key)) != 1 {
				t.Errorf("%s: ordinary config lost its server or contains a secret", f.Path)
			}
			part := sealed[i]
			servers := agents.MCPServers(part.Path, part.Data, a.MCP.Key)
			values := agents.MCPSecretValues(servers["fixture"], a.MCP.Secrets)
			if part.Path != f.Path || !part.Merge || len(values) == 0 {
				t.Errorf("%s: missing sealed values to merge", f.Path)
			}
		}
	}
}

func TestCollectReferencedCommandPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	settings, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{"hooks": []any{
				map[string]string{"type": "command", "command": `bash ~/dotfiles/hook.sh; cat "$HOME/.codex/auth.json"`},
				map[string]string{"type": "command", "command": fmt.Sprintf("bash %q", filepath.ToSlash(filepath.Join(home, ".claude", "hooks", "absolute.sh")))},
				map[string]string{"type": "command", "command": `ls "${HOME}/dotfiles/hooks with spaces"; bash "$HOME/missing.sh"`},
				map[string]string{"type": "command", "command": `bash "$HOME/dotfiles/hook.sh"`},
			}}},
		},
		"statusLine": map[string]string{"type": "command", "command": `bash "$HOME/.claude/hooks/status line.sh" $(echo ready)`},
		"other":      map[string]string{"command": `bash "$HOME/dotfiles/ignored.sh"`},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		".claude/settings.json":             string(settings),
		".codex/auth.json":                  "fixture state",
		".claude/hooks/absolute.sh":         "absolute",
		".claude/hooks/status line.sh":      "status",
		"dotfiles/hook.sh":                  "hook",
		"dotfiles/hooks with spaces/lib.sh": "lib",
		"dotfiles/ignored.sh":               "ignore",
	} {
		p := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	c, err := collectLayer()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range c.layer.Files["claude"] {
		paths = append(paths, f.Path)
		if f.Path == "~/.claude/settings.json" {
			if !strings.Contains(string(f.Data), "/home/dev/.claude/hooks/absolute.sh") {
				t.Errorf("absolute command was not rewritten: %s", f.Data)
			}
		} else if runtime.GOOS != "windows" && f.Mode != 0o750 {
			t.Errorf("%s mode = %o", f.Path, f.Mode)
		}
	}
	slices.Sort(paths)
	want := []string{"~/.claude/hooks/absolute.sh", "~/.claude/hooks/status line.sh", "~/.claude/settings.json", "~/dotfiles/hook.sh", "~/dotfiles/hooks with spaces/lib.sh"}
	if !slices.Equal(paths, want) {
		t.Errorf("synced paths = %q, want %q", paths, want)
	}
	if got := strings.Join(c.warnings, "\n"); !strings.Contains(got, "referenced command path ~/missing.sh does not exist") {
		t.Errorf("missing path warning: %q", got)
	}
}
