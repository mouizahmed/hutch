package server

import (
	"context"
	"encoding/json"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func setupEnvironmentTokenTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	boxes := []api.Box{
		{ID: "alpha-v1", Worker: "w1", Environment: "github.com/acme/alpha", Kind: api.BoxVersion, State: api.BoxAsleep, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "alpha-box", Worker: "w1", Environment: "github.com/acme/alpha", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "beta-v1", Worker: "w1", Environment: "github.com/acme/beta", Kind: api.BoxVersion, State: api.BoxAsleep, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "beta-box", Worker: "w1", Environment: "github.com/acme/beta", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "scratch-box", Worker: "w1", Environment: "", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
	}

	serveWorkerWithStreams(t, s, "w1", api.Worker{
		ID:     "w1",
		Name:   "main",
		Online: true,
		CPUs:   8,
		MemMiB: 16384,
		Boxes:  boxes,
	}, rpc.Mux{
		api.BoxExec: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return rpc.ExitCode(0), nil
		},
	}, nil)

	if _, err := s.store.addTestEnvironment("github.com/acme/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("github.com/acme/beta", "beta"); err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		if err := s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(b.ID, boxMeta{environment: b.Environment, kind: b.Kind}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setBoxCredentials(b.ID, []string{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.addTemplate(api.Template{Environment: "github.com/acme/alpha", Version: 1, Box: "alpha-v1", VCPUs: 2, MemMiB: 2048, Created: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{Environment: "github.com/acme/beta", Version: 1, Box: "beta-v1", VCPUs: 2, MemMiB: 2048, Created: now}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	return s, ts
}

func TestEnvironmentTokenCreationNormalization(t *testing.T) {
	s, _ := setupEnvironmentTokenTestServer(t)

	// Slug normalizes to canonical environment ID.
	bySlug, err := s.createToken(api.TokenCreateParams{
		Name:        "alpha-slug",
		Scopes:      []string{"boxes:read"},
		Environment: "alpha",
	})
	if err != nil {
		t.Fatalf("createToken(slug) error = %v", err)
	}
	if bySlug.Token.Environment != "github.com/acme/alpha" {
		t.Fatalf("slug token environment = %q, want github.com/acme/alpha", bySlug.Token.Environment)
	}

	// Git URL normalizes to canonical environment ID.
	byURL, err := s.createToken(api.TokenCreateParams{
		Name:        "alpha-url",
		Scopes:      []string{"boxes:read"},
		Environment: "https://github.com/acme/alpha.git",
	})
	if err != nil {
		t.Fatalf("createToken(url) error = %v", err)
	}
	if byURL.Token.Environment != "github.com/acme/alpha" {
		t.Fatalf("url token environment = %q, want github.com/acme/alpha", byURL.Token.Environment)
	}

	// Unknown slug is rejected.
	if _, err := s.createToken(api.TokenCreateParams{
		Name:        "bad",
		Scopes:      []string{"boxes:read"},
		Environment: "nonexistent-slug",
	}); err == nil {
		t.Fatal("expected error for unknown environment slug")
	}
}

func TestEnvironmentTokenListsAndBoxAccess(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)

	alphaTok, err := s.createToken(api.TokenCreateParams{
		Name:        "alpha-rw",
		Scopes:      []string{"boxes:read", "boxes:write", "exec", "run", "events"},
		Environment: "alpha",
	})
	if err != nil {
		t.Fatal(err)
	}

	// GET /v1/boxes lists only alpha-box.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes", alphaTok.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/boxes status = %d", resp.StatusCode)
	}
	var boxes []api.Box
	if err := json.NewDecoder(resp.Body).Decode(&boxes); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(boxes) != 1 || boxes[0].ID != "alpha-box" {
		t.Fatalf("GET /v1/boxes = %+v, want only alpha-box", boxes)
	}

	// GET /v1/environments lists only github.com/acme/alpha.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/environments", alphaTok.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/environments status = %d", resp.StatusCode)
	}
	var projs []httpEnvironmentSummary
	if err := json.NewDecoder(resp.Body).Decode(&projs); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(projs) != 1 || projs[0].ID != "github.com/acme/alpha" {
		t.Fatalf("GET /v1/environments = %+v, want only alpha", projs)
	}

	// Own box succeeds.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/alpha-box", alphaTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/boxes/alpha-box status = %d, want 200", resp.StatusCode)
	}
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/environments/alpha", alphaTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/environments/alpha status = %d, want 200", resp.StatusCode)
	}

	// Other environment's box and scratch box are refused (403) across box routes.
	for _, target := range []string{"beta-box", "scratch-box"} {
		for _, tc := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/v1/boxes/" + target, nil},
			{http.MethodDelete, "/v1/boxes/" + target, nil},
			{http.MethodPost, "/v1/boxes/" + target + "/wake", nil},
			{http.MethodPost, "/v1/boxes/" + target + "/sleep", nil},
			{http.MethodPost, "/v1/boxes/" + target + "/fork", map[string]any{}},
			{http.MethodPost, "/v1/boxes/" + target + "/exec", map[string]any{"command": "id"}},
			{http.MethodPost, "/v1/boxes/" + target + "/run", map[string]any{"prompt": "hi"}},
			{http.MethodGet, "/v1/boxes/" + target + "/files?path=.", nil},
			{http.MethodPut, "/v1/boxes/" + target + "/files", map[string]any{"path": "a.txt", "text": "x"}},
			{http.MethodGet, "/v1/boxes/" + target + "/threads", nil},
			{http.MethodGet, "/v1/boxes/" + target + "/status", nil},
			{http.MethodGet, "/v1/boxes/" + target + "/git/status", nil},
			{http.MethodGet, "/v1/boxes/" + target + "/workspace/list", nil},
		} {
			resp := doHTTPJSON(t, tc.method, ts.URL+tc.path, alphaTok.Secret, tc.body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s with alpha token status = %d, want 403", tc.method, tc.path, resp.StatusCode)
			}
		}
	}

	// Creating boxes outside alpha (different environment, no environment, scratch from, work_from) is refused (403).
	for _, body := range []map[string]any{
		{"environment": "github.com/acme/beta"},
		{"environment": "beta"},
		{"image": api.DefaultImage},
		{},
		{"from": "beta-box"},
		{"from": "scratch-box"},
		{"work_from": "beta-box"},
		{"environment": "github.com/acme/beta", "dry_run": true},
		{"dry_run": true},
	} {
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", alphaTok.Secret, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /v1/boxes %v status = %d, want 403", body, resp.StatusCode)
		}
	}

	// POST /v1/run without an environment-owned source box is refused (403).
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/run", alphaTok.Secret, map[string]any{"command": "echo hi"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /v1/run (no source) status = %d, want 403", resp.StatusCode)
	}
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/run", alphaTok.Secret, map[string]any{"from": "beta-box", "command": "echo hi"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /v1/run (beta source) status = %d, want 403", resp.StatusCode)
	}

	// A box the token's environment can't be checked for, because it doesn't exist,
	// is refused rather than let through to the handler.
	for _, path := range []string{"/v1/boxes/no-such-box", "/v1/boxes/no-such-box/exec"} {
		method := http.MethodGet
		var body any
		if strings.HasSuffix(path, "/exec") {
			method, body = http.MethodPost, map[string]any{"command": []string{"true"}}
		}
		resp := doHTTPJSON(t, method, ts.URL+path, alphaTok.Secret, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s status = %d, want 403", method, path, resp.StatusCode)
		}
	}

	// Dry-run and create in own environment are allowed (both canonical ID and slug).
	for _, environment := range []string{"github.com/acme/alpha", "alpha"} {
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", alphaTok.Secret, map[string]any{
			"environment": environment,
			"dry_run":     true,
		})
		if resp.StatusCode != http.StatusOK {
			var errBody map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&errBody)
			resp.Body.Close()
			t.Fatalf("POST /v1/boxes dry_run (%s) status = %d (%v), want 200", environment, resp.StatusCode, errBody)
		}
		resp.Body.Close()
	}
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", alphaTok.Secret, map[string]any{
		"id":          "alpha-created",
		"environment": "github.com/acme/alpha",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/boxes (alpha) status = %d, want 201", resp.StatusCode)
	}
}

func TestEnvironmentTokenRefusedOnMachineAndOtherEnvironmentEndpoints(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)

	// Even an admin token scoped to an environment must be refused on machine endpoints and other environments.
	adminAlpha, err := s.createToken(api.TokenCreateParams{
		Name:        "admin-alpha",
		Scopes:      []string{"admin"},
		Environment: "github.com/acme/alpha",
	})
	if err != nil {
		t.Fatal(err)
	}

	machineReqs := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/v1/sizes", nil},
		{http.MethodGet, "/v1/workers", nil},
		{http.MethodPost, "/v1/workers/enroll", map[string]any{}},
		{http.MethodPost, "/v1/workers/w1/drain", nil},
		{http.MethodPost, "/v1/workers/w1/undrain", nil},
		{http.MethodPost, "/v1/workers/w1/lead", nil},
		{http.MethodDelete, "/v1/workers/w1", nil},
		{http.MethodGet, "/v1/workers/w1/logs", nil},
		{http.MethodGet, "/v1/doctor", nil},
		{http.MethodGet, "/v1/tailnet", nil},
		{http.MethodPost, "/v1/tailnet", map[string]any{"auth_key": "tskey-x"}},
		{http.MethodDelete, "/v1/tailnet", nil},
		{http.MethodGet, "/v1/workers/w1/metrics", nil},
		{http.MethodGet, "/v1/github/repos", nil},
		{http.MethodPost, "/v1/environments", map[string]any{"repos": []map[string]any{{"repo": "github.com/acme/gamma"}}}},
		{http.MethodDelete, "/v1/environments/github.com%2Facme%2Falpha", nil},
		{http.MethodGet, "/v1/agents", nil},
		{http.MethodGet, "/v1/models", nil},
		{http.MethodGet, "/v1/config", nil},
		{http.MethodPut, "/v1/config", map[string]any{}},
		{http.MethodGet, "/v1/config/explain", nil},
		{http.MethodPost, "/v1/config/validate", map[string]any{}},
		{http.MethodGet, "/v1/providers", nil},
		{http.MethodGet, "/v1/auth/usage", nil},
		{http.MethodPost, "/v1/providers", map[string]any{}},
		{http.MethodDelete, "/v1/providers/anthropic/key", nil},
		{http.MethodPost, "/v1/github/oauth", nil},
		{http.MethodGet, "/v1/user", nil},
		{http.MethodGet, "/v1/tokens", nil},
		{http.MethodPost, "/v1/tokens", map[string]any{"name": "x"}},
		{http.MethodDelete, "/v1/tokens/" + adminAlpha.Token.ID, nil},
		{http.MethodGet, "/v1/webhooks", nil},
		{http.MethodPost, "/v1/webhooks", map[string]any{"url": "https://example.com/hook"}},
		{http.MethodPost, "/v1/notify/test", nil},
		{http.MethodGet, "/v1/push", nil},
		{http.MethodPost, "/v1/push/devices", map[string]any{"endpoint": "https://push.example.com/x"}},
		{http.MethodDelete, "/v1/push/devices/push_0123456789abcdef", nil},
		// Other environment's endpoints:
		{http.MethodGet, "/v1/environments/github.com%2Facme%2Fbeta", nil},
		{http.MethodGet, "/v1/environments/beta", nil},
		{http.MethodPost, "/v1/environments/github.com%2Facme%2Fbeta/template-box", map[string]any{}},
		{http.MethodPost, "/v1/environments/github.com%2Facme%2Fbeta/template-build", map[string]any{}},
		{http.MethodPost, "/v1/environments/github.com%2Facme%2Fbeta/template-publish", map[string]any{}},
		{http.MethodDelete, "/v1/environments/github.com%2Facme%2Fbeta/templates/v1", nil},
		{http.MethodPost, "/v1/environments/github.com%2Facme%2Fbeta/doctor", map[string]any{}},
		{http.MethodGet, "/v1/environments/github.com%2Facme%2Fbeta/secrets", nil},
		{http.MethodPut, "/v1/environments/github.com%2Facme%2Fbeta/secrets", map[string]any{"files": []any{}}},
		{http.MethodPost, "/v1/environments/github.com%2Facme%2Fbeta/secrets/file", map[string]any{"path": ".env", "text": "x"}},
		{http.MethodDelete, "/v1/environments/github.com%2Facme%2Fbeta/secrets/file?path=.env", nil},
	}
	for _, tc := range machineReqs {
		resp := doHTTPJSON(t, tc.method, ts.URL+tc.path, adminAlpha.Secret, tc.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s with environment admin token status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Own environment secrets GET succeeds with admin+environment token.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/environments/github.com%2Facme%2Falpha/secrets", adminAlpha.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/environments/secrets (own environment) status = %d, want 200", resp.StatusCode)
	}
}

func TestEnvironmentTokenEventsAndMCPFiltering(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)

	alphaTok, err := s.createToken(api.TokenCreateParams{
		Name:        "alpha-ev",
		Scopes:      []string{"admin"},
		Environment: "github.com/acme/alpha",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Event filtering: alpha allowed, beta/scratch/worker/machine-alert refused.
	if !s.eventAllowed(api.Event{Type: api.EventBox, Box: &api.Box{ID: "alpha-box", Environment: "github.com/acme/alpha"}}, &alphaTok.Token) {
		t.Fatal("expected alpha box event to be allowed")
	}
	if s.eventAllowed(api.Event{Type: api.EventBox, Box: &api.Box{ID: "beta-box", Environment: "github.com/acme/beta"}}, &alphaTok.Token) {
		t.Fatal("expected beta box event to be filtered")
	}
	if s.eventAllowed(api.Event{Type: api.EventBox, Box: &api.Box{ID: "scratch-box", Environment: ""}}, &alphaTok.Token) {
		t.Fatal("expected scratch box event to be filtered")
	}
	if s.eventAllowed(api.Event{Type: api.EventWorker, Worker: &api.Worker{ID: "w1"}}, &alphaTok.Token) {
		t.Fatal("expected worker event to be filtered")
	}
	if s.eventAllowed(api.Event{Type: api.EventAlert}, &alphaTok.Token) {
		t.Fatal("expected machine alert event (nil Thread) to be filtered")
	}
	if s.eventAllowed(api.Event{Type: api.EventMachineThreshold, MachineThreshold: &api.MachineThresholdEvent{WorkerID: "w1", Resource: "memory_pressure", State: "high"}}, &alphaTok.Token) {
		t.Fatal("expected machine threshold event to be filtered")
	}
	if !s.eventAllowed(api.Event{Type: api.EventThread, Thread: &api.Thread{Box: "alpha-box", N: 1}}, &alphaTok.Token) {
		t.Fatal("expected alpha thread event to be allowed")
	}
	if s.eventAllowed(api.Event{Type: api.EventThread, Thread: &api.Thread{Box: "beta-box", N: 1}}, &alphaTok.Token) {
		t.Fatal("expected beta thread event to be filtered")
	}
	// Removed box event after deletion uses hub's boxEnvironments map.
	_ = s.refreshEvents()
	if !s.eventAllowed(api.Event{Type: api.EventBoxRemoved, ID: "alpha-box"}, &alphaTok.Token) {
		t.Fatal("expected alpha EventBoxRemoved to be allowed")
	}
	if s.eventAllowed(api.Event{Type: api.EventBoxRemoved, ID: "beta-box"}, &alphaTok.Token) {
		t.Fatal("expected beta EventBoxRemoved to be filtered")
	}

	// MCP backend enforces environment scope.
	mcp := func(tool string, args map[string]any) (string, error) {
		return mcpTool(t, s, &alphaTok.Token, tool, args)
	}
	version := func(environment string) map[string]any {
		return map[string]any{"environment": environment, "version": 1}
	}
	for tool, args := range map[string]map[string]any{
		"hutch_list_models":             {},
		"hutch_list_machines":           {},
		"hutch_drain_machine":           {"id": "w1"},
		"hutch_get_box":                 {"box": "beta-box"},
		"hutch_create_box":              {"environment": "github.com/acme/beta"},
		"hutch_remove_template_version": version("github.com/acme/beta"),
		"hutch_use_template_version":    version("github.com/acme/beta"),
	} {
		if text, err := mcp(tool, args); err == nil || !strings.Contains(err.Error(), "forbidden") {
			t.Fatalf("expected MCP %s to be refused an environment token, got %s %v", tool, text, err)
		}
	}
	if _, err := mcp("hutch_get_box", map[string]any{"box": "alpha-box"}); err != nil {
		t.Fatalf("expected MCP get_box(alpha-box) to succeed, got %v", err)
	}
	var mcpBoxes []mcpserver.BoxInfo
	listed, err := mcp("hutch_list_boxes", nil)
	if err == nil {
		err = json.Unmarshal([]byte(listed), &mcpBoxes)
	}
	if err != nil || len(mcpBoxes) != 1 || mcpBoxes[0].ID != "alpha-box" {
		t.Fatalf("MCP list_boxes = %s %v, want only alpha-box", listed, err)
	}
	if _, err := mcp("hutch_use_template_version", version("github.com/acme/alpha")); err != nil {
		t.Fatalf("MCP use_template_version in alpha: %v", err)
	}

	// /v1/openapi.json includes environment on TokenCreateParams and APIToken.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/openapi.json", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/openapi.json status = %d", resp.StatusCode)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&spec); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, schema := range []string{"TokenCreateParams", "APIToken"} {
		s, ok := spec.Components.Schemas[schema]
		if !ok {
			t.Fatalf("openapi schema %s missing", schema)
		}
		if _, ok := s.Properties["environment"]; !ok {
			t.Fatalf("openapi schema %s missing environment property: %v", schema, s.Properties)
		}
	}
}

// Secret files' names are shown only of an environment the token reaches.
func TestLimitedTokenSecretFileNames(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)
	for _, env := range []string{"alpha", "beta"} {
		raw, _ := json.Marshal(api.Secrets{Environment: "github.com/acme/" + env, Files: []guestproto.File{{Path: env + ".env", Data: []byte("x"), Mode: 0o600}}})
		if _, err := s.secretsPut(t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		params api.TokenCreateParams
		sees   []string
		not    string
	}{
		{api.TokenCreateParams{Boxes: []string{"alpha-box"}}, []string{"alpha"}, "beta"},
		{api.TokenCreateParams{Boxes: []string{"scratch-box"}}, nil, "beta"},
		{api.TokenCreateParams{Environment: "alpha"}, []string{"alpha"}, "beta"},
		{api.TokenCreateParams{}, []string{"alpha", "beta"}, ""},
	} {
		tc.params.Name, tc.params.Scopes = "t", []string{"boxes:read"}
		tok, err := s.createToken(tc.params)
		if err != nil {
			t.Fatal(err)
		}
		var seen string
		for _, env := range []string{"alpha", "beta"} {
			resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/environments/"+env, tok.Secret, nil)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			seen += string(body)
			if tool, err := mcpTool(t, s, &tok.Token, "hutch_get_environment", map[string]any{"environment": env}); err == nil {
				seen += tool
			}
		}
		for _, env := range tc.sees {
			if !strings.Contains(seen, env+".env") {
				t.Errorf("%+v doesn't see %s's secret file", tc.params, env)
			}
		}
		if tc.not != "" && strings.Contains(seen, tc.not+".env") {
			t.Errorf("%+v sees %s's secret file", tc.params, tc.not)
		}
	}
}
