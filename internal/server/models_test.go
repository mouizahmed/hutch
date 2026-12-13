package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
)

func TestModelLists(t *testing.T) {
	const providerKey = "sk-or-v1-realproviderkey1234567890"
	const claudeKey = "sk-ant-api03-realclaudekey1234567890"
	var calls atomic.Int32
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/v1/models": // OpenRouter-style, OpenAI protocol
			if r.Header.Get("Authorization") != "Bearer "+providerKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "x-ai/grok-5"}, {"id": "openai/gpt-6.1-sol"}}})
		case "/v1/models": // Anthropic, which turns the key down
			if r.Header.Get("X-Api-Key") != claudeKey || r.Header.Get("Anthropic-Version") == "" {
				t.Errorf("anthropic request headers = %v", r.Header)
			}
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"invalid x-api-key ` + claudeKey + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer prov.Close()

	s := newTestServer(t)
	s.authHTTPClient = prov.Client()
	ctx := t.Context()
	for _, p := range []api.AuthSetParams{
		{Name: "claude", APIKey: claudeKey, BaseURL: prov.URL},
		{Name: "openrouter", Kind: "provider", Protocol: "openai", BaseURL: prov.URL + "/api/v1", APIKey: providerKey},
	} {
		raw, _ := json.Marshal(p)
		if _, err := s.authSet(ctx, raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	// agy's own list, as a default template build leaves it.
	if _, _, err := s.store.putLayerPart(agentModelsPrefix+"agy", -1, []byte(`["gemini-4-neon-high","gemini-4-argon-low"]`)); err != nil {
		t.Fatal(err)
	}

	res, err := s.modelLists(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(res)
	if strings.Contains(string(out), "realproviderkey") || strings.Contains(string(out), "realclaudekey") {
		t.Fatalf("a real key reached the caller: %s", out)
	}
	byName := map[string]api.ModelList{}
	for _, l := range res.Lists {
		byName[l.Name] = l
	}
	ids := func(l api.ModelList) []string {
		var out []string
		for _, m := range l.Models {
			out = append(out, m.ID)
		}
		return out
	}

	or := byName["provider/openrouter"]
	if or.Source != "provider" || or.Note != "" || !slices.Equal(ids(or), []string{"x-ai/grok-5", "openai/gpt-6.1-sol"}) {
		t.Fatalf("openrouter = %+v", or)
	}
	if !slices.Equal(or.Agents, []string{"codex", "opencode", "pi"}) || !slices.Equal(or.Models[0].Agents, or.Agents) {
		t.Fatalf("openrouter agents = %v, model agents = %v", or.Agents, or.Models[0].Agents)
	}

	cl := byName["claude"]
	if cl.Kind != "api_key" || cl.Protocol != "anthropic" || cl.Source != "adapter" || !strings.Contains(cl.Note, "401") {
		t.Fatalf("claude = %+v", cl)
	}
	if !slices.Equal(ids(cl), []string{"fable", "opus", "sonnet", "haiku"}) {
		t.Fatalf("claude fallback models = %v", ids(cl))
	}

	agy := byName["agy"]
	if agy.Kind != "agent" || agy.Source != "agent" || ids(agy)[0] != "gemini-4-neon-high" || !slices.Contains(ids(agy), "gemini-4-carbon-medium") {
		t.Fatalf("agy = %+v", agy)
	}
	if cx := byName["codex"]; cx.Source != "adapter" || cx.Note == "" || len(cx.Models) == 0 {
		t.Fatalf("codex, with no list yet = %+v", cx)
	}

	// The provider's answers are reused, failures included.
	n := calls.Load()
	if _, err := s.modelLists(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != n {
		t.Fatalf("a second list asked the providers again: %d calls, then %d", n, calls.Load())
	}
}

func TestModelListsClaudeLoginLive(t *testing.T) {
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "sk-ant-api03-realclaudekey1234567890" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Query().Get("after_id") {
		case "":
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-opus-5-5"}}, "has_more": true, "last_id": "claude-opus-5-5"})
		default:
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-sonnet-5-5"}}})
		}
	}))
	defer prov.Close()
	s := newTestServer(t)
	s.authHTTPClient = prov.Client()
	raw, _ := json.Marshal(api.AuthSetParams{Name: "claude", APIKey: "sk-ant-api03-realclaudekey1234567890", BaseURL: prov.URL})
	if _, err := s.authSet(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	res, err := s.modelLists(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range res.Lists {
		if l.Name != "claude" {
			continue
		}
		var ids []string
		for _, m := range l.Models {
			ids = append(ids, m.ID)
		}
		// The provider's list, then the aliases Claude Code defines.
		if l.Source != "provider" || !slices.Equal(ids, []string{"claude-opus-5-5", "claude-sonnet-5-5", "fable", "opus", "sonnet", "haiku"}) {
			t.Fatalf("claude = %+v", l)
		}
		return
	}
	t.Fatal("no claude list")
}

func TestParseModelIDs(t *testing.T) {
	got := parseModelIDs("gemini-4-neon-high\n\nFetching available models...\n  anthropic/claude-opus-5-5 \ngemini-4-neon-high\n")
	if !slices.Equal(got, []string{"gemini-4-neon-high", "anthropic/claude-opus-5-5"}) {
		t.Fatalf("parseModelIDs = %v", got)
	}
}

func TestModelListsClaudeSignIn(t *testing.T) {
	const token = "sk-ant-oat01-realaccess1234567890"
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-opus-5-5"}}})
	}))
	defer prov.Close()
	s := newTestServer(t)
	// The sign-in's requests go to Anthropic; here, to prov.
	s.authHTTPClient = &http.Client{Transport: &http.Transport{
		TLSClientConfig: prov.Client().Transport.(*http.Transport).TLSClientConfig,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, prov.Listener.Addr().String())
		},
	}}
	s.authHTTPClient.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true
	if _, _, err := s.store.putLayerPart(credentialsPrefix+"claude", -1, []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err := s.putLoginSecrets("claude", []keys.Secret{{Key: keys.Norm("accessToken"), Real: token, Placeholders: []string{"sk-ant-oat01-hutch"}}}); err != nil {
		t.Fatal(err)
	}
	res, err := s.modelLists(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range res.Lists {
		if l.Name == "claude" {
			if l.Kind != "oauth" || l.Source != "provider" || l.Models[0].ID != "claude-opus-5-5" {
				t.Fatalf("claude = %+v", l)
			}
			return
		}
	}
	t.Fatal("no claude list")
}
