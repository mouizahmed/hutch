package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
)

// The OpenCode key spends the pay-as-you-go balance anywhere but Go's path.
func TestOpenCodeGoKeyReachesOnlyGo(t *testing.T) {
	s := newTestServer(t)
	setKeys(t, s, "opencode-go")
	logins, err := s.providerLogins()
	if err != nil || len(logins) != 1 {
		t.Fatalf("logins = %+v, %v", logins, err)
	}
	l := logins[0]
	if !slices.Contains(l.Headers, "X-Goog-Api-Key") {
		t.Errorf("headers = %v, want the one OpenCode's Gemini models send", l.Headers)
	}
	for _, path := range []string{"/inference/go/anthropic/v1/messages", "/inference/go/openai/v1/responses", "/inference/go/openai/v1/chat/completions"} {
		if !l.ForRequest("opencode.ai", "443", path) {
			t.Errorf("no key for %s", path)
		}
	}
	for _, tc := range []struct{ host, port, path string }{
		{"opencode.ai", "443", "/inference/openai/v1/responses"},
		{"opencode.ai", "443", "/inference/anthropic/v1/messages"},
		{"opencode.ai", "443", "/inference/gopher"},
		{"opencode.ai", "443", "/inference/go/../openai/v1/responses"},
		{"opencode.ai", "443", "/inference/go/%2e%2e/openai/v1/responses"},
		{"console.opencode.ai", "443", "/inference/go/openai/v1/responses"},
		{"opencode.ai", "8443", "/inference/go/openai/v1/responses"},
		{"example.com", "443", "/inference/go/openai/v1/responses"},
	} {
		if l.ForRequest(tc.host, tc.port, tc.path) {
			t.Errorf("key sent to %s:%s%s", tc.host, tc.port, tc.path)
		}
	}
}

// What Hutch writes for each agent that can use Go: a placeholder and Go's own
// URLs, never the key.
func TestOpenCodeGoLaunch(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	set := agents.Builtin()
	setKeys(t, s, "opencode-go")
	testBox(t, s, "default:opencode")
	ph := providerPlaceholder(t, s, "opencode-go")

	// OpenCode's own opencode-go provider reads the variable.
	launch, err := s.threadProvider(ctx, "b1", "opencode", "opencode-go", "kimi-k3", set)
	if err != nil || launch.model != "opencode-go/kimi-k3" || len(launch.env)+len(launch.args)+len(launch.files) != 0 {
		t.Fatalf("opencode = %+v, %v", launch, err)
	}
	creds, _ := s.store.boxCredentials("b1")
	lines, _, err := s.providerEnv(creds, set["opencode"])
	if err != nil || !slices.Equal(lines, []string{"OPENCODE_API_KEY=" + ph}) || strings.Contains(ph, "00000000") {
		t.Fatalf("env = %v, %v", lines, err)
	}

	launch, err = s.threadProvider(ctx, "b1", "claude", "opencode-go", "kimi-k3", set)
	if want := []string{"ANTHROPIC_BASE_URL=https://opencode.ai/inference/go/anthropic", "ANTHROPIC_AUTH_TOKEN=" + ph}; err != nil || !slices.Equal(launch.env, want) || launch.model != "kimi-k3" {
		t.Fatalf("claude = %+v, %v", launch, err)
	}

	launch, err = s.threadProvider(ctx, "b1", "codex", "opencode-go", "opencode-go/kimi-k3", set)
	args := strings.Join(launch.args, " ")
	if err != nil || launch.model != "kimi-k3" || !strings.Contains(args, `base_url="https://opencode.ai/inference/go/openai/v1"`) ||
		!strings.Contains(args, `wire_api="responses"`) || !slices.Contains(launch.env, "OPENAI_API_KEY="+ph) {
		t.Fatalf("codex = %+v, %v", launch, err)
	}

	for _, tc := range []struct{ model, api, base string }{
		{"kimi-k3", "openai-completions", "https://opencode.ai/inference/go/openai/v1"},
		{"claude-haiku-5-5", "anthropic-messages", "https://opencode.ai/inference/go/anthropic"},
	} {
		launch, err = s.threadProvider(ctx, "b1", "pi", "", "opencode-go/"+tc.model, set)
		if err != nil || !slices.Equal(launch.args, []string{"--provider", "hutch-opencode-go", "--model", tc.model}) || len(launch.files) != 1 {
			t.Fatalf("pi = %+v, %v", launch, err)
		}
		var got struct {
			Providers map[string]struct{ BaseURL, API, APIKey string }
		}
		if err := json.Unmarshal(launch.files[0].Data, &got); err != nil {
			t.Fatal(err)
		}
		p := got.Providers["hutch-opencode-go"]
		if p.BaseURL != tc.base || p.API != tc.api || p.APIKey != ph {
			t.Fatalf("pi models.json = %s", launch.files[0].Data)
		}
	}
}

// Claude, Codex and pi get Go's models from its own list, asked under /inference/go/.
func TestOpenCodeGoModelList(t *testing.T) {
	s := newTestServer(t)
	setKeys(t, s, "opencode-go")
	lists, sources, err := s.modelListsLocked(defaultProfile, agents.Builtin())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(lists, func(l api.ModelList) bool { return l.Name == "provider/opencode-go" })
	if i < 0 || !slices.Equal(lists[i].Agents, []string{"claude", "codex", "pi"}) || sources[i] == nil ||
		sources[i].protocol != "openai" || sources[i].baseURL != "https://opencode.ai/inference/go/openai/v1" {
		t.Fatalf("lists = %+v", lists)
	}
}

func TestProviderModelsSkipsWhatAgentsCannotRun(t *testing.T) {
	s := newTestServer(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"id":"kimi-k3","type":"chat"},{"id":"jev-1.16","type":"decision"},{"id":"qwen3-embedding-8b","type":"embedding"},{"id":"plain"}]}`))
	}))
	defer upstream.Close()
	s.authHTTPClient = upstream.Client()
	ids, err := s.providerModels(t.Context(), &modelSource{protocol: "openai", baseURL: upstream.URL, key: "k"})
	if err != nil || !slices.Equal(ids, []string{"kimi-k3", "plain"}) {
		t.Fatalf("ids = %v, %v", ids, err)
	}
}
