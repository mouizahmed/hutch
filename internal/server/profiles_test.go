package server

import (
	"encoding/json"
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
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work", GitName: ptr("Work Me"), GitEmail: ptr("me@work.example")}); err != nil {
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
	if name, email := s.profileGitIdentity("work", "Me", "me@home.example"); name != "Work Me" || email != "me@work.example" {
		t.Fatalf("work's git identity = %q %q", name, email)
	}
	if name, email := s.profileGitIdentity("default", "Me", "me@home.example"); name != "Me" || email != "me@home.example" {
		t.Fatalf("default's git identity = %q %q, want the user layer's", name, email)
	}
}

// --copy-from brings API keys, providers and defaults; OAuth logins stay,
// so two profiles never share a refresh token.
func TestProfileCopyFrom(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	for _, p := range []api.AuthSetParams{
		{Name: "claude", APIKey: "sk-ant-api03-real-claude-11111111"},
		{Name: "openrouter", Kind: "provider", Protocol: "openai", BaseURL: "https://openrouter.ai/api/v1", APIKey: "sk-or-v1-real-22222222"},
	} {
		raw, _ := json.Marshal(p)
		if _, err := s.authSet(ctx, raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.storeHostOAuthToken(ctx, &oauthSession{adapter: "gh"}, &auth.Token{AccessToken: "gho_realtoken1234567890abcdef"}); err != nil {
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
	if !slices.Equal(ids, []string{"claude", "provider/openrouter"}) {
		t.Fatalf("ci's records = %v", ids)
	}
	if logins, _ := s.profileLogins("ci"); len(logins) != 0 {
		t.Fatalf("an OAuth login was copied: %v", logins)
	}
	// Each profile's key has its own placeholder.
	src, _ := s.authSecrets("default", "claude")
	dst, _ := s.authSecrets("ci", "claude")
	if len(src) != 1 || len(dst) != 1 || src[0].Real != dst[0].Real || src[0].Placeholders[0] == dst[0].Placeholders[0] {
		t.Fatalf("copied key: %+v / %+v", src, dst)
	}
	// GitHub is the profile's own: ci has no gh login and gets no token.
	if tok := s.githubToken("default"); tok != "gho_realtoken1234567890abcdef" {
		t.Fatalf("default's GitHub token = %q", tok)
	}
	if tok := s.githubToken("ci"); tok != "" {
		t.Fatalf("ci's GitHub token = %q, want none: no falling back to default's", tok)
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
	raw, _ := json.Marshal(api.AuthSetParams{Name: "claude", Profile: "work", APIKey: "sk-ant-api03-real-work-33333333"})
	if _, err := s.authSet(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	before, _ := s.authSecrets("work", "claude")
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"work:*"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addProject("github.com/me/app", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setProjectProfile("github.com/me/app", "work"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setProjectProfile("github.com/me/app", "nope"); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("project profile nope = %v", err)
	}

	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "work", Rename: "default"}); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("rename onto default = %v, want a conflict", err)
	}
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "work", Rename: "job"}); err != nil {
		t.Fatal(err)
	}
	after, _ := s.authSecrets("job", "claude")
	if len(after) != 1 || after[0].Placeholders[0] != before[0].Placeholders[0] {
		t.Fatalf("the key didn't move with its placeholder: %+v", after)
	}
	if rec, _ := s.authRecord("job", "claude"); rec == nil || rec.Profile != "job" {
		t.Fatalf("moved record = %+v", rec)
	}
	if old, _ := s.authRecords("work"); len(old) != 0 {
		t.Fatalf("work still has %v", old)
	}
	if got, _ := s.store.boxCredentials("b1"); !slices.Equal(got, []string{"job:*"}) {
		t.Fatalf("b1's grants = %v, want job:*", got)
	}
	if p, _ := s.store.project("github.com/me/app"); p.Profile != "job" {
		t.Fatalf("project's profile = %q, want job", p.Profile)
	}
	if env, _ := s.authEnvForBox([]string{"job:*"}); len(env) != 1 {
		t.Fatalf("job's env = %v", env)
	}

	// A profile boxes or projects take stays.
	if err := s.removeProfile(ctx, "job"); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("remove job in use = %v", err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"default:*"}); err != nil {
		t.Fatal(err)
	}
	if p, err := s.projectProfile(ctx, api.ProjectParams{Project: "app"}, nil); err != nil || p.(api.Project).Profile != "" {
		t.Fatalf("clear the project's profile by slug = %+v, %v", p, err)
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
// its project's, else the default.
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
	if _, err := s.store.addProject("github.com/me/app", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setProjectProfile("github.com/me/app", "work"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                     string
		creds                    []string
		profile, source, project string
		want                     []string
		ok                       bool
	}{
		{"default", []string{"*"}, "", "", "", []string{"default:*"}, true},
		{"named", []string{"gh", "claude"}, "work", "", "", []string{"work:gh", "work:claude"}, true},
		{"project's", []string{"*"}, "", "", "github.com/me/app", []string{"work:*"}, true},
		{"source's", []string{"*"}, "", "src", "github.com/me/app", []string{"ci:*"}, true},
		{"named beats source's", []string{"ci:*"}, "work", "src", "", []string{"work:*"}, true},
		{"none stays none", []string{}, "work", "", "", []string{}, true},
		{"unset stays unset", nil, "work", "", "", nil, true},
		{"missing profile", []string{"*"}, "nope", "", "", nil, false},
		{"mixed profiles", []string{"work:gh", "ci:claude"}, "", "", "", nil, false},
	} {
		got, err := s.grantsFor(tc.creds, tc.profile, tc.source, tc.project)
		if (err == nil) != tc.ok || !slices.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("%s: grantsFor = %#v, %v; want %#v ok=%v", tc.name, got, err, tc.want, tc.ok)
		}
	}
}

// Logins kept before credential profiles are dropped, not moved; the user
// layer's MCP and gateway secrets and the CA stay.
func TestDropLegacyLogins(t *testing.T) {
	s := newTestServer(t)
	keep := []string{credentialsPrefix + "claude/mcp", credentialsPrefix + "claude/gateway", keysPrefix + "claude/mcp", keysPrefix + "claude/gateway", keysPrefix + "ca", loginFilesPart("default", "codex")}
	drop := []string{credentialsPrefix + "claude", keysPrefix + "claude", keysPrefix + "auth/claude:work", "auth/record/claude:work", "auth/meta/gh"}
	put := map[string][]byte{}
	for _, p := range append(slices.Clone(keep), drop...) {
		put[p] = []byte("[]")
	}
	if err := s.store.putLayerParts(put); err != nil {
		t.Fatal(err)
	}
	if err := s.dropLegacyLogins(); err != nil {
		t.Fatal(err)
	}
	for _, p := range keep {
		if part, _ := s.store.layerPart(p); len(part.content) == 0 {
			t.Errorf("%s was dropped", p)
		}
	}
	for _, p := range drop {
		if part, _ := s.store.layerPart(p); len(part.content) != 0 {
			t.Errorf("%s was kept", p)
		}
	}
}

// Boxes from before profiles take the default profile, so signing in again
// gives them logins; grants already in a profile stay.
func TestQualifyLegacyGrants(t *testing.T) {
	s := newTestServer(t)
	if _, err := s.createProfile(t.Context(), api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		box       string
		had, want []string
	}{
		{"all", []string{"*"}, []string{"default:*"}},
		{"some", []string{"gh", "claude:work"}, []string{"default:gh"}},
		{"gone", []string{"claude:work"}, []string{}},
		{"none", []string{}, []string{}},
		{"new", []string{"work:*"}, []string{"work:*"}},
	} {
		if err := s.store.putBox(api.Box{ID: tc.box, Worker: "w1", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setBoxCredentials(tc.box, tc.had); err != nil {
			t.Fatal(err)
		}
		for range 2 { // every start runs it
			if err := s.qualifyLegacyGrants(); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := s.store.boxCredentials(tc.box); err != nil || got == nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v became %v (%v), want %v", tc.box, tc.had, got, err, tc.want)
		}
	}
}
