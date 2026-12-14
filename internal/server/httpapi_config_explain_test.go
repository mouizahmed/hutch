package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestHTTPConfigExplain(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "alpha", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{}, nil)
	serveWorkerWithStreams(t, s, "w2", api.Worker{ID: "w2", Name: "beta", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{}, nil)

	proj, err := s.store.addProject("github.com/acme/demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{
		Project: proj.ID,
		Version: 1,
		Commit:  "abc123",
		Box:     "demo-v1",
		VCPUs:   2,
		MemMiB:  2048,
		Created: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	projTOML := "version = 1\nsize.cpu = 2\nidle_timeout = \"25m\"\nautonomy = \"full\"\n"
	tpRaw, err := json.Marshal(api.TemplateParams{
		Project: proj.ID,
		Recipe:  map[string][]byte{"hutch.toml": []byte(projTOML)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.setTemplateParams(proj.ID, 1, string(tpRaw)); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)

	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	nonAdmin, err := s.createToken(api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	projAdmin, err := s.createToken(api.TokenCreateParams{Name: "proj-admin", Scopes: []string{"admin"}, Project: proj.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Non-admin and project-scoped tokens must be rejected with 403.
	for name, secret := range map[string]string{
		"non-admin":     nonAdmin.Secret,
		"project-admin": projAdmin.Secret,
	} {
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/config/explain", secret, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s GET /v1/config/explain status = %d, want 403", name, resp.StatusCode)
		}
	}

	// Configure fleet machine, per-machine override on alpha, and user layers.
	for _, p := range []api.ConfigPutParams{
		{Name: "machine", Content: "version = 1\nplacement.order = \"spread\"\nmachine.memory_margin = \"15%\"\n"},
		{Name: "machine", On: "alpha", Content: "version = 1\nmachine.memory_margin = \"25%\"\n"},
		{Name: "user", Content: "version = 1\ndefault_agent = \"codex\"\nautonomy = \"ask\"\n"},
	} {
		resp := doHTTPJSON(t, http.MethodPut, ts.URL+"/v1/config", admin.Secret, p)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT /v1/config (%s/%s) status = %d, want 200", p.Name, p.On, resp.StatusCode)
		}
	}

	explain := func(query string) api.ConfigExplainResult {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/config/explain"+query, admin.Secret, nil)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/config/explain%s status = %d, want 200", query, resp.StatusCode)
		}
		var out api.ConfigExplainResult
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode explain: %v", err)
		}
		return out
	}

	byKey := func(res api.ConfigExplainResult) map[string]api.ConfigSetting {
		m := make(map[string]api.ConfigSetting, len(res.Settings))
		for _, st := range res.Settings {
			m[st.Key] = st
		}
		return m
	}

	// Fleet-level (no project, no machine): shared machine + user + defaults.
	base := explain("")
	if base.Project != "" || base.Machine != "" {
		t.Fatalf("base project=%q machine=%q, want empty", base.Project, base.Machine)
	}
	baseMap := byKey(base)
	if st := baseMap["placement.order"]; st.Display != "spread" || st.Layer != "machine" || st.Source != "machine config" {
		t.Fatalf("placement.order = %+v", st)
	}
	if st := baseMap["machine.memory_margin"]; st.Display != "15%" || st.Layer != "machine" || st.Source != "machine config" {
		t.Fatalf("machine.memory_margin = %+v", st)
	}
	if st := baseMap["default_agent"]; st.Display != "codex" || st.Layer != "user" || st.Source != "user config" {
		t.Fatalf("default_agent = %+v", st)
	}
	if st := baseMap["size.cpu"]; st.Display != "4" || st.Layer != "default" || st.Source != "default" {
		t.Fatalf("size.cpu = %+v", st)
	}

	// Project (by slug) + machine alpha (with override): project + withheld + per-machine source.
	scoped := explain("?project=" + proj.Slug + "&machine=alpha")
	if scoped.Project != proj.ID || scoped.Machine != "alpha" {
		t.Fatalf("scoped project=%q machine=%q, want %q / alpha", scoped.Project, scoped.Machine, proj.ID)
	}
	scopedMap := byKey(scoped)
	if st := scopedMap["machine.memory_margin"]; st.Display != "25%" || st.Layer != "machine" || st.Source != "alpha's machine config" {
		t.Fatalf("alpha machine.memory_margin = %+v", st)
	}
	if st := scopedMap["size.cpu"]; st.Display != "2" || st.Layer != "project" || st.Source != ".hutch/hutch.toml" {
		t.Fatalf("project size.cpu = %+v", st)
	}
	if st := scopedMap["idle_timeout"]; st.Display != "25m" || st.Layer != "project" || st.Source != ".hutch/hutch.toml" {
		t.Fatalf("project idle_timeout = %+v", st)
	}
	if st := scopedMap["autonomy"]; st.Display != "ask" || st.Layer != "project" || st.Withheld != "full" {
		t.Fatalf("project autonomy = %+v, want ask with withheld=full", st)
	}

	// Machine beta has no override yet, so it falls back to shared machine config.
	beta := explain("?machine=beta")
	if beta.Machine != "beta" {
		t.Fatalf("beta machine = %q, want beta", beta.Machine)
	}
	if st := byKey(beta)["machine.memory_margin"]; st.Display != "15%" || st.Source != "machine config" {
		t.Fatalf("beta machine.memory_margin = %+v", st)
	}

	// Unknown project or machine -> 404.
	for _, q := range []string{"?project=nope", "?machine=nope"} {
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/config/explain"+q, admin.Secret, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET /v1/config/explain%s status = %d, want 404", q, resp.StatusCode)
		}
	}

	// Validate per-machine override allows config.PerMachine keys (e.g. api.listen) and rejects fleet-wide keys.
	valOK := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/config/validate", admin.Secret, map[string]any{
		"name":    "machine",
		"on":      "beta",
		"content": "version = 1\napi.listen = \"127.0.0.1:7420\"\n",
	})
	var valOKResp configValidateHTTPResponse
	if err := json.NewDecoder(valOK.Body).Decode(&valOKResp); err != nil {
		t.Fatal(err)
	}
	valOK.Body.Close()
	if !valOKResp.OK {
		t.Fatalf("validate per-machine api.listen failed: %+v", valOKResp)
	}

	valBad := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/config/validate", admin.Secret, map[string]any{
		"name":    "machine",
		"on":      "beta",
		"content": "version = 1\nplacement.order = \"spread\"\n",
	})
	var valBadResp configValidateHTTPResponse
	if err := json.NewDecoder(valBad.Body).Decode(&valBadResp); err != nil {
		t.Fatal(err)
	}
	valBad.Body.Close()
	if valBadResp.OK || len(valBadResp.Errors) == 0 {
		t.Fatalf("validate per-machine placement.order = %+v, want error", valBadResp)
	}
}
