package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

func ptr[T any](v T) *T { return &v }

// Each credential profile has its own default agent and models; a box takes
// its profile's.
func TestDefaultModel(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "default", Models: map[string]string{"codex": "gpt-6.1-sol"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work", DefaultAgent: ptr("codex"), Models: map[string]string{"codex": "gpt-5"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "wb", Worker: "w1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("wb", []string{"work:*"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, box, agent, provider, model, want string }{
		{"default profile's default", "", "codex", "", "", "gpt-6.1-sol"},
		{"a work box takes work's", "wb", "codex", "", "", "gpt-5"},
		{"explicit model wins", "wb", "codex", "", "gpt-4", "gpt-4"},
		{"a custom provider keeps the agent's own default", "", "codex", "openrouter", "", ""},
		{"no default configured", "", "claude", "", "", ""},
		{"an adapter that can't choose a model ignores it", "", "gh", "", "", ""},
		{"unknown agent", "", "nobody", "", "", ""},
	} {
		if got := s.defaultModel(tc.box, tc.agent, tc.provider, tc.model); got != tc.want {
			t.Errorf("%s: defaultModel(%q, %q, %q, %q) = %q, want %q", tc.name, tc.box, tc.agent, tc.provider, tc.model, got, tc.want)
		}
	}
	if a := s.defaultAgent(""); a != "claude" {
		t.Errorf("default profile's default agent = %q, want claude", a)
	}
	if a := s.defaultAgent("wb"); a != "codex" {
		t.Errorf("work box's default agent = %q, want codex", a)
	}
}

func TestProfileDefaultsValidation(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	for name, p := range map[string]api.ProfileParams{
		"not an agent":        {Name: "default", DefaultAgent: ptr("gh")},
		"unknown agent":       {Name: "default", DefaultAgent: ptr("nobody")},
		"model for gh":        {Name: "default", Models: map[string]string{"gh": "x"}},
		"model with a space":  {Name: "default", Models: map[string]string{"codex": "gpt 5"}},
		"email without an @":  {Name: "default", GitEmail: ptr("me")},
		"two-line git name":   {Name: "default", GitName: ptr("a\nb")},
		"missing profile":     {Name: "nope", DefaultAgent: ptr("codex")},
		"rename to a bad one": {Name: "default", Rename: "Bad Name"},
	} {
		if _, err := s.updateProfile(ctx, p); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	// "" removes a model; nil leaves a field as it is.
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "default", DefaultAgent: ptr("codex"), Models: map[string]string{"codex": "gpt-5", "claude": "opus"}}); err != nil {
		t.Fatal(err)
	}
	prof, err := s.updateProfile(ctx, api.ProfileParams{Name: "default", Models: map[string]string{"claude": ""}})
	if err != nil || prof.DefaultAgent != "codex" || len(prof.Models) != 1 || prof.Models["codex"] != "gpt-5" {
		t.Fatalf("after removing claude's model: %+v, %v", prof, err)
	}
}

func TestListAgentsDefaults(t *testing.T) {
	s := newTestServer(t)
	if _, err := s.createProfile(t.Context(), api.ProfileParams{Name: "work", DefaultAgent: ptr("codex"), Models: map[string]string{"codex": "gpt-6.1-sol"}}); err != nil {
		t.Fatal(err)
	}
	list := func(query string) map[string]agentInfo {
		rec := httptest.NewRecorder()
		s.httpListAgents(rec, httptest.NewRequest(http.MethodGet, "/v1/agents"+query, nil), nil)
		var list []agentInfo
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatalf("%s: %s", query, rec.Body)
		}
		got := map[string]agentInfo{}
		for _, a := range list {
			got[a.Name] = a
		}
		return got
	}
	work := list("?profile=work")
	if a := work["codex"]; !a.Default || a.DefaultModel != "gpt-6.1-sol" {
		t.Errorf("work's codex = default %v model %q, want true gpt-6.1-sol", a.Default, a.DefaultModel)
	}
	if a := work["claude"]; a.Default || a.DefaultModel != "" {
		t.Errorf("work's claude = default %v model %q, want false and none", a.Default, a.DefaultModel)
	}
	def := list("")
	if a := def["claude"]; !a.Default {
		t.Error("the default profile's default agent isn't claude")
	}
	if a := def["codex"]; a.Default || a.DefaultModel != "" {
		t.Errorf("default's codex = default %v model %q; work's leaked", a.Default, a.DefaultModel)
	}
	if _, ok := def["gh"]; ok {
		t.Error("gh, not an agent, is listed")
	}
}
