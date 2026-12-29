package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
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
	setKeys(t, s, "opencode-go")
	var list []agentInfo
	if err := json.Unmarshal(adminAPI(t, s)("GET", "/v1/agents", "", http.StatusOK), &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Authenticated != (a.Name == "opencode") {
			t.Errorf("with only a Go key, %s is authenticated: %v", a.Name, a.Authenticated)
		}
	}
	checkOpenCodeGoLaunch(t, s, providerPlaceholder(t, s, "opencode-go"))
}

func checkOpenCodeGoLaunch(t *testing.T, s *Server, ph string) {
	t.Helper()
	ctx := t.Context()
	set := agents.Builtin()
	testBox(t, s, "default:opencode")

	// OpenCode's own opencode-go provider reads the variable.
	launch, err := s.threadProvider(ctx, "b1", "opencode", "opencode-go", "kimi-k3", "", set)
	if err != nil || launch.model != "opencode-go/kimi-k3" || len(launch.env)+len(launch.args)+len(launch.files) != 0 {
		t.Fatalf("opencode = %+v, %v", launch, err)
	}
	creds, _ := s.store.boxCredentials("b1")
	lines, _, err := s.providerEnv(creds, set["opencode"])
	if err != nil || !slices.Equal(lines, []string{"OPENCODE_API_KEY=" + ph}) || strings.Contains(ph, "00000000") {
		t.Fatalf("env = %v, %v", lines, err)
	}

	launch, err = s.threadProvider(ctx, "b1", "claude", "opencode-go", "kimi-k3", "", set)
	if want := []string{"ANTHROPIC_BASE_URL=https://opencode.ai/inference/go/anthropic", "ANTHROPIC_AUTH_TOKEN=" + ph}; err != nil || !slices.Equal(launch.env, want) || launch.model != "kimi-k3" {
		t.Fatalf("claude = %+v, %v", launch, err)
	}

	launch, err = s.threadProvider(ctx, "b1", "codex", "opencode-go", "opencode-go/kimi-k3", "", set)
	args := strings.Join(launch.args, " ")
	if err != nil || launch.model != "kimi-k3" || !strings.Contains(args, `base_url="https://opencode.ai/inference/go/openai/v1"`) ||
		!strings.Contains(args, `wire_api="responses"`) || !slices.Contains(launch.env, "OPENAI_API_KEY="+ph) {
		t.Fatalf("codex = %+v, %v", launch, err)
	}

	for _, tc := range []struct{ model, api, base string }{
		{"kimi-k3", "openai-completions", "https://opencode.ai/inference/go/openai/v1"},
		{"claude-haiku-5-5", "anthropic-messages", "https://opencode.ai/inference/go/anthropic"},
	} {
		launch, err = s.threadProvider(ctx, "b1", "pi", "", "opencode-go/"+tc.model, "", set)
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

func TestOpenCodeGoDevice(t *testing.T) {
	for _, outcome := range []string{"done", "denied", "expired", "unsafe URL"} {
		t.Run(outcome, func(t *testing.T) {
			s := newTestServer(t)
			var polls atomic.Int32
			var refreshes atomic.Int32
			var secondAccount atomic.Bool
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var fields map[string]any
				if r.Method == http.MethodPost {
					if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&fields) != nil || fields["client_id"] != "opencode-cli" {
						t.Error("invalid OpenCode JSON request")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
				}
				switch r.URL.Path {
				case "/console/auth/device/code":
					if fields["supports_org_scope"] != true {
						t.Error("missing organization scope")
					}
					verify := "device?user_code=USER"
					if outcome == "unsafe URL" {
						verify = "javascript:alert(1)"
					}
					fmt.Fprintf(w, `{"device_code":"device-secret","user_code":"USER","verification_uri_complete":%q,"expires_in":60,"interval":1}`, verify)
				case "/console/auth/device/token":
					switch fields["grant_type"] {
					case "urn:ietf:params:oauth:grant-type:device_code":
						if fields["device_code"] != "device-secret" {
							t.Error("missing device code")
						}
						switch outcome {
						case "denied":
							w.WriteHeader(http.StatusBadRequest)
							fmt.Fprint(w, `{"error":"access_denied","error_description":"device-secret"}`)
						case "expired":
							w.WriteHeader(http.StatusBadRequest)
							fmt.Fprint(w, `{"error":"expired_token"}`)
						default:
							if polls.Add(1) == 1 {
								w.WriteHeader(http.StatusBadRequest)
								fmt.Fprint(w, `{"error":"authorization_pending"}`)
								return
							}
							if secondAccount.Load() {
								fmt.Fprint(w, `{"access_token":"second-access","refresh_token":"second-refresh","expires_in":2592000}`)
								return
							}
							fmt.Fprint(w, `{"access_token":"first-access","refresh_token":"first-refresh","expires_in":60}`)
						}
					case "refresh_token":
						if refreshes.Add(1) == 1 {
							if fields["refresh_token"] != "first-refresh" {
								t.Error("incorrect initial refresh token")
							}
							fmt.Fprint(w, `{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":2592000}`)
							return
						}
						if fields["refresh_token"] != "rotated-refresh" {
							t.Error("refresh rotation was lost")
						}
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `{"error":"invalid_grant","error_description":"rotated-refresh"}`)
					default:
						t.Error("unexpected grant type")
						w.WriteHeader(http.StatusBadRequest)
					}
				case "/console/api/user":
					want, email := "Bearer first-access", "ada@example.com"
					if secondAccount.Load() {
						want, email = "Bearer second-access", "grace@example.com"
					}
					if r.Method != http.MethodGet || r.Header.Get("Authorization") != want {
						t.Error("invalid account lookup")
					}
					fmt.Fprintf(w, `{"email":%q}`, email)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()
			target, _ := url.Parse(upstream.URL)
			s.authHTTPClient = &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				r = r.Clone(r.Context())
				r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
				return upstream.Client().Transport.RoundTrip(r)
			})}
			call := adminAPI(t, s)
			const startPath = "/v1/providers/opencode-go/oauth"
			if outcome == "unsafe URL" {
				call("POST", startPath, "{}", http.StatusBadGateway)
				return
			}
			signIn := func() oauthStatus {
				var start api.AuthOAuthStartResult
				if err := json.Unmarshal(call("POST", startPath, "{}", http.StatusOK), &start); err != nil ||
					start.UserCode != "USER" || start.VerificationURIComplete != "https://opencode.ai/console/device?user_code=USER" {
					t.Fatalf("unexpected device instructions: %+v, %v", start, err)
				}
				return waitOpenCodeGoDevice(t, call, start.SessionID)
			}
			status := signIn()
			if outcome != "done" {
				if status.State != "error" || !strings.Contains(status.Error, outcome) || strings.Contains(status.Error, "device-secret") {
					t.Fatalf("unexpected %s status: %+v", outcome, status)
				}
				return
			}
			if status.State != "done" || status.Entry == nil || status.Entry.Account != "ada@example.com" || polls.Load() != 2 {
				t.Fatalf("unexpected completed sign-in: %+v (polls %d)", status, polls.Load())
			}
			var providers api.ProvidersResult
			if err := json.Unmarshal(call("GET", "/v1/providers", "", http.StatusOK), &providers); err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(providers.Providers, func(p api.Provider) bool { return p.Name == "opencode-go" })
			if i < 0 {
				t.Fatal("provider missing")
			}
			provider := providers.Providers[i]
			if provider.KeySet || len(provider.SignIns) != 1 || len(provider.SignIns[0].Agents) != 4 ||
				!provider.SignIns[0].Active || !slices.ContainsFunc(provider.Agents, func(a api.ProviderAgent) bool {
				return a.Name == "opencode" && slices.Contains(a.Credentials, "sign-in")
			}) {
				t.Fatalf("unexpected console provider status: %+v", provider)
			}
			readLogin := func() *storedLogin {
				t.Helper()
				in, err := s.loadSignIn(defaultProfile, "opencode-go", primaryAccount)
				if err != nil || in == nil {
					t.Fatalf("missing stored sign-in: %v", err)
				}
				return in
			}
			in := readLogin()
			access := func(in *storedLogin) string {
				return in.secrets[slices.IndexFunc(in.secrets, func(x keys.Secret) bool { return x.Key == "accesstoken" })].Placeholders[0]
			}
			ph := access(in)
			if strings.Contains(ph, "first-access") || len(in.files) != 0 {
				t.Fatal("provider tokens were stored as box files or emitted as real values")
			}
			checkOpenCodeGoLaunch(t, s, ph)

			s.checkProactiveRefreshes(t.Context())
			after := readLogin()
			if refreshes.Load() != 1 || time.Until(after.meta.ExpiresAt) < 29*24*time.Hour ||
				!slices.ContainsFunc(after.secrets, func(x keys.Secret) bool { return x.Key == "refreshtoken" && x.Real == "rotated-refresh" }) {
				t.Fatal("proactive refresh failed to store the rotated refresh token and expiry")
			}
			if access(after) != ph {
				t.Fatal("refresh changed the box placeholder")
			}
			s.checkProactiveRefreshes(t.Context())
			if refreshes.Load() != 1 {
				t.Fatal("refreshed again before the new token was near expiry")
			}

			_, err := s.keyProxy.ProactiveRefresh(t.Context(), "default:opencode-go", "opencode-cli", "", s.authHTTPClient.Transport)
			if err == nil || strings.Contains(err.Error(), "rotated-refresh") {
				t.Fatalf("refused refresh: %v", err)
			}
			entries, err := s.collectAuthStatus(defaultProfile)
			if err != nil || !slices.ContainsFunc(entries, func(e api.AuthEntry) bool { return e.Adapter == "opencode-go" && e.Health == "revoked" }) {
				t.Fatal("refused refresh did not mark the account revoked")
			}
			secondAccount.Store(true)
			if status := signIn(); status.Entry == nil || status.Entry.Account != "grace@example.com" || status.Entry.Active {
				t.Fatalf("unexpected second sign-in: %+v", status)
			}
			call("PUT", "/v1/providers/opencode-go/sign-ins/active", `{"account":"grace@example.com"}`, http.StatusOK)
			if in := readLogin(); in.label != "grace@example.com" || !slices.ContainsFunc(in.secrets, func(x keys.Secret) bool {
				return x.Key == "accesstoken" && slices.Contains(x.Placeholders, ph)
			}) {
				t.Fatal("switching accounts did not carry the original placeholder")
			}
			for _, c := range s.doctorUser("claude") {
				if c.Name == "login opencode-go" && c.Status != "ok" {
					t.Errorf("doctor on a working sign-in: %+v", c)
				}
			}
			call("PUT", "/v1/providers/opencode-go/key", `{"api_key":"opencode-go-test-key"}`, http.StatusOK)
			call("PUT", "/v1/agents/codex/provider", `{"provider":"opencode-go","credential":"key"}`, http.StatusOK)
			codex, err := s.resolveNamedProvider(defaultProfile, agents.Builtin()["codex"], "opencode-go", "kimi-k3", false)
			if err != nil || codex.ph != providerPlaceholder(t, s, "opencode-go") {
				t.Fatal("Codex did not select the API key")
			}
			call("PUT", "/v1/agents/codex/provider", `{"provider":"opencode-go","credential":"sign-in"}`, http.StatusOK)
			codex, err = s.resolveNamedProvider(defaultProfile, agents.Builtin()["codex"], "opencode-go", "kimi-k3", false)
			if err != nil || codex.ph != access(readLogin()) {
				t.Fatal("Codex did not select the account")
			}
		})
	}
}

func waitOpenCodeGoDevice(t *testing.T, call func(string, string, string, int) []byte, id string) oauthStatus {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		data := call("GET", "/v1/auth/oauth/"+id, "", http.StatusOK)
		if strings.Contains(string(data), "device-secret") || strings.Contains(string(data), "-access") || strings.Contains(string(data), "-refresh") {
			t.Fatal("OAuth status exposed a secret")
		}
		var status oauthStatus
		if err := json.Unmarshal(data, &status); err != nil {
			t.Fatal(err)
		}
		if status.State != "pending" {
			return status
		}
	}
	t.Fatal("device poller did not finish")
	return oauthStatus{}
}
