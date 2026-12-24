package server

import (
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestProfileCatalog(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	list, err := s.credentialProfiles()
	if err != nil || list.Default != "default" || len(list.Profiles) != 1 || !list.Profiles[0].Default {
		t.Fatalf("a new machine's profiles = %+v, %v; want default alone", list, err)
	}
	for _, bad := range []string{"", "Work", "a b", "-x", "x:y"} {
		if _, err := s.createProfile(ctx, api.ProfileParams{Name: bad}); err == nil {
			t.Errorf("create %q: want an error", bad)
		}
	}
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("create work twice = %v, want a conflict", err)
	}
	if _, err := s.setDefaultProfile("work"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.resolveProfile(""); p != "work" {
		t.Fatalf("default = %q after setting work", p)
	}
	if err := s.removeProfile(ctx, "work"); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("removing the default = %v, want a conflict", err)
	}
	if _, err := s.setDefaultProfile("nope"); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("default nope = %v", err)
	}
}

// --copy-from brings API keys, providers and defaults; OAuth logins stay,
// so two profiles never share a refresh token.
func TestProfileCopyFrom(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	sealKey(t, s, "", "anthropic", "sk-ant-api03-real-claude-11111111")
	addProvider(t, s, api.ProviderAddParams{Name: "gateway", Protocol: "openai", BaseURL: "https://openrouter.ai/api/v1", APIKey: "sk-or-v1-real-22222222"})
	if _, err := s.storeHostOAuthToken(ctx, &oauthSession{adapter: "opencode"}, &auth.Token{AccessToken: "access-made-up", RefreshToken: "refresh-made-up"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "default", DefaultAgent: ptr("codex"), Models: map[string]string{"codex": "gpt-5"}}); err != nil {
		t.Fatal(err)
	}
	prof, err := s.createProfile(ctx, api.ProfileParams{Name: "ci", CopyFrom: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if prof.DefaultAgent != "codex" || prof.Models["codex"] != "gpt-5" {
		t.Fatalf("ci's defaults = %+v", prof)
	}
	recs, err := s.authRecords("ci")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range recs {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"provider/gateway"}) {
		t.Fatalf("ci's records = %v", ids)
	}
	if logins, _ := s.profileLogins("ci"); len(logins) != 0 {
		t.Fatalf("an OAuth login was copied: %v", logins)
	}
	// Each profile's key has its own placeholder.
	src, _ := s.providerKey("default", "anthropic")
	dst, _ := s.providerKey("ci", "anthropic")
	if src.Value == "" || src.Value != dst.Value || len(dst.Placeholders) != 1 || src.Placeholders[0] == dst.Placeholders[0] {
		t.Fatalf("copied key: %d placeholders, same value %v", len(dst.Placeholders), src.Value == dst.Value)
	}
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "x", CopyFrom: "nope"}); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("copy from nope = %v", err)
	}
}

func TestProfileRenameAndRemove(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	sealKey(t, s, "work", "anthropic", "sk-ant-api03-real-work-33333333")
	before, _ := s.providerKey("work", "anthropic")
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"work:*"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("github.com/me/app", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setEnvironmentProfile("github.com/me/app", "work"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setEnvironmentProfile("github.com/me/app", "nope"); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("environment profile nope = %v", err)
	}

	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "work", Rename: "default"}); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("rename onto default = %v, want a conflict", err)
	}
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "work", Rename: "job"}); err != nil {
		t.Fatal(err)
	}
	after, _ := s.providerKey("job", "anthropic")
	if before.Value == "" || len(after.Placeholders) != 1 || after.Placeholders[0] != before.Placeholders[0] {
		t.Fatalf("the key didn't move with its placeholder: %d placeholders", len(after.Placeholders))
	}
	if old, _ := s.authRecords("work"); len(old) != 0 {
		t.Fatalf("work still has %v", old)
	}
	if got, _ := s.store.boxCredentials("b1"); !slices.Equal(got, []string{"job:*"}) {
		t.Fatalf("b1's grants = %v, want job:*", got)
	}
	if p, _ := s.store.environment("github.com/me/app"); p.Profile != "job" {
		t.Fatalf("environment's profile = %q, want job", p.Profile)
	}
	if env := boxEnv(t, s, "job:*"); len(env) != 1 {
		t.Fatalf("job's env = %v", env)
	}

	// A profile boxes or environments take stays.
	if err := s.removeProfile(ctx, "job"); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("remove job in use = %v", err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"default:*"}); err != nil {
		t.Fatal(err)
	}
	if p, err := s.environmentProfile(ctx, api.EnvironmentParams{Environment: "app"}, nil); err != nil || p.(api.Environment).Profile != "" {
		t.Fatalf("clear the environment's profile by slug = %+v, %v", p, err)
	}
	if err := s.removeProfile(ctx, "job"); err != nil {
		t.Fatal(err)
	}
	if parts, _ := s.store.layerParts(profileParts("job")); len(parts) != 0 {
		t.Fatalf("job's parts are left: %d", len(parts))
	}
	if _, err := s.resolveProfile("job"); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("job after rm = %v", err)
	}
}

// A box takes one profile: the one it asks for, else its fork source's, else
// its environment's, else the default.
func TestGrantsFor(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	for _, p := range []string{"work", "ci"} {
		if _, err := s.createProfile(ctx, api.ProfileParams{Name: p}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "src", Worker: "w1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("src", []string{"ci:*"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("github.com/me/app", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setEnvironmentProfile("github.com/me/app", "work"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                         string
		creds                        []string
		profile, source, environment string
		want                         []string
		ok                           bool
	}{
		{"default", []string{"*"}, "", "", "", []string{"default:*"}, true},
		{"named", []string{"gh", "claude"}, "work", "", "", []string{"work:gh", "work:claude"}, true},
		{"environment's", []string{"*"}, "", "", "github.com/me/app", []string{"work:*"}, true},
		{"source's", []string{"*"}, "", "src", "github.com/me/app", []string{"ci:*"}, true},
		{"named beats source's", []string{"ci:*"}, "work", "src", "", []string{"work:*"}, true},
		{"none stays none", []string{}, "work", "", "", []string{}, true},
		{"unset stays unset", nil, "work", "", "", nil, true},
		{"missing profile", []string{"*"}, "nope", "", "", nil, false},
		{"mixed profiles", []string{"work:gh", "ci:claude"}, "", "", "", nil, false},
	} {
		got, err := s.grantsFor(t.Context(), tc.creds, tc.profile, tc.source, tc.environment)
		if (err == nil) != tc.ok || !slices.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("%s: grantsFor = %#v, %v; want %#v ok=%v", tc.name, got, err, tc.want, tc.ok)
		}
	}
}
