package config

import (
	"fmt"
	"slices"
	"testing"
)

// An environment gets what it asks for only up to the user's value or a grant,
// for every pair of values of every setting it can request. The order here is
// the meaning, strictest first: a schema that lists them otherwise fails.
func TestRequestedValuesAreRanked(t *testing.T) {
	ranks := map[string][]string{
		"autonomy":       {"ask", "full"},
		"network.egress": {"deny", "allowlist", "open"},
	}
	for _, k := range Keys {
		if k.Request && k.Kind == Enum && len(k.segs) < 3 && !slices.Contains(k.segs, "grants") && ranks[k.Path] == nil {
			t.Errorf("%s can be requested: rank its values here", k.Path)
		}
	}
	for key, order := range ranks {
		for u, user := range order {
			for r, asked := range order {
				for g, grant := range append([]string{""}, order...) {
					usr := fmt.Sprintf("%s = %q\n", key, user)
					if grant != "" {
						usr += fmt.Sprintf("[grants.\"github.com/me/app\"]\n%s = %q\n", key, grant)
					}
					c := New(mustParse(t, User, usr), mustParse(t, Environment, fmt.Sprintf("%s = %q\n", key, asked)))
					c.EnvironmentID = "github.com/me/app"
					s, err := c.Get(key)
					if err != nil {
						t.Fatal(err)
					}
					limit := max(u, g-1)
					want, withheld := asked, ""
					if r > limit {
						want, withheld = order[limit], asked
					}
					got := ""
					if s.Withheld != nil {
						got = fmt.Sprint(s.Withheld)
					}
					if s.Value != want || got != withheld {
						t.Errorf("%s: yours %s, asked %s, granted %q: got %v withheld %q, want %s withheld %q", key, user, asked, grant, s.Value, got, want, withheld)
					}
				}
			}
		}
	}
}

// An environment can't add domains to the user's allowlist without a grant;
// narrowing it needs none.
func TestRequestedDomains(t *testing.T) {
	const mine = "network.egress = \"allowlist\"\nnetwork.domains = [\"npmjs.org\", \"go.dev\"]\n"
	const asks = "network.domains = [\"registry.npmjs.org\", \"attacker.example\", \"*.go.dev\", \"evilgo.dev\"]\n"
	granted := "[grants.\"github.com/me/app\"]\nnetwork.domains = [\"attacker.example\"]\n"
	for _, tc := range []struct {
		name, user, environment, egress string
		domains, withheld               []string
	}{
		{"narrows an allowlist", mine, asks, "allowlist",
			[]string{"registry.npmjs.org", "*.go.dev"}, []string{"attacker.example", "evilgo.dev"}},
		{"with a grant", mine + granted, asks, "allowlist",
			[]string{"registry.npmjs.org", "attacker.example", "*.go.dev"}, []string{"evilgo.dev"}},
		{"asks for none", mine, "", "allowlist", []string{"npmjs.org", "go.dev"}, nil},
		{"asks for the mode only", mine, "network.egress = \"allowlist\"\n", "allowlist", []string{"npmjs.org", "go.dev"}, nil},
		{"an open network is narrowed freely", "", "network.egress = \"allowlist\"\nnetwork.domains = [\"a.example\"]\n", "allowlist",
			[]string{"a.example"}, nil},
		{"past a deny", "network.egress = \"deny\"\n", "network.egress = \"allowlist\"\nnetwork.domains = [\"a.example\"]\n", "deny",
			[]string{}, []string{"a.example"}},
		{"a list left over under deny isn't the user's allowlist", "network.egress = \"deny\"\nnetwork.domains = [\"a.example\"]\n[grants.\"github.com/me/app\"]\nnetwork.egress = \"allowlist\"\n",
			"network.egress = \"allowlist\"\nnetwork.domains = [\"a.example\"]\n", "allowlist", []string{}, []string{"a.example"}},
		{"stricter than an allowlist", mine, "network.egress = \"deny\"\n" + asks, "deny",
			[]string{"registry.npmjs.org", "*.go.dev"}, nil},
	} {
		c := New(mustParse(t, User, tc.user), mustParse(t, Environment, tc.environment))
		c.EnvironmentID = "github.com/me/app"
		s, err := c.Get("network.domains")
		if err != nil {
			t.Fatal(err)
		}
		var withheld []string
		if w, _ := s.Withheld.([]any); w != nil {
			for _, v := range w {
				withheld = append(withheld, fmt.Sprint(v))
			}
		}
		if got := c.String("network.egress"); got != tc.egress || !slices.Equal(c.List("network.domains"), tc.domains) || !slices.Equal(withheld, tc.withheld) {
			t.Errorf("%s: %s %v withheld %v, want %s %v withheld %v", tc.name, got, c.List("network.domains"), withheld, tc.egress, tc.domains, tc.withheld)
		}
	}
}
