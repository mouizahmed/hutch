package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

func TestFoldProviderNameClashes(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprint(conflict), func(t *testing.T) {
			s := newTestServer(t)
			p := api.AuthSetParams{Name: "openrouter", Kind: "provider", APIKey: "custom-fixture-key", Protocol: "openai", BaseURL: "https://openrouter.ai/api/v1"}
			r, err := s.authRecordFor(&p)
			if err != nil {
				t.Fatal(err)
			}
			put := map[string][]byte{}
			put[authRecordPart(defaultProfile, r.ID)], _ = json.Marshal(r)
			put[authKeysPart(defaultProfile, r.ID)], _ = json.Marshal([]keys.Secret{{Real: p.APIKey, Placeholders: []string{"fixture-placeholder"}}})
			if conflict {
				put[providerKeyPart(defaultProfile, "openrouter")], _ = json.Marshal(providerKey{Value: "builtin-fixture-key"})
			}
			if err := s.store.putLayerParts(put); err != nil {
				t.Fatal(err)
			}
			if err := s.foldProviderNameClashes(); err != nil {
				t.Fatal(err)
			}
			key, err := s.providerKey(defaultProfile, "openrouter")
			want := p.APIKey
			if conflict {
				want = "builtin-fixture-key"
			}
			if err != nil || key.Value != want {
				t.Fatalf("key mismatch: %v", err)
			}
			if rec, err := s.authRecord(defaultProfile, r.ID); err != nil || rec != nil {
				t.Fatalf("custom record remains: %v", err)
			}
			before, err := s.store.layerParts("")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.foldProviderNameClashes(); err != nil {
				t.Fatal(err)
			}
			after, err := s.store.layerParts("")
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("fold is not idempotent: %v", err)
			}
			if conflict {
				res, err := s.doctor(t.Context(), nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(res.(api.DoctorResult).Checks, func(c api.Check) bool {
					return c.Name == "credential migration" && strings.Contains(c.Detail, "conflicting custom key")
				}) {
					t.Fatal("doctor omitted clash")
				}
			}
		})
	}
}

func TestMigrateProviderCredentials(t *testing.T) {
	s := newTestServer(t)
	if err := s.store.deleteLayerPart(providerMigrationPart); err != nil {
		t.Fatal(err)
	}
	if _, err := s.createProfile(t.Context(), api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rows := []struct{ id, provider string }{
		{"claude", "anthropic"}, {"pi", "anthropic"}, {"opencode", "anthropic"},
		{"pi:anthropic", "anthropic"}, {"opencode:anthropic", "anthropic"},
		{"codex", "openai"}, {"pi:openai", "openai"}, {"opencode:openai", "openai"},
		{"agy", "google"}, {"pi:gemini", "google"}, {"opencode:gemini", "google"},
		{"pi:openrouter", "openrouter"}, {"opencode:openrouter", "openrouter"},
		{"pi:xai", "xai"}, {"opencode:xai", "xai"},
		{"pi:mistral", "mistral"}, {"opencode:mistral", "mistral"},
		{"provider/model-gateway", ""},
	}
	put := map[string][]byte{}
	for _, row := range rows {
		p := api.AuthSetParams{Name: row.id, APIKey: "fixture-key-" + row.provider}
		if row.provider == "" {
			p.BaseURL, p.Protocol = "https://models.example.com/v1", "openai"
		}
		r, err := s.authRecordFor(&p)
		if err != nil {
			t.Fatal(err)
		}
		r.Updated = now
		real := p.APIKey
		if row.id == "pi:anthropic" {
			real = "fixture-losing-key"
			r.Hosts = append(r.Hosts, "private.example")
			r.Updated = now.Add(-time.Hour)
		}
		put[authRecordPart(defaultProfile, row.id)], _ = json.Marshal(r)
		put[authKeysPart(defaultProfile, row.id)], _ = json.Marshal([]keys.Secret{{
			Key: keys.Norm(r.Env), Real: real, Placeholders: []string{"placeholder-" + row.id},
		}})
		if row.id == "claude" {
			put[authRecordPart("work", row.id)] = put[authRecordPart(defaultProfile, row.id)]
			put[authKeysPart("work", row.id)], _ = json.Marshal([]keys.Secret{{
				Key: keys.Norm(r.Env), Real: "fixture-work-key", Placeholders: []string{"work-placeholder"},
			}})
		}
	}
	put[profileParts(defaultProfile)+"active/codex"] = []byte(signInMethod)
	stageLegacyLogin(t, s, put, "claude", []guestproto.File{{
		Path: "~/.claude/.credentials.json",
		Data: []byte(`{"claudeAiOauth":{"accessToken":"fixture-claude-access","refreshToken":"fixture-claude-refresh"}}`),
	}}, "Claude")
	stageLegacyLogin(t, s, put, "agy", []guestproto.File{{
		Path: agyTokenPath,
		Data: []byte(`{"access_token":"fixture-google-access","refresh_token":"fixture-google-refresh"}`),
	}}, "Google")
	stageChatGPTLogins(t, s, put, now)

	// A malformed row aborts before staging any updates. Retrying after the
	// bad row is removed commits the records, aliases and marker together.
	bad := authRecordPart(defaultProfile, "corrupt")
	put[bad] = []byte("{")
	if err := s.store.putLayerParts(put); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateProviderCredentials(); err == nil {
		t.Fatal("malformed credential should fail migration")
	}
	if p, err := s.store.layerPart(providerKeyPart(defaultProfile, "anthropic")); err != nil || p.version != 0 {
		t.Fatalf("failed migration published a provider key: %v", err)
	}
	if err := s.store.deleteLayerPart(bad); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateProviderCredentials(); err != nil {
		t.Fatal(err)
	}

	for _, row := range rows {
		r, err := s.authRecord(defaultProfile, row.id)
		if err != nil || r == nil || r.Provider != row.provider {
			t.Fatalf("%s provider = %+v, %v", row.id, r, err)
		}
		secs, err := s.authSecrets(defaultProfile, row.id)
		if err != nil || len(secs) != 1 || secs[0].Real != "fixture-key-"+row.provider || !reflect.DeepEqual(secs[0].Placeholders, []string{"placeholder-" + row.id}) {
			t.Fatalf("%s lost its key or placeholder: %v", row.id, err)
		}
		part, err := s.store.layerPart(authKeysPart(defaultProfile, row.id))
		if err != nil || row.provider != "" && bytes.Contains(part.content, []byte("fixture-")) {
			t.Fatalf("%s retains a secret in its alias: %v", row.id, err)
		}
	}
	if key, err := s.providerKey("work", "anthropic"); err != nil || key.Value != "fixture-work-key" {
		t.Fatalf("work key was not migrated independently: %v", err)
	}
	login, err := s.authLogins()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(login, func(l keys.Login) bool { return l.Name == "default:auth/pi:anthropic" })
	if i < 0 || !slices.Equal(login[i].Hosts, []string{"api.anthropic.com"}) {
		t.Fatal("winning key lost its provider host or gained the losing key's private host")
	}
	for agent, provider := range map[string]string{"claude": "anthropic", "agy": "google", "codex": "openai", "opencode": "openai"} {
		part, err := s.store.layerPart(providerPart(defaultProfile, provider) + "login/" + agent + "/primary/files")
		if err != nil || part.version == 0 {
			t.Fatalf("%s files not moved: %v", agent, err)
		}
	}
	for _, agent := range []string{"codex", "opencode"} {
		in, err := s.loadSignIn(defaultProfile, agent, primaryAccount)
		if err != nil || in == nil || in.accountID != "fixture-account" {
			t.Fatalf("%s missing shared account: %v", agent, err)
		}
		access := slices.IndexFunc(in.secrets, func(sec keys.Secret) bool { return sec.Key == keys.Norm("access_token") })
		if access < 0 || in.secrets[access].Real != "fixture-open-code-access" || in.secrets[access].Placeholders[0] != "fixture-placeholder-"+agent+"-access" {
			t.Fatalf("%s lost merged account access or its existing placeholder", agent)
		}
	}
	accounts, err := s.store.layerParts(providerPart(defaultProfile, "openai") + "accounts/")
	if err != nil || len(accounts) != 1 {
		t.Fatalf("want one ChatGPT account, got %d: %v", len(accounts), err)
	}
	selection, err := s.store.layerPart(activeAuthPart(defaultProfile, "codex"))
	if err != nil || !bytes.Contains(selection.content, []byte(`"provider":"openai"`)) {
		t.Fatalf("selection was not migrated: %v", err)
	}
	result, err := s.doctor(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(result.(api.DoctorResult).Checks, func(c api.Check) bool {
		return c.Name == "credential migration" && strings.Contains(c.Detail, "dropped key from pi:anthropic")
	}) {
		t.Fatal("doctor omitted the migration conflict")
	}
	before, err := s.store.layerParts("")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.migrateProviderCredentials(); err != nil {
		t.Fatal(err)
	}
	after, err := s.store.layerParts("")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("second migration changed stored records: %v", err)
	}

	if err := s.store.deleteLayerPart("migration/auth-selections"); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateAuthSelections(); err != nil {
		t.Fatal(err)
	}
	// A refresh from Codex rotates the real token for both adapters without
	// giving either adapter the other's placeholders.
	change := keys.Change{Key: keys.Norm("access_token"), Old: "fixture-open-code-access",
		New: "fixture-refreshed-access", Placeholder: "fixture-codex-renewed-placeholder"}
	refresh := &api.KeysRefreshedParams{
		Adapter: sharedLoginName(defaultProfile, "fixture-account") + ":codex", Changes: []keys.Change{change},
		ExpiresAt: now.Add(time.Hour),
	}
	if err := s.storeRefresh(refresh); err != nil {
		t.Fatal(err)
	}
	table, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"codex", "opencode"} {
		i := slices.IndexFunc(table.Logins, func(l keys.Login) bool { return l.Name == profLogin(defaultProfile, agent) })
		if i < 0 {
			t.Fatalf("missing proxy login for %s", agent)
		}
		l := table.Logins[i]
		if l.RefreshGroup != sharedLoginName(defaultProfile, "fixture-account") {
			t.Fatal("proxy refreshes are not grouped by account")
		}
		ownAlias := "fixture-placeholder-" + agent + "-access"
		for _, sec := range l.Secrets {
			if sec.Key != change.Key {
				continue
			}
			if sec.Real != change.New || !slices.Contains(sec.Placeholders, ownAlias) ||
				slices.Contains(sec.Placeholders, change.Placeholder) != (agent == "codex") {
				t.Fatalf("refresh did not preserve %s's own aliases", agent)
			}
		}
	}
	files, err := s.boxFiles([]string{"default:claude", "default:codex", "default:opencode"})
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if bytes.Contains(file.Data, []byte(change.New)) || bytes.Contains(file.Data, []byte("fixture-open-code-access")) {
			t.Fatalf("box received a real value in %s", file.Path)
		}
	}
}

func stageLegacyLogin(t *testing.T, s *Server, put map[string][]byte, agent string, files []guestproto.File, label string) {
	t.Helper()
	secs, err := s.secretsForLogin(defaultProfile, builtinCredentialAdapters[agent], files)
	if err != nil || len(secs) == 0 {
		t.Fatalf("fixture for %s has no secrets: %v", agent, err)
	}
	for i := range secs {
		field := strings.TrimSuffix(secs[i].Key, "token")
		secs[i].Placeholders = []string{"fixture-placeholder-" + agent + "-" + field}
	}
	prefix := legacyLoginPrefix(defaultProfile) + agent + "/primary/"
	put[prefix+"files"], _ = json.Marshal(files)
	put[prefix+"keys"], _ = json.Marshal(secs)
	put[accountMetaPart(defaultProfile, agent, primaryAccount)], _ = json.Marshal(authMeta{Account: label})
}

func stageChatGPTLogins(t *testing.T, s *Server, put map[string][]byte, now time.Time) {
	t.Helper()
	idToken := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte(
		`{"email":"fixture@example.com","https://api.openai.com/auth":{"chatgpt_account_id":"fixture-account"}}`)) + ".fixture"
	tok := &auth.Token{AccessToken: "fixture-codex-access", RefreshToken: "fixture-codex-refresh", IDToken: idToken, ExpiresAt: now.Add(time.Hour)}
	codexFiles, err := codexLoginFiles(tok, builtinCredentialAdapters["codex"].OAuth.ClientID)
	if err != nil {
		t.Fatal(err)
	}
	stageLegacyLogin(t, s, put, "codex", codexFiles, "fixture@example.com")
	tok.AccessToken, tok.RefreshToken = "fixture-open-code-access", "fixture-open-code-refresh"
	openCodeFiles, err := openCodeLoginFiles(tok)
	if err != nil {
		t.Fatal(err)
	}
	stageLegacyLogin(t, s, put, "opencode", openCodeFiles, "fixture@example.com")
}
