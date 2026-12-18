package agents

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestProviderCredentialKind(t *testing.T) {
	_, err := Parse("custom.toml", []byte(`
name = "custom"
start = "custom {prompt}"
providers = { openai = ["api_key"] }
`))
	if err == nil || !strings.Contains(err.Error(), `unsupported credential kind "api_key"`) {
		t.Fatalf("Parse = %v, want unsupported credential kind", err)
	}
}

func TestUnknownProvider(t *testing.T) {
	_, err := Parse("custom.toml", []byte(`
name = "custom"
start = "custom {prompt}"
providers = { unknown = ["key"] }
`))
	if err == nil || !strings.Contains(err.Error(), `unknown built-in provider "unknown"`) {
		t.Fatalf("Parse = %v, want unknown built-in provider", err)
	}
}

// autonomy = "ask" must start an agent without its permission-skipping flags.
func TestArgvAutonomy(t *testing.T) {
	s := Builtin()
	full, _ := s.Argv("codex", "", "fix the bug", "full", "")
	ask, _ := s.Argv("codex", "", "fix the bug", "ask", "")
	if !slices.Equal(full, []string{"codex", "--dangerously-bypass-approvals-and-sandbox", "fix the bug"}) {
		t.Errorf("full: %q", full)
	}
	if !slices.Equal(ask, []string{"codex", "fix the bug"}) {
		t.Errorf("ask: %q", ask)
	}
	resume, _ := s.ResumeArgv("claude", "ask", "abc")
	if !slices.Equal(resume, []string{"claude", "--resume", "abc"}) {
		t.Errorf("resume: %q", resume)
	}
	if _, err := s.Argv("gh", "", "", "full", ""); err == nil {
		t.Error("gh is a login, not an agent")
	}
}

func TestArgvModelNoRace(t *testing.T) {
	s := Builtin()
	orig := slices.Clone(s["claude"].Autonomy["full"])
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			model := "opus"
			if i%2 == 1 {
				model = "sonnet"
			}
			argv, err := s.Argv("claude", "", "hi", "full", model)
			if err != nil {
				t.Errorf("Argv: %v", err)
				return
			}
			if !slices.Contains(argv, model) {
				t.Errorf("missing model %q in %q", model, argv)
			}
		}(i)
	}
	wg.Wait()
	if !slices.Equal(s["claude"].Autonomy["full"], orig) {
		t.Fatalf("built-in Autonomy slice mutated: got %q, want %q", s["claude"].Autonomy["full"], orig)
	}
}

func TestSourceRejectsNonArray(t *testing.T) {
	for _, tc := range []struct {
		name, toml, want string
	}{
		{
			name: "secrets string",
			toml: "name = \"x\"\nstart = \"x\"\nhosts = [\"example.com\"]\ncredentials = [{ file = \"~/.x/auth.json\", secrets = \"token\" }]\n",
			want: "secrets must be a list of strings",
		},
		{
			name: "keys string",
			toml: "name = \"x\"\nstart = \"x\"\nconfig = [{ file = \"~/.x/cfg.json\", keys = \"theme\" }]\n",
			want: "keys must be a list of strings",
		},
		{
			name: "gateway string",
			toml: "name = \"x\"\nstart = \"x\"\nconfig = [{ file = \"~/.x/cfg.json\", gateway = \"url\" }]\n",
			want: "gateway must be a list of strings",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("test.toml", []byte(tc.toml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestHeadlessArgvAndFormat(t *testing.T) {
	s := Builtin()

	if got := s.HeadlessFormat("agy"); got != "agy-json" {
		t.Errorf("agy HeadlessFormat = %q, want agy-json", got)
	}
	if got := s.HeadlessFormat("claude"); got != "claude-stream-json" {
		t.Errorf("claude HeadlessFormat = %q, want claude-stream-json", got)
	}
	if got := s.HeadlessFormat("codex"); got != "codex-jsonl" {
		t.Errorf("codex HeadlessFormat = %q, want codex-jsonl", got)
	}
	if got := s.HeadlessFormat("opencode"); got != "opencode-json" {
		t.Errorf("opencode HeadlessFormat = %q, want opencode-json", got)
	}
	if got := s.HeadlessFormat("unknown"); got != "" {
		t.Errorf("unknown HeadlessFormat = %q, want empty", got)
	}

	cases := []struct {
		name      string
		agent     string
		prompt    string
		autonomy  Autonomy
		model     string
		sessionID string
		want      []string
	}{
		{
			name:     "claude new full model",
			agent:    "claude",
			prompt:   "fix the bug",
			autonomy: "full",
			model:    "opus",
			want: []string{
				"claude", "-p", "--output-format", "stream-json", "--verbose",
				"--dangerously-skip-permissions", "--model", "opus", "fix the bug",
			},
		},
		{
			name:      "claude resume ask",
			agent:     "claude",
			prompt:    "continue",
			autonomy:  "ask",
			sessionID: "sess-123",
			want: []string{
				"claude", "-p", "--resume", "sess-123", "--output-format", "stream-json", "--verbose",
				"continue",
			},
		},
		{
			name:     "codex new full model",
			agent:    "codex",
			prompt:   "run tests",
			autonomy: "full",
			model:    "gpt-6.1-sol",
			want: []string{
				"codex", "exec", "--json",
				"--dangerously-bypass-approvals-and-sandbox", "--model", "gpt-6.1-sol", "run tests",
			},
		},
		{
			name:      "codex resume ask",
			agent:     "codex",
			prompt:    "follow up",
			autonomy:  "ask",
			sessionID: "thr-456",
			want: []string{
				"codex", "exec", "resume", "thr-456", "--json", "follow up",
			},
		},
		{
			name:     "opencode new model",
			agent:    "opencode",
			prompt:   "summarize",
			autonomy: "full",
			model:    "openai/gpt-5",
			want: []string{
				"opencode", "run", "--format", "json", "--model", "openai/gpt-5", "summarize",
			},
		},
		{
			name:      "opencode resume",
			agent:     "opencode",
			prompt:    "next step",
			autonomy:  "ask",
			sessionID: "ses-789",
			want: []string{
				"opencode", "run", "--session", "ses-789", "--format", "json", "next step",
			},
		},
		{
			name:      "pi resume model",
			agent:     "pi",
			prompt:    "next step",
			autonomy:  "full",
			model:     "anthropic/claude-sonnet-5-5",
			sessionID: "01a26029",
			want: []string{
				"pi", "--mode", "json", "--session", "01a26029", "--model", "anthropic/claude-sonnet-5-5", "next step",
			},
		},
		{
			name:     "agy new full model",
			agent:    "agy",
			prompt:   "summarize",
			autonomy: "full",
			model:    "gemini-4-neon-high",
			want: []string{
				"agy", "--output-format", "json",
				"--dangerously-skip-permissions", "--model", "gemini-4-neon-high", "--print=summarize",
			},
		},
		{
			name:      "agy resume ask",
			agent:     "agy",
			prompt:    "next step",
			autonomy:  "ask",
			sessionID: "conv-123",
			want: []string{
				"agy", "--conversation", "conv-123", "--output-format", "json", "--print=next step",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.HeadlessArgv(tc.agent, tc.prompt, tc.autonomy, tc.model, tc.sessionID)
			if err != nil {
				t.Fatalf("HeadlessArgv error: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestHeadlessArgvErrors(t *testing.T) {
	s, err := Load(map[string]string{
		"noheadless.toml": "name = \"noheadless\"\nstart = \"nh {prompt}\"\n",
		"noresume.toml":   "name = \"noresume\"\nstart = \"nr {prompt}\"\nheadless = \"nr -p {prompt}\"\n",
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if _, err := s.HeadlessArgv("unknown", "hi", "full", "", ""); err == nil {
		t.Error("expected error for unknown agent")
	}
	if _, err := s.HeadlessArgv("gh", "hi", "full", "", ""); err == nil {
		t.Error("expected error for login-only adapter")
	}
	if _, err := s.HeadlessArgv("noheadless", "hi", "full", "", ""); err == nil || !strings.Contains(err.Error(), "no headless command") {
		t.Errorf("got %v, want error about missing headless command", err)
	}
	if _, err := s.HeadlessArgv("noresume", "hi", "full", "", "sess-1"); err == nil || !strings.Contains(err.Error(), "no headless_resume command") {
		t.Errorf("got %v, want error about missing headless_resume command", err)
	}
	if _, err := s.HeadlessArgv("noresume", "hi", "full", "some-model", ""); err == nil || !strings.Contains(err.Error(), "no model setting") {
		t.Errorf("got %v, want error about missing model setting", err)
	}
}

// OpenCode takes a bare argument as its project directory, so a prompt goes in
// --prompt, which is left out without one.
func TestOpenCodeStartPrompt(t *testing.T) {
	s := Builtin()
	got, err := s.Argv("opencode", "", "say hi", AutonomyFull, "openai/gpt-5")
	if err != nil {
		t.Fatal(err)
	}
	// OpenCode 2's TUI takes no --model: the model goes in its config's
	// environment, read by a private server rather than the box's background one.
	if want := []string{"env", `OPENCODE_CONFIG_CONTENT={"model":"openai/gpt-5"}`, "opencode", "--standalone", "--prompt=say hi"}; !slices.Equal(got, want) {
		t.Errorf("StartArgv = %q, want %q", got, want)
	}
	got, _ = s.Argv("opencode", "", "", AutonomyFull, "")
	if want := []string{"opencode"}; !slices.Equal(got, want) {
		t.Errorf("StartArgv without a prompt = %q, want %q", got, want)
	}
	got, _ = s.HeadlessArgv("opencode", "say hi", AutonomyFull, "openai/gpt-5", "")
	if want := []string{"opencode", "run", "--format", "json", "--model", "openai/gpt-5", "say hi"}; !slices.Equal(got, want) {
		t.Errorf("HeadlessArgv = %q, want %q", got, want)
	}
}

func TestAgyStartPrompt(t *testing.T) {
	s := Builtin()
	got, err := s.Argv("agy", "", "say hi", AutonomyFull, "gemini-4-neon-high")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"agy", "--dangerously-skip-permissions", "--model", "gemini-4-neon-high", "--prompt-interactive=say hi"}; !slices.Equal(got, want) {
		t.Errorf("StartArgv = %q, want %q", got, want)
	}
	got, _ = s.Argv("agy", "", "", AutonomyAsk, "")
	if want := []string{"agy"}; !slices.Equal(got, want) {
		t.Errorf("StartArgv without a prompt = %q, want %q", got, want)
	}
}

func TestSeedForGuest(t *testing.T) {
	for _, c := range []struct {
		seed  Seed
		guest int
		want  bool
	}{
		{Seed{}, 0, true},
		{Seed{MinGuest: 5}, 4, false},
		{Seed{MinGuest: 5}, 5, true},
		{Seed{BelowGuest: 5}, 4, true},
		{Seed{BelowGuest: 5}, 5, false},
		{Seed{BelowGuest: 5}, 0, true}, // a guest that can't say
	} {
		if got := c.seed.For(c.guest); got != c.want {
			t.Errorf("%+v.For(%d) = %v, want %v", c.seed, c.guest, got, c.want)
		}
	}
}

func TestMultiProviderAPIKeys(t *testing.T) {
	b := Builtin()
	wantSlots := []string{"anthropic", "gemini", "mistral", "openai", "openrouter", "xai"}
	for _, name := range []string{"opencode", "pi"} {
		a := b[name]
		if a == nil {
			t.Fatalf("missing builtin %s", name)
		}
		if got := a.SortedAPIKeySlots(); !slices.Equal(got, wantSlots) {
			t.Errorf("%s slots = %v, want %v", name, got, wantSlots)
		}
		hosts := a.EffectiveHosts()
		for _, h := range []string{"api.anthropic.com", "api.openai.com", "openrouter.ai", "generativelanguage.googleapis.com", "api.x.ai", "api.mistral.ai"} {
			if !slices.Contains(hosts, h) {
				t.Errorf("%s EffectiveHosts() = %v, missing %s", name, hosts, h)
			}
		}
	}

	for _, bad := range []struct {
		name string
		toml string
	}{
		{"default slot", "name = \"x\"\n[api_keys.default]\nenv = \"FOO_KEY\"\nhosts = [\"api.example.com\"]\n"},
		{"bad env", "name = \"x\"\n[api_keys.openai]\nenv = \"1BAD\"\nhosts = [\"api.openai.com\"]\n"},
		{"no hosts", "name = \"x\"\n[api_keys.openai]\nenv = \"OPENAI_API_KEY\"\nhosts = []\n"},
	} {
		if _, err := Parse(bad.name, []byte(bad.toml)); err == nil {
			t.Errorf("Parse(%s) succeeded, want error", bad.name)
		}
	}
}

func TestModelsFrom(t *testing.T) {
	if m := Builtin()["claude"].ModelsFrom; m == nil || m.Prefix != "anthropic/" || len(m.Agents) == 0 {
		t.Fatalf("claude models_from = %+v", m)
	}
	for _, bad := range []struct{ name, toml string }{
		{"no prefix", `name = "x"` + "\n" + `start = "x"` + "\n" + `model = "-m {model}"` + "\n" + `models_from = { agents = ["pi"] }`},
		{"no agents", `name = "x"` + "\n" + `start = "x"` + "\n" + `model = "-m {model}"` + "\n" + `models_from = { prefix = "a/" }`},
		{"no model", `name = "x"` + "\n" + `start = "x"` + "\n" + `models_from = { agents = ["pi"], prefix = "a/" }`},
		{"with list_models", `name = "x"` + "\n" + `start = "x"` + "\n" + `model = "-m {model}"` + "\n" + `list_models = "x models"` + "\n" + `models_from = { agents = ["pi"], prefix = "a/" }`},
	} {
		if _, err := Parse(bad.name, []byte(bad.toml)); err == nil {
			t.Errorf("Parse(%s) succeeded, want error", bad.name)
		}
	}
}
