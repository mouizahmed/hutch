package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// profileEnvironment is an environment whose only template version was built in work.
func profileEnvironment(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	for _, p := range []string{"work", "ci"} {
		if _, err := s.createProfile(t.Context(), api.ProfileParams{Name: p}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("github.com/me/app", "app"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "app-v1", Worker: "w1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("app-v1", boxMeta{environment: "github.com/me/app", kind: api.BoxVersion}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("app-v1", []string{"work:*"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{Environment: "github.com/me/app", Version: 1, Box: "app-v1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return s
}

// An environment's boxes take its profile, not the one its template was built in.
func TestEnvironmentBoxIgnoresTemplateProfile(t *testing.T) {
	s := profileEnvironment(t)
	admin := &api.APIToken{Scopes: []string{"admin"}}
	grants := func(req createBoxHTTPRequest) []string {
		t.Helper()
		logins, _, err := s.requestLogins(admin, req.Credentials, req.forkSource(s))
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.grantsFor(t.Context(), logins, req.Profile, "", req.Environment)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	req := createBoxHTTPRequest{Environment: "github.com/me/app"}
	if got := grants(req); !slices.Equal(got, []string{"default:*"}) {
		t.Fatalf("following the default = %v", got)
	}
	if _, err := s.setEnvironmentProfile("github.com/me/app", "ci"); err != nil {
		t.Fatal(err)
	}
	if got := grants(req); !slices.Equal(got, []string{"ci:*"}) {
		t.Fatalf("environment on ci = %v", got)
	}
	req.Profile = "work"
	if got := grants(req); !slices.Equal(got, []string{"work:*"}) {
		t.Fatalf("work asked for = %v", got)
	}
}

// A template version built in a profile doesn't keep it from being deleted,
// and still makes boxes afterwards.
func TestRemoveProfileOfTemplateVersion(t *testing.T) {
	s := profileEnvironment(t)
	ctx := t.Context()
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"work:*"}); err != nil {
		t.Fatal(err)
	}
	err := s.removeProfile(ctx, "work")
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "box b1") || strings.Contains(err.Error(), "app-v1") {
		t.Fatalf("with a box on it = %v", err)
	}
	if err := s.store.deleteBox("b1", "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.removeProfile(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	if got := s.boxProfile("app-v1"); got != "" {
		t.Fatalf("version's profile = %q after it was deleted", got)
	}
	for _, source := range []string{"", "app-v1"} {
		got, err := s.grantsFor(t.Context(), []string{"*"}, "", source, "github.com/me/app")
		if err != nil || !slices.Equal(got, []string{"default:*"}) {
			t.Fatalf("box from %q = %v, %v", source, got, err)
		}
	}
}

// Doctor checks the logins of every profile, and only the default one needs any.
func TestDoctorChecksEveryProfile(t *testing.T) {
	s := profileEnvironment(t)
	if err := s.storeProviderKey(t.Context(), "work", "anthropic", "sk-ant-made-up", []string{"api.anthropic.com"}); err != nil {
		t.Fatal(err)
	}
	find := func(name string) *api.Check {
		for _, c := range s.doctorUser("claude") {
			if c.Name == name {
				return &c
			}
		}
		return nil
	}
	if c := find("login claude in work"); c == nil || c.Status != "ok" {
		t.Fatalf("work's login = %+v", c)
	}
	if c := find("login claude in ci"); c != nil {
		t.Fatalf("ci without logins = %+v", c)
	}
	broken, _ := json.Marshal(providerKey{Value: "sk-ant-made-up", Hosts: []string{"api.anthropic.com"}})
	if _, _, err := s.store.putLayerPart(providerKeyPart("work", "anthropic"), -1, broken); err != nil {
		t.Fatal(err)
	}
	if c := find("login claude in work"); c == nil || c.Status != "fail" || !strings.HasSuffix(c.Fix, "--profile work") {
		t.Fatalf("work's broken login = %+v", c)
	}
}

func TestLoginSources(t *testing.T) {
	set := newTestServer(t).adapters()
	whole, shared := loginSources(set)
	if !slices.Contains(whole, "~/.codex/auth.json") || slices.Contains(whole, "~/.config/gh/hosts.yml") {
		t.Errorf("want Codex's login removed whole, and GitHub's left to its account: %v", whole)
	}
	// Claude Code keeps its settings in the same file as the account.
	if slices.Contains(whole, "~/.claude.json") || !slices.ContainsFunc(shared, func(s agents.Source) bool { return s.File == "~/.claude.json" }) {
		t.Errorf("~/.claude.json: whole %v, shared %v", whole, shared)
	}

	got, changed := withoutKeys([]byte(`{"oauthAccount":{"a":1},"userID":"u","environments":{"/workspace":{"n":12345678901234567890}}}`), []string{"oauthAccount", "userID"})
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(got, &doc); err != nil || !changed || len(doc) != 1 || !strings.Contains(string(got), "12345678901234567890") {
		t.Errorf("withoutKeys = %s, %v, %v", got, changed, err)
	}
	for _, data := range []string{``, `{"environments":{}}`, `not json`} {
		if _, changed := withoutKeys([]byte(data), []string{"userID"}); changed {
			t.Errorf("%q changed", data)
		}
	}
	if keys.GrantProfile([]string{"work:*"}) != "work" {
		t.Error("a version's grants should still name the profile it was built in")
	}
}

// What a token refresh or a sign-in brings back isn't lost when its profile is
// renamed meanwhile, nor left behind when it's deleted.
func TestProfileChangedDuringLogin(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	sess := &oauthSession{adapter: "opencode", profile: "work", flow: agents.OAuthDevice}
	if _, err := s.storeHostOAuthToken(ctx, sess, &auth.Token{AccessToken: "access-one-made-up", RefreshToken: "refresh-one-made-up", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	real := func(prof, key string) string {
		t.Helper()
		secs, err := s.loginSecrets(prof, "opencode")
		if err != nil {
			t.Fatal(err)
		}
		for _, sec := range secs {
			if sec.Key == keys.Norm(key) {
				return sec.Real
			}
		}
		return ""
	}
	if got := real("work", "refresh"); got != "refresh-one-made-up" {
		t.Fatalf("stored refresh token = %q", got)
	}
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "work", Rename: "job"}); err != nil {
		t.Fatal(err)
	}

	// A refresh that began before the rename ends with the old name.
	if err := s.keysRefreshed(ctx, api.KeysRefreshedParams{Adapter: "work:opencode", Changes: []keys.Change{{Key: keys.Norm("refresh"), Old: "refresh-one-made-up", New: "refresh-two-made-up"}}}); err != nil {
		t.Fatal(err)
	}
	if got := real("job", "refresh"); got != "refresh-two-made-up" {
		t.Fatalf("refresh token after the rename = %q", got)
	}
	// So does a sign-in.
	entry, err := s.storeHostOAuthToken(ctx, sess, &auth.Token{AccessToken: "access-three-made-up", RefreshToken: "refresh-three-made-up", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil || entry.Profile != "job" || real("job", "refresh") != "refresh-three-made-up" {
		t.Fatalf("sign-in after the rename = %+v, %v", entry, err)
	}
	s.loginRevoked("work:opencode")
	if !s.revoked["job:opencode"] || s.revoked["work:opencode"] {
		t.Fatalf("revoked = %v", s.revoked)
	}

	// A new profile with the old name is its own.
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	if got := s.currentProfile("work"); got != "work" {
		t.Fatalf("new work is %q", got)
	}

	// Nothing is stored in, or granted from, a deleted profile.
	if err := s.removeProfile(ctx, "job"); err != nil {
		t.Fatal(err)
	}
	sess.profile = "job"
	if _, err := s.storeHostOAuthToken(ctx, sess, &auth.Token{AccessToken: "a-made-up", RefreshToken: "r-made-up"}); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("sign-in to a deleted profile = %v", err)
	}
	if err := s.storeProviderKey(ctx, "job", "anthropic", "sk-ant-made-up", nil); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("key for a deleted profile = %v", err)
	}
	if parts, _ := s.store.layerParts(profileParts("job")); len(parts) != 0 {
		t.Fatalf("deleted profile still has %v", parts)
	}
	if err := s.grantBox(t.Context(), "b1", []string{"job:*"}); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("box in a deleted profile = %v", err)
	}
}

// A refresh's expiry is kept with the login it now belongs to after a profile
// rename, and nothing is stored for a profile deleted during the refresh.
func TestProfileChangedDuringRefresh(t *testing.T) {
	t.Run("renamed", func(t *testing.T) {
		s := newTestServer(t)
		ctx := t.Context()
		if _, err := s.createProfile(ctx, api.ProfileParams{Name: "alpha"}); err != nil {
			t.Fatal(err)
		}
		sess := &oauthSession{adapter: "opencode", profile: "alpha", flow: agents.OAuthDevice}
		if _, err := s.storeHostOAuthToken(ctx, sess, &auth.Token{
			AccessToken: "access-alpha-made-up", RefreshToken: "refresh-alpha-made-up", ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "alpha", Rename: "moved"}); err != nil {
			t.Fatal(err)
		}
		renamedExp := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
		if err := s.keysRefreshed(ctx, api.KeysRefreshedParams{Adapter: "alpha:opencode", Changes: []keys.Change{
			{Key: keys.Norm("refresh"), Old: "refresh-alpha-made-up", New: "refresh-alpha-new-made-up"},
		}, ExpiresAt: renamedExp}); err != nil {
			t.Fatal(err)
		}
		secs, err := s.loginSecrets("moved", "opencode")
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, sec := range secs {
			if sec.Key == keys.Norm("refresh") {
				got = sec.Real
			}
		}
		if got != "refresh-alpha-new-made-up" {
			t.Fatalf("refresh token under renamed profile = %q", got)
		}
		meta, err := s.authMeta("moved", "opencode")
		if err != nil || !meta.ExpiresAt.Equal(renamedExp) || meta.Flow != agents.OAuthDevice {
			t.Fatalf("renamed profile meta = %+v, err=%v; want expiry %v", meta, err, renamedExp)
		}
		if parts, _ := s.store.layerParts(profileParts("alpha")); len(parts) != 0 {
			t.Fatalf("old profile name still has %v", parts)
		}
	})

	t.Run("deleted", func(t *testing.T) {
		s := newTestServer(t)
		ctx := t.Context()
		if _, err := s.createProfile(ctx, api.ProfileParams{Name: "beta"}); err != nil {
			t.Fatal(err)
		}
		sess := &oauthSession{adapter: "opencode", profile: "beta", flow: agents.OAuthDevice}
		if _, err := s.storeHostOAuthToken(ctx, sess, &auth.Token{
			AccessToken: "access-beta-made-up", RefreshToken: "refresh-beta-made-up", ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.removeProfile(ctx, "beta"); err != nil {
			t.Fatal(err)
		}
		if err := s.keysRefreshed(ctx, api.KeysRefreshedParams{Adapter: "beta:opencode", Changes: []keys.Change{
			{Key: keys.Norm("refresh"), Old: "refresh-beta-made-up", New: "refresh-beta-new-made-up"},
		}, ExpiresAt: time.Now().Add(2 * time.Hour)}); err != nil {
			t.Fatalf("refresh for deleted profile = %v", err)
		}
		if parts, _ := s.store.layerParts(profileParts("beta")); len(parts) != 0 {
			t.Fatalf("deleted profile has %v", parts)
		}
	})
}

// A rename back and forth ends at the current name.
func TestRenameProfileBack(t *testing.T) {
	s := profileEnvironment(t)
	for _, to := range [][2]string{{"work", "job"}, {"job", "work"}, {"work", "office"}} {
		if _, err := s.updateProfile(t.Context(), api.ProfileParams{Name: to[0], Rename: to[1]}); err != nil {
			t.Fatal(err)
		}
	}
	for _, old := range []string{"work", "job", "office"} {
		if got := s.currentProfile(old); got != "office" {
			t.Errorf("%s is now %q, want office", old, got)
		}
	}
	if got, _ := s.store.boxCredentials("app-v1"); !slices.Equal(got, []string{"office:*"}) {
		t.Errorf("version's grants = %v", got)
	}
}
