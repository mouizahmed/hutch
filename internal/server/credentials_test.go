package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

// A proxy controls new requests; it cannot take raw secrets out of a source
// snapshot. This also covers missing provenance and wildcard grants.
func TestInheritedLogins(t *testing.T) {
	for _, tt := range []struct {
		name       string
		had, creds []string
		allowed    bool
	}{
		{"same", []string{"claude", "gh"}, []string{"gh", "claude"}, true},
		{"broader", []string{"gh"}, []string{"gh", "claude"}, true},
		{"narrower", []string{"gh", "claude"}, []string{"gh"}, false},
		{"wildcard narrowed", []string{"*"}, []string{"gh"}, false},
		{"all", []string{"*"}, []string{"*"}, true},
		{"none", []string{}, []string{}, true},
		{"unknown", nil, []string{}, false},
		{"unknown broad", nil, []string{"*"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := inheritedLogins(tt.had, tt.creds)
			if (err == nil) != tt.allowed {
				t.Fatalf("allowed=%v err=%v", tt.allowed, err)
			}
		})
	}
}

// Older captures included every section of Claude's credentials file. A managed
// login update must neither distribute its MCP session nor replace one in a box.
func TestLegacyClaudeCaptureScopesLoginAndProxy(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "scope.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.db.Close()
	s := &Server{store: st, master: durable.NewKey()}
	a := agents.Builtin()["claude"]
	const login = "synthetic-agent-access-token"
	const mcp = "synthetic-native-mcp-access-token"
	files := []guestproto.File{{Path: a.Credentials[0].File, Data: []byte(`{"claudeAiOauth":{"accessToken":"` + login + `"},"mcpOAuth":{"fixture":{"accessToken":"` + mcp + `"}}}`)}}
	data, _ := json.Marshal(files)
	if _, _, err := st.putLayerPart(loginFilesPart(defaultProfile, a.Name), 0, data); err != nil {
		t.Fatal(err)
	}
	// Model a pre-upgrade proxy table, which also discovered the native MCP token.
	if err := s.putLoginSecrets(defaultProfile, a.Name, []keys.Secret{
		{Key: "accesstoken", Real: login, Placeholders: []string{"agent-placeholder"}},
		{Key: "accesstoken", Real: mcp, Placeholders: []string{"mcp-placeholder"}},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.boxFiles([]string{"default:" + a.Name})
	if err != nil || len(got) != 1 {
		t.Fatalf("login files: %v, %v", got, err)
	}
	if !got[0].Merge || strings.Contains(string(got[0].Data), "mcpOAuth") || strings.Contains(string(got[0].Data), mcp) {
		t.Fatal("legacy capture would overwrite or distribute a box's native MCP session")
	}
	table, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	if len(table.Logins) != 1 || len(table.Logins[0].Secrets) != 1 || table.Logins[0].Secrets[0].Real != login {
		t.Fatal("native MCP token was exposed to the agent provider's proxy targets")
	}
	if err := s.syncSecrets(defaultProfile, a, files); err != nil {
		t.Fatal(err)
	}
	secrets, err := s.loginSecrets(defaultProfile, a.Name)
	if err != nil || len(secrets) != 1 || secrets[0].Real != login {
		t.Fatal("new login capture included native MCP credentials")
	}
}
