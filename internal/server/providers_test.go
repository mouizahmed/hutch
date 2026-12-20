package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
)

func TestListAgentsProviderMetadata(t *testing.T) {
	s := newTestServer(t)
	layer, err := json.Marshal(api.UserLayer{Adapters: map[string]string{
		"custom.toml": "name = \"custom\"\nstart = \"custom {prompt}\"\n",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putLayerPart("config", 0, layer); err != nil {
		t.Fatal(err)
	}
	token, err := s.createToken(api.TokenCreateParams{Name: "agents", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+token.Secret)
	rec := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/agents = %d %s", rec.Code, rec.Body.String())
	}
	type metadata struct {
		Name      string              `json:"name"`
		Providers map[string][]string `json:"providers"`
		Protocols []string            `json:"protocols"`
	}
	var list []metadata
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	// An agent declaring none lists empty protocols, not null.
	want := map[string]metadata{
		"claude": {"claude", map[string][]string{"anthropic": {"key", "sign-in"}}, []string{"anthropic"}},
		"custom": {"custom", nil, []string{}},
	}
	for _, got := range list {
		if w, ok := want[got.Name]; ok && !reflect.DeepEqual(got, w) {
			t.Errorf("GET /v1/agents %s = %+v, want %+v", got.Name, got, w)
		}
	}
}

func TestHTTPProviderEnvAgentsAndProxy(t *testing.T) {
	m := newMoveBoxes(t)
	s := m.s
	ctx := context.Background()
	call := adminAPI(t, s)

	// Add a custom adapter with empty Protocols to verify http providers are excluded even then.
	layer, err := json.Marshal(api.UserLayer{Adapters: map[string]string{
		"anyproto.toml": "name = \"anyproto\"\nstart = \"anyproto {prompt}\"\n",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putLayerPart("config", 0, layer); err != nil {
		t.Fatal(err)
	}

	m.box(t, "work-box", "work:*")
	m.box(t, "default-box", "default:*")
	m.box(t, "claude-only", "work:claude")

	// Validation errors.
	for _, bad := range []api.ProviderAddParams{
		{Name: "insecure", Protocol: "http", BaseURL: "http://api.stripe.com", APIKey: "sk_test_real_secret_1111"},
		{Name: "badenv", Protocol: "http", BaseURL: "https://api.stripe.com", Env: "123BAD", APIKey: "sk_test_real_secret_1111"},
		{Name: "stripe", Protocol: "http", BaseURL: "https://api.stripe.com", Env: "STRIPE_BASE_URL", APIKey: "sk_test_real_secret_1111"},
		{Name: "proxy", Protocol: "http", BaseURL: "https://api.stripe.com", Env: "https_proxy", APIKey: "sk_test_real_secret_1111"},
		{Name: "oai", Protocol: "http", BaseURL: "https://api.stripe.com", Env: "OPENAI_API_KEY", APIKey: "sk_test_real_secret_1111"},
		{Name: "3scale", Protocol: "http", BaseURL: "https://api.3scale.net", APIKey: "sk_test_real_secret_1111"},
		{Name: "gw", Protocol: "openai", BaseURL: "https://openrouter.ai/api/v1", Env: "CUSTOM_KEY", APIKey: "sk_test_real_secret_1111"},
	} {
		b, _ := json.Marshal(bad)
		call("POST", "/v1/providers", string(b), http.StatusBadRequest)
	}

	const stripeSecret = "sk_test_stripe_real_1111"
	const stripeRotated = "sk_test_stripe_new_2222"
	const resendSecret = "re_test_resend_real_3333"

	addProvider(t, s, api.ProviderAddParams{
		Name:     "stripe",
		Profile:  "work",
		Protocol: "http",
		BaseURL:  "https://api.stripe.com",
		APIKey:   stripeSecret,
	})
	addProvider(t, s, api.ProviderAddParams{
		Name:     "linear-rest",
		Profile:  "work",
		Protocol: "http",
		BaseURL:  "https://api.linear.app",
		Header:   "X-Api-Token",
		Env:      "CUSTOM_LINEAR_KEY",
		APIKey:   resendSecret,
	})

	// Running boxes granted work:* get placeholder + BASE_URL without restart; others get neither.
	workEnv := m.env["work-box"]
	if strings.Contains(workEnv, stripeSecret) || strings.Contains(workEnv, resendSecret) {
		t.Fatalf("real key leaked into /etc/hutch/env: %s", workEnv)
	}
	if !strings.Contains(workEnv, "STRIPE_API_KEY=") || !strings.Contains(workEnv, "STRIPE_BASE_URL=https://api.stripe.com") {
		t.Fatalf("work-box missing stripe env: %s", workEnv)
	}
	if !strings.Contains(workEnv, "CUSTOM_LINEAR_KEY=") || !strings.Contains(workEnv, "LINEAR_REST_BASE_URL=https://api.linear.app") {
		t.Fatalf("work-box missing linear-rest env: %s", workEnv)
	}
	for _, box := range []string{"default-box", "claude-only"} {
		if got := m.env[box]; strings.Contains(got, "STRIPE_") || strings.Contains(got, "LINEAR_REST_") || strings.Contains(got, "CUSTOM_LINEAR_KEY") {
			t.Fatalf("%s unexpectedly got http provider env: %s", box, got)
		}
	}

	// GET /v1/providers returns protocol, host, key_env, and empty agents/sign_ins/default_for, never the key.
	body := call("GET", "/v1/providers?profile=work", "", http.StatusOK)
	if bytes.Contains(body, []byte(stripeSecret)) || bytes.Contains(body, []byte(resendSecret)) {
		t.Fatal("GET /v1/providers exposed secret")
	}
	var res api.ProvidersResult
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(res.Providers, func(p api.Provider) bool { return p.Name == "stripe" })
	if i < 0 {
		t.Fatalf("stripe missing from GET /v1/providers: %+v", res.Providers)
	}
	stripe := res.Providers[i]
	if !stripe.Custom || stripe.Protocol != "http" || stripe.KeyEnv != "STRIPE_API_KEY" || !slices.Equal(stripe.Hosts, []string{"api.stripe.com"}) ||
		stripe.BaseURL != "https://api.stripe.com" || len(stripe.Agents) != 0 || len(stripe.SignIns) != 0 || len(stripe.DefaultFor) != 0 {
		t.Fatalf("unexpected stripe provider status: %+v", stripe)
	}

	// Agent exclusion: rejected by --provider, useProvider, usableProviders, and modelLists.
	set, err := s.adapters()
	if err != nil {
		t.Fatal(err)
	}
	for _, agentName := range []string{"claude", "codex", "opencode", "pi", "agy", "anyproto"} {
		a := set[agentName]
		if a == nil {
			t.Fatalf("missing adapter %s", agentName)
		}
		if slices.Contains(s.usableProviders("work", a), "stripe") {
			t.Errorf("usableProviders(%s) included http provider stripe", agentName)
		}
		if err := s.validateThreadProvider(api.ThreadParams{Profile: "work", Agent: agentName, Provider: "stripe"}); err == nil {
			t.Errorf("validateThreadProvider(%s, stripe) succeeded", agentName)
		}
		if _, err := s.useProvider(ctx, "work", agentName, "stripe", ""); err == nil {
			t.Errorf("useProvider(%s, stripe) succeeded", agentName)
		}
	}
	models, err := s.modelLists(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range models.Lists {
		if strings.Contains(l.Name, "stripe") || strings.Contains(l.Name, "linear-rest") {
			t.Fatalf("modelLists included http provider %q", l.Name)
		}
	}

	// Proxy swaps placeholder only on the base URL's host, in Authorization: Bearer (default) or custom header.
	var stripePh, linearPh string
	for _, line := range strings.Split(workEnv, "\n") {
		if v, ok := strings.CutPrefix(line, "STRIPE_API_KEY="); ok {
			stripePh = v
		}
		if v, ok := strings.CutPrefix(line, "CUSTOM_LINEAR_KEY="); ok {
			linearPh = v
		}
	}
	tbl, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	// Verify proxy login host scoping and headers.
	var foundStripe, foundLinear bool
	for _, l := range tbl.Logins {
		switch l.Name {
		case "work:provider/stripe":
			foundStripe = true
			if !slices.Equal(l.Hosts, []string{"api.stripe.com"}) || len(l.Headers) != 0 || l.Secrets[0].Real != stripeSecret || l.Secrets[0].Placeholders[0] != stripePh {
				t.Fatalf("unexpected stripe proxy login: %+v", l)
			}
		case "work:provider/linear-rest":
			foundLinear = true
			if !slices.Equal(l.Hosts, []string{"api.linear.app"}) || !slices.Equal(l.Headers, []string{"X-Api-Token"}) || l.Secrets[0].Real != resendSecret || l.Secrets[0].Placeholders[0] != linearPh {
				t.Fatalf("unexpected linear-rest proxy login: %+v", l)
			}
		}
	}
	if !foundStripe || !foundLinear {
		t.Fatalf("missing proxy logins: stripe=%v linear=%v", foundStripe, foundLinear)
	}
	if !keys.Granted(tbl.Grants["work-box"], "work:provider/stripe") || keys.Granted(tbl.Grants["default-box"], "work:provider/stripe") {
		t.Fatalf("unexpected grant evaluation for stripe: work=%v default=%v", tbl.Grants["work-box"], tbl.Grants["default-box"])
	}

	// Rotating the key updates the proxy login while keeping the box env placeholder working.
	rotBody, _ := json.Marshal(api.ProviderKeyParams{Profile: "work", APIKey: stripeRotated})
	call("PUT", "/v1/providers/stripe/key", string(rotBody), http.StatusOK)
	tbl, err = s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range tbl.Logins {
		if l.Name == "work:provider/stripe" && l.Secrets[0].Real != stripeRotated {
			t.Fatalf("rotation did not update real secret in proxy table")
		}
	}

	// Removing all keys (active + spare) removes STRIPE_API_KEY and STRIPE_BASE_URL from running box env.
	call("DELETE", "/v1/providers/stripe/key?profile=work", "", http.StatusOK)
	call("DELETE", "/v1/providers/stripe/key?profile=work", "", http.StatusOK)
	if got := m.env["work-box"]; strings.Contains(got, "STRIPE_API_KEY=") || strings.Contains(got, "STRIPE_BASE_URL=") {
		t.Fatalf("removing stripe keys left env in work-box: %s", got)
	}

	// Removing the provider removes linear-rest from running box env and GET /v1/providers.
	call("DELETE", "/v1/providers/linear-rest?profile=work", "", http.StatusOK)
	if got := m.env["work-box"]; strings.Contains(got, "CUSTOM_LINEAR_KEY=") || strings.Contains(got, "LINEAR_REST_BASE_URL=") {
		t.Fatalf("removing linear-rest left env in work-box: %s", got)
	}
}
