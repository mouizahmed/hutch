package server

import (
	"slices"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
)

// The server holds an environment's network request to the user's settings and
// grants as the CLI does, for its builds and an isolated environment's boxes.
func TestServerHoldsNetworkRequestsToGrants(t *testing.T) {
	s := newTestServer(t)
	e, err := s.store.addTestEnvironment("github.com/acme/app", "app")
	if err != nil {
		t.Fatal(err)
	}
	const asks = "network.egress = \"allowlist\"\nnetwork.domains = [\"go.dev\", \"evil.example\"]\n"
	if _, err := s.store.editRecipe(e.ID, "test", func(files map[string][]byte) error {
		files["hutch.toml"] = []byte(asks)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	version := int64(0)
	for _, tc := range []struct {
		user    string
		mode    keys.EgressMode
		domains []string
	}{
		{"network.egress = \"deny\"\n", keys.EgressDeny, nil},
		{"network.egress = \"allowlist\"\nnetwork.domains = [\"go.dev\"]\n", keys.EgressAllowlist, []string{"go.dev"}},
		{"network.egress = \"allowlist\"\nnetwork.domains = [\"go.dev\"]\n[grants.\"github.com/acme/app\"]\nnetwork.domains = [\"evil.example\"]\n",
			keys.EgressAllowlist, []string{"go.dev", "evil.example"}},
	} {
		if _, _, err := s.store.putConfig("user", version, "version = 1\n"+tc.user); err != nil {
			t.Fatal(err)
		}
		version++
		r, err := s.store.recipe(e.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		p, err := s.templateParamsWith(e, environmentTemplateHTTPRequest{}, r)
		if err != nil {
			t.Fatal(err)
		}
		want, _, err := s.newNetwork(t.Context(), api.Environment{ID: e.ID, Repos: e.Repos, Isolated: true}, "", nil)
		mode, domains := want.Mode, want.Domains
		if err != nil {
			t.Fatal(err)
		}
		for what, got := range map[string]struct {
			mode    keys.EgressMode
			domains []string
		}{"build": {p.Egress, p.Domains}, "isolated": {mode, domains}} {
			if got.mode != tc.mode || tc.mode == keys.EgressAllowlist && !slices.Equal(got.domains, tc.domains) {
				t.Errorf("%s with %q: %s %v, want %s %v", what, tc.user, got.mode, got.domains, tc.mode, tc.domains)
			}
		}
	}
}
