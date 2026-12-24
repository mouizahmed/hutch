package config

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, l Layer, text string) *Doc {
	t.Helper()
	d, err := Parse(l, l.String(), []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParseRejects(t *testing.T) {
	for _, tc := range []struct {
		layer      Layer
		text, want string
	}{
		{User, "idle_timout = \"5m\"", "unknown key idle_timout"},
		{Environment, "machine = \"me@host\"", "can't be set in the environment config"},
		{Environment, "idle_timeout = \"10s\"", "below the minimum 1m"},
		{Machine, "machine.overcommit = nan", "want a finite number"},
		{Environment, "idle.cpu_threshold = \"NaN%\"", "invalid percentage"},
		{Environment, "size = { cpu = \"4\" }", "size.cpu: want a whole number"},
		{User, "version = 2", "version 2 is not supported"},
		{User, "schedules.nightly.cron = \"0 25 * * *\"", "schedules.nightly.cron: hour: 25 is outside 0-23"},
		{Environment, "schedules.nightly.cron = \"@daily\"", "can't be set in the environment config"},
		{Machine, "api.tailscale_allow = [\"tag:\"]", "isn't a Tailscale tag"},
		{Machine, "api.tailscale_allow = [\"tag:9ops\"]", "isn't a Tailscale tag"},
		{Machine, "api.tailscale_allow = [\"tag:ops_x\"]", "isn't a Tailscale tag"},
		{Machine, "api.tailscale_allow = [\"\"]", "isn't a Tailscale login"},
		{Machine, "api.tailscale_allow = [\"me @example.com\"]", "isn't a Tailscale login"},
		{User, "api.tailscale_allow = [\"me@example.com\"]", "can't be set in the user config"},
	} {
		_, err := Parse(tc.layer, "f", []byte(tc.text))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.text, err, tc.want)
		}
	}
}

func TestTailscaleAllowAccepts(t *testing.T) {
	d := mustParse(t, Machine, "api.tailscale_allow = [\"Me@Example.com\", \"tag:ops-1\", \"alice@github\"]")
	if got := New(d).List("api.tailscale_allow"); len(got) != 3 {
		t.Fatalf("api.tailscale_allow = %v", got)
	}
}

// allowlist is enforced and loads cleanly from both user and environment layers.
func TestAllowlistSupported(t *testing.T) {
	c := New(mustParse(t, User, `network.egress = "allowlist"`))
	if err := c.Unsupported(); err != nil {
		t.Errorf("allowlist from user layer unexpectedly refused: %v", err)
	}
	if c.String("network.egress") != "allowlist" {
		t.Errorf("network.egress = %q, want allowlist", c.String("network.egress"))
	}
	if c.Duration("idle_timeout") == 0 {
		t.Error("other settings unreadable")
	}
	c = New(mustParse(t, User, "network.egress = \"allowlist\"\n[grants.\"github.com/me/app\"]\nnetwork.egress = \"allowlist\""),
		mustParse(t, Environment, "network.egress = \"allowlist\"\nnetwork.domains = [\"proxy.golang.org\"]"))
	c.EnvironmentID = "github.com/me/app"
	if err := c.Unsupported(); err != nil {
		t.Errorf("allowlist requested by environment unexpectedly refused: %v", err)
	}
	if got := c.List("network.domains"); len(got) != 1 || got[0] != "proxy.golang.org" {
		t.Errorf("network.domains = %v, want [proxy.golang.org]", got)
	}
}

func TestPrecedence(t *testing.T) {
	c := New(mustParse(t, User, `autonomy = "ask"`), mustParse(t, Environment, "default_agent = \"codex\"\nidle_timeout = \"30m\"\n[size]\ncpu = 8"))
	if s, _ := c.Get("default_agent"); s.Value != "codex" || s.Layer != Environment {
		t.Errorf("default_agent = %v from %s", s.Value, s.Layer)
	}
	c.SetFlag("default_agent", "claude")
	if c.String("default_agent") != "claude" || c.Int("size.cpu") != 8 || c.Size("size.memory") != 8<<30 {
		t.Error("flag, environment, or default not applied")
	}
}

// A cloned repo must not get more than the user allows or has granted.
func TestRequestsLimitedByGrants(t *testing.T) {
	environment := mustParse(t, Environment, `autonomy = "full"
credentials = ["claude", "gh"]
network.allow = ["10.0.5.20:5432", "10.0.0.1:22"]`)
	usr := mustParse(t, User, `autonomy = "ask"
credentials = ["claude"]
[grants."github.com/me/app"]
network.allow = ["10.0.5.20:5432"]`)
	c := New(usr, environment)
	c.EnvironmentID = "github.com/me/app"

	checks := map[string][2]string{
		"autonomy":      {"ask", "full"},
		"credentials":   {"[claude]", "[gh]"},
		"network.allow": {"[10.0.5.20:5432]", "[10.0.0.1:22]"},
	}
	for key, want := range checks {
		s, _ := c.Get(key)
		if s.String() != want[0] || Display(s.Withheld) != want[1] {
			t.Errorf("%s = %s withheld %s, want %s withheld %s", key, s, Display(s.Withheld), want[0], want[1])
		}
	}

	// Another environment gets nothing from this environment's grants.
	c.EnvironmentID = "github.com/evil/app"
	if s, _ := c.Get("network.allow"); s.String() != "[]" {
		t.Errorf("grant leaked to another environment: %s", s)
	}
	c.EnvironmentID = "github.com/me/app"

	text, err := c.Grant(usr.Text, c.Withheld())
	if err != nil {
		t.Fatal(err)
	}
	c = New(mustParse(t, User, string(text)), environment)
	c.EnvironmentID = "github.com/me/app"
	if w := c.Withheld(); len(w) != 0 {
		t.Errorf("still withheld after granting: %v\n%s", w, text)
	}
	if s, _ := c.Get("autonomy"); s.Value != "full" {
		t.Errorf("autonomy = %v after grant", s.Value)
	}
}

func TestEditKeepsComments(t *testing.T) {
	text := []byte(`# my settings
version = 1
default_agent = "codex" # I prefer codex

[grants."github.com/me/app"]
# reviewed 2026-10
credentials = [
  "claude",
]
`)
	out, err := Set(text, []string{"machine"}, "me@box")
	if err != nil {
		t.Fatal(err)
	}
	out, err = Set(out, []string{"grants", "github.com/me/app", "credentials"}, []any{"claude", "gh"})
	if err != nil {
		t.Fatal(err)
	}
	out, err = Set(out, []string{"grants", "github.com/other/x", "autonomy"}, "full")
	if err != nil {
		t.Fatal(err)
	}
	want := `# my settings
version = 1
default_agent = "codex" # I prefer codex
machine = "me@box"

[grants."github.com/me/app"]
# reviewed 2026-10
credentials = ["claude", "gh"]

[grants."github.com/other/x"]
autonomy = "full"
`
	if string(out) != want {
		t.Fatalf("got:\n%s", out)
	}
	out, err = Remove(out, []string{"grants", "github.com/me/app"})
	if err != nil {
		t.Fatal(err)
	}
	mustParse(t, User, string(out))
	if strings.Contains(string(out), "me/app") || !strings.Contains(string(out), "other/x") {
		t.Fatalf("after remove:\n%s", out)
	}
}

// The setup prompt has agents write size as an inline table with a reason.
func TestEditInlineTable(t *testing.T) {
	text := []byte("version = 1\nsize = { cpu = 4, memory = \"8G\" }   # Next.js + Postgres\n")
	if c := Comment(text, []string{"size", "memory"}); c != "Next.js + Postgres" {
		t.Errorf("comment %q", c)
	}
	out, err := Set(text, []string{"size", "memory"}, "16G")
	if err != nil {
		t.Fatal(err)
	}
	if want := "version = 1\nsize = { cpu = 4, memory = \"16G\" }   # Next.js + Postgres\n"; string(out) != want {
		t.Fatalf("got %q", out)
	}
}

func TestNormalizeRemote(t *testing.T) {
	for _, url := range []string{"git@github.com:me/app.git", "https://github.com/me/app", "ssh://git@GitHub.com/me/app.git/"} {
		if got := NormalizeRemote(url); got != "github.com/me/app" {
			t.Errorf("%s -> %s", url, got)
		}
	}
}

// A list given as a TOML array is that list, not one item holding it.
func TestListFromString(t *testing.T) {
	k := Lookup([]string{"keys", "identity_hosts"})
	for _, in := range []string{`["a.example", "b.example"]`, "a.example, b.example"} {
		raw, err := k.FromString(in)
		if err != nil {
			t.Fatal(err)
		}
		v, err := k.Parse(raw)
		if got, ok := v.([]string); err != nil || !ok || len(got) != 2 || got[0] != "a.example" || got[1] != "b.example" {
			t.Errorf("%s: %#v %v", in, v, err)
		}
	}
	if _, err := k.FromString(`["a.example"`); err == nil {
		t.Error("an unclosed array was accepted")
	}
}

func TestEditMCPHostsCreatesTable(t *testing.T) {
	text := []byte("version = 1\ndefault_agent = \"claude\"\n")
	out, err := Set(text, []string{"mcp_hosts", "linear"}, []any{"api.linear.app"})
	if err != nil {
		t.Fatal(err)
	}
	want := "version = 1\ndefault_agent = \"claude\"\n\n[mcp_hosts]\nlinear = [\"api.linear.app\"]\n"
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	doc := mustParse(t, User, string(out))
	c := New(doc)
	got := c.List("mcp_hosts.linear")
	if len(got) != 1 || got[0] != "api.linear.app" {
		t.Fatalf("parsed mcp_hosts.linear = %v", got)
	}
}

func TestRemovedTUISettingsAreIgnored(t *testing.T) {
	mustParse(t, User, "version = 1\n\n[tui]\nlist_width = 44\n")
}

// Each agent's default model and your default agent are a credential
// profile's now; the old settings are ignored, not refused.
func TestRemovedAgentDefaultsAreIgnored(t *testing.T) {
	c := New(mustParse(t, User, "version = 1\ndefault_agent = \"codex\"\n\n[models]\ncodex = \"gpt-6.1-sol\"\n"))
	if got := c.String("default_agent"); got != "" {
		t.Fatalf("default_agent = %q, want unset", got)
	}
	c = New(mustParse(t, Environment, "version = 1\ndefault_agent = \"codex\"\n"))
	if got := c.String("default_agent"); got != "codex" {
		t.Fatalf("environment default_agent = %q", got)
	}
}

func TestEditLiteralStrings(t *testing.T) {
	text := []byte("version = 1\ndefault_agent = 'a[b'\n\n[tui]\nlist_width = 44\n")
	out, err := Set(text, []string{"tui", "list_width"}, int64(50))
	if err != nil {
		t.Fatal(err)
	}
	want := "version = 1\ndefault_agent = 'a[b'\n\n[tui]\nlist_width = 50\n"
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}

	inlineText := []byte("version = 1\nsize = { cpu = 4, memory = '8G # keep' } # real comment\n")
	if c := Comment(inlineText, []string{"size", "memory"}); c != "real comment" {
		t.Fatalf("comment = %q, want %q", c, "real comment")
	}
	if n := brackets(`'a[b' # [ignored]`); n != 0 {
		t.Fatalf("brackets = %d, want 0", n)
	}
	if idx := keyEnd(`'a=b' = 1`); idx != 6 {
		t.Fatalf("keyEnd = %d, want 6", idx)
	}
}

func TestParseSizeAndDurationLimits(t *testing.T) {
	for _, s := range []string{"NaNG", "InfG", "-InfG", "-1G", "1e30T", "99999999T"} {
		if v, err := ParseSize(s); err == nil {
			t.Errorf("ParseSize(%q) = %d, want error", s, v)
		}
	}
	for _, s := range []string{"999999999999999999999s", "1000000d", "9999999999999h", "100000d100000d"} {
		if v, err := ParseDuration(s); err == nil {
			t.Errorf("ParseDuration(%q) = %v, want error", s, v)
		}
	}
	if got := Lookup([]string{"size.cpu"}); got != nil {
		t.Errorf("Lookup single dotted segment returned %v, want nil", got)
	}
}

// Named keys a three-segment wildcard by its middle segment.
func TestNamedSchedules(t *testing.T) {
	c := New(mustParse(t, User, `
[schedules.nightly]
cron = "0 2 * * *"
environment = "github.com/me/repo"

[schedules.hourly]
cron = "@hourly"
`))
	got := c.Named("schedules.*.cron")
	if len(got) != 2 || got["nightly"].Value != "0 2 * * *" || got["hourly"].Value != "@hourly" {
		t.Fatalf("Named = %v", got)
	}
	if p := c.Named("schedules.*.environment"); len(p) != 1 || p["nightly"].Value != "github.com/me/repo" {
		t.Fatalf("Named environment = %v", p)
	}
	if v := c.String("schedules.hourly.prompt"); v != "" {
		t.Fatalf("unset prompt = %q", v)
	}
}

// Which profile an environment's boxes take is yours to say, not its repository's.
func TestCredentialsCannotNameAProfile(t *testing.T) {
	for _, tc := range []struct {
		user, environment string
		ok                bool
	}{
		{``, ``, true},
		{``, `credentials = ["gh", "claude"]`, true},
		{``, `credentials = ["work:gh"]`, false},
		{`credentials = ["gh"]`, `credentials = ["work:*"]`, false}, // withheld, and not offered
		{``, `credentials = ["github/octocat:gh"]`, false},          // nor a GitHub account
		{`credentials = ["work:*"]`, ``, false},
	} {
		u, err := Parse(User, "user config", []byte(tc.user))
		if err != nil {
			t.Fatal(err)
		}
		p, err := Parse(Environment, "hutch.toml", []byte(tc.environment))
		if err != nil {
			t.Fatal(err)
		}
		if err := New(u, p).Unsupported(); (err == nil) != tc.ok {
			t.Errorf("user %q, environment %q: %v, want ok=%v", tc.user, tc.environment, err, tc.ok)
		}
	}
}
