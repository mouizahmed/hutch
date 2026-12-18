package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func setupProjectTokenTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	boxes := []api.Box{
		{ID: "alpha-v1", Worker: "w1", Project: "github.com/acme/alpha", Kind: api.BoxVersion, State: api.BoxAsleep, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "alpha-box", Worker: "w1", Project: "github.com/acme/alpha", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "beta-v1", Worker: "w1", Project: "github.com/acme/beta", Kind: api.BoxVersion, State: api.BoxAsleep, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "beta-box", Worker: "w1", Project: "github.com/acme/beta", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "scratch-box", Worker: "w1", Project: "", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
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

	if _, err := s.store.addProject("github.com/acme/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addProject("github.com/acme/beta", "beta"); err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		if err := s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(b.ID, boxMeta{project: b.Project, kind: b.Kind}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setBoxCredentials(b.ID, []string{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.addTemplate(api.Template{Project: "github.com/acme/alpha", Version: 1, Box: "alpha-v1", VCPUs: 2, MemMiB: 2048, Created: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{Project: "github.com/acme/beta", Version: 1, Box: "beta-v1", VCPUs: 2, MemMiB: 2048, Created: now}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	return s, ts
}

func TestProjectTokenCreationNormalization(t *testing.T) {
	s, _ := setupProjectTokenTestServer(t)

	// Slug normalizes to canonical project ID.
	bySlug, err := s.createToken(api.TokenCreateParams{
		Name:    "alpha-slug",
		Scopes:  []string{"boxes:read"},
		Project: "alpha",
	})
	if err != nil {
		t.Fatalf("createToken(slug) error = %v", err)
	}
	if bySlug.Token.Project != "github.com/acme/alpha" {
		t.Fatalf("slug token project = %q, want github.com/acme/alpha", bySlug.Token.Project)
	}

	// Git URL normalizes to canonical project ID.
	byURL, err := s.createToken(api.TokenCreateParams{
		Name:    "alpha-url",
		Scopes:  []string{"boxes:read"},
		Project: "https://github.com/acme/alpha.git",
	})
	if err != nil {
		t.Fatalf("createToken(url) error = %v", err)
	}
	if byURL.Token.Project != "github.com/acme/alpha" {
		t.Fatalf("url token project = %q, want github.com/acme/alpha", byURL.Token.Project)
	}

	// Unknown slug is rejected.
	if _, err := s.createToken(api.TokenCreateParams{
		Name:    "bad",
		Scopes:  []string{"boxes:read"},
		Project: "nonexistent-slug",
	}); err == nil {
		t.Fatal("expected error for unknown project slug")
	}
}

func TestProjectTokenListsAndBoxAccess(t *testing.T) {
	s, ts := setupProjectTokenTestServer(t)

	alphaTok, err := s.createToken(api.TokenCreateParams{
		Name:    "alpha-rw",
		Scopes:  []string{"boxes:read", "boxes:write", "exec", "run", "events"},
		Project: "alpha",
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

	// GET /v1/projects lists only github.com/acme/alpha.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/projects", alphaTok.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/projects status = %d", resp.StatusCode)
	}
	var projs []httpProjectSummary
	if err := json.NewDecoder(resp.Body).Decode(&projs); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(projs) != 1 || projs[0].ID != "github.com/acme/alpha" {
		t.Fatalf("GET /v1/projects = %+v, want only alpha", projs)
	}

	// GET /v1/snapshots lists only alpha snapshots.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/snapshots", alphaTok.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/snapshots status = %d", resp.StatusCode)
	}
	var snaps []api.Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snaps); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(snaps) == 0 {
		t.Fatal("expected alpha snapshots")
	}
	for _, sn := range snaps {
		if sn.Project != "github.com/acme/alpha" {
			t.Fatalf("unexpected snapshot from project %q: %+v", sn.Project, sn)
		}
	}

	// Own box succeeds.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/alpha-box", alphaTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/boxes/alpha-box status = %d, want 200", resp.StatusCode)
	}
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/projects/detail?id=alpha", alphaTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/projects/detail?id=alpha status = %d, want 200", resp.StatusCode)
	}

	// Other project's box and scratch box are refused (403) across box routes.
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
			{http.MethodPost, "/v1/boxes/" + target + "/snapshot", nil},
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

	// Snapshot fork/restore on beta-box is refused (403).
	for _, path := range []string{"/v1/snapshots/beta-box@1/fork", "/v1/snapshots/beta-box@1/restore"} {
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+path, alphaTok.Secret, map[string]any{})
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST %s status = %d, want 403", path, resp.StatusCode)
		}
	}

	// Creating boxes outside alpha (different project, no project, scratch from, from_box) is refused (403).
	for _, body := range []map[string]any{
		{"project": "github.com/acme/beta"},
		{"project": "beta"},
		{"image": api.DefaultImage},
		{},
		{"from": "beta-box"},
		{"from": "scratch-box"},
		{"from_box": "beta-box"},
		{"project": "github.com/acme/beta", "dry_run": true},
		{"dry_run": true},
	} {
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", alphaTok.Secret, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /v1/boxes %v status = %d, want 403", body, resp.StatusCode)
		}
	}

	// POST /v1/run without a project-owned source box is refused (403).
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

	// A box the token's project can't be checked for, because it doesn't exist,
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

	// Dry-run and create in own project are allowed (both canonical ID and slug).
	for _, proj := range []string{"github.com/acme/alpha", "alpha"} {
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", alphaTok.Secret, map[string]any{
			"project": proj,
			"dry_run": true,
		})
		if resp.StatusCode != http.StatusOK {
			var errBody map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&errBody)
			resp.Body.Close()
			t.Fatalf("POST /v1/boxes dry_run (%s) status = %d (%v), want 200", proj, resp.StatusCode, errBody)
		}
		resp.Body.Close()
	}
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", alphaTok.Secret, map[string]any{
		"id":      "alpha-created",
		"project": "github.com/acme/alpha",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/boxes (alpha) status = %d, want 201", resp.StatusCode)
	}
}

func TestProjectTokenRefusedOnMachineAndOtherProjectEndpoints(t *testing.T) {
	s, ts := setupProjectTokenTestServer(t)

	// Even an admin token scoped to a project must be refused on machine endpoints and other projects.
	adminAlpha, err := s.createToken(api.TokenCreateParams{
		Name:    "admin-alpha",
		Scopes:  []string{"admin"},
		Project: "github.com/acme/alpha",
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
		{http.MethodGet, "/v1/projects/repos", nil},
		{http.MethodPost, "/v1/projects", map[string]any{"repo": "github.com/acme/gamma"}},
		{http.MethodDelete, "/v1/projects?id=github.com/acme/alpha", nil},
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
		// Other project's endpoints:
		{http.MethodGet, "/v1/projects/detail?id=github.com/acme/beta", nil},
		{http.MethodGet, "/v1/projects/detail?id=beta", nil},
		{http.MethodPost, "/v1/projects/template-box", map[string]any{"id": "github.com/acme/beta"}},
		{http.MethodPost, "/v1/projects/template-build", map[string]any{"id": "github.com/acme/beta"}},
		{http.MethodPost, "/v1/projects/template-snapshot", map[string]any{"id": "github.com/acme/beta"}},
		{http.MethodDelete, "/v1/projects/templates/v1?project=github.com/acme/beta", nil},
		{http.MethodPost, "/v1/projects/doctor", map[string]any{"id": "github.com/acme/beta"}},
		{http.MethodGet, "/v1/projects/secrets?id=github.com/acme/beta", nil},
		{http.MethodPut, "/v1/projects/secrets", map[string]any{"project": "github.com/acme/beta", "files": []any{}}},
		{http.MethodPost, "/v1/projects/secrets/file", map[string]any{"project": "github.com/acme/beta", "path": ".env", "text": "x"}},
		{http.MethodDelete, "/v1/projects/secrets/file?id=github.com/acme/beta&path=.env", nil},
	}
	for _, tc := range machineReqs {
		resp := doHTTPJSON(t, tc.method, ts.URL+tc.path, adminAlpha.Secret, tc.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s with project admin token status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Own project secrets GET succeeds with admin+project token.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/projects/secrets?id=github.com/acme/alpha", adminAlpha.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/projects/secrets (own project) status = %d, want 200", resp.StatusCode)
	}
}

func TestProjectTokenEventsAndMCPFiltering(t *testing.T) {
	s, ts := setupProjectTokenTestServer(t)

	alphaTok, err := s.createToken(api.TokenCreateParams{
		Name:    "alpha-ev",
		Scopes:  []string{"admin"},
		Project: "github.com/acme/alpha",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Event filtering: alpha allowed, beta/scratch/worker/machine-alert refused.
	if !s.eventAllowed(api.Event{Type: api.EventBox, Box: &api.Box{ID: "alpha-box", Project: "github.com/acme/alpha"}}, &alphaTok.Token) {
		t.Fatal("expected alpha box event to be allowed")
	}
	if s.eventAllowed(api.Event{Type: api.EventBox, Box: &api.Box{ID: "beta-box", Project: "github.com/acme/beta"}}, &alphaTok.Token) {
		t.Fatal("expected beta box event to be filtered")
	}
	if s.eventAllowed(api.Event{Type: api.EventBox, Box: &api.Box{ID: "scratch-box", Project: ""}}, &alphaTok.Token) {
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
	// Removed box event after deletion uses hub's boxProjects map.
	_ = s.refreshEvents()
	if !s.eventAllowed(api.Event{Type: api.EventBoxRemoved, ID: "alpha-box"}, &alphaTok.Token) {
		t.Fatal("expected alpha EventBoxRemoved to be allowed")
	}
	if s.eventAllowed(api.Event{Type: api.EventBoxRemoved, ID: "beta-box"}, &alphaTok.Token) {
		t.Fatal("expected beta EventBoxRemoved to be filtered")
	}

	// MCP backend enforces project scope.
	mcp := &tokenMCPBackend{s: s, tok: &alphaTok.Token}
	if _, err := mcp.ListModels(t.Context(), ""); err == nil {
		t.Fatal("expected MCP ListModels to fail for project token")
	}
	if _, err := mcp.ListMachines(t.Context()); err == nil {
		t.Fatal("expected MCP ListMachines to fail for project token")
	}
	if err := mcp.SetMachineDraining(t.Context(), "w1", true); err == nil {
		t.Fatal("expected MCP SetMachineDraining to fail for project token")
	}
	if _, err := mcp.GetBox(t.Context(), "beta-box"); err == nil {
		t.Fatal("expected MCP GetBox(beta-box) to fail for project token")
	}
	if _, err := mcp.GetBox(t.Context(), "alpha-box"); err != nil {
		t.Fatalf("expected MCP GetBox(alpha-box) to succeed, got %v", err)
	}
	mcpBoxes, err := mcp.ListBoxes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(mcpBoxes) != 1 || mcpBoxes[0].ID != "alpha-box" {
		t.Fatalf("MCP ListBoxes = %+v, want only alpha-box", mcpBoxes)
	}
	if _, err := mcp.CreateBox(t.Context(), mcpserver.CreateBoxRequest{Project: "github.com/acme/beta"}); err == nil {
		t.Fatal("expected MCP CreateBox in beta to fail")
	}
	if err := mcp.RemoveTemplateVersion(t.Context(), "github.com/acme/beta", 1, false); err == nil {
		t.Fatal("expected MCP RemoveTemplateVersion in beta to fail")
	}

	// /v1/openapi.json includes project on TokenCreateParams and APIToken.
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
		if _, ok := s.Properties["project"]; !ok {
			t.Fatalf("openapi schema %s missing project property: %v", schema, s.Properties)
		}
	}
}
