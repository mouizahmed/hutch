package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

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

	environment, err := s.store.addTestEnvironment("github.com/acme/demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	projTOML := "version = 1\nsize.cpu = 2\nidle_timeout = \"25m\"\nautonomy = \"full\"\n"
	if _, err := s.saveRecipeFile(environment.ID, recipeFileHTTPRequest{Path: "hutch.toml", Text: projTOML}); err != nil {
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
	projAdmin, err := s.createToken(api.TokenCreateParams{Name: "environment-admin", Scopes: []string{"admin"}, Environment: environment.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Non-admin and environment-scoped tokens must be rejected with 403.
	for name, secret := range map[string]string{
		"non-admin":         nonAdmin.Secret,
		"environment-admin": projAdmin.Secret,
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
		{Name: "user", Content: "version = 1\nautonomy = \"ask\"\n"},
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

	// Fleet-level (no environment, no machine): shared machine + user + defaults.
	base := explain("")
	if base.Environment != "" || base.Machine != "" {
		t.Fatalf("base environment=%q machine=%q, want empty", base.Environment, base.Machine)
	}
	baseMap := byKey(base)
	if st := baseMap["placement.order"]; st.Display != "spread" || st.Layer != "machine" || st.Source != "machine config" {
		t.Fatalf("placement.order = %+v", st)
	}
	if st := baseMap["machine.memory_margin"]; st.Display != "15%" || st.Layer != "machine" || st.Source != "machine config" {
		t.Fatalf("machine.memory_margin = %+v", st)
	}
	if st := baseMap["autonomy"]; st.Display != "ask" || st.Layer != "user" || st.Source != "user config" {
		t.Fatalf("autonomy = %+v", st)
	}
	if st := baseMap["size.cpu"]; st.Display != "4" || st.Layer != "default" || st.Source != "default" {
		t.Fatalf("size.cpu = %+v", st)
	}

	// Environment (by slug) + machine alpha (with override): environment + withheld + per-machine source.
	scoped := explain("?environment=" + environment.Slug + "&machine=alpha")
	if scoped.Environment != environment.ID || scoped.Machine != "alpha" {
		t.Fatalf("scoped environment=%q machine=%q, want %q / alpha", scoped.Environment, scoped.Machine, environment.ID)
	}
	scopedMap := byKey(scoped)
	if st := scopedMap["machine.memory_margin"]; st.Display != "25%" || st.Layer != "machine" || st.Source != "alpha's machine config" {
		t.Fatalf("alpha machine.memory_margin = %+v", st)
	}
	if st := scopedMap["size.cpu"]; st.Display != "2" || st.Layer != "environment" || st.Source != "hutch.toml" {
		t.Fatalf("environment size.cpu = %+v", st)
	}
	if st := scopedMap["idle_timeout"]; st.Display != "25m" || st.Layer != "environment" || st.Source != "hutch.toml" {
		t.Fatalf("environment idle_timeout = %+v", st)
	}
	if st := scopedMap["autonomy"]; st.Display != "ask" || st.Layer != "environment" || st.Withheld != "full" {
		t.Fatalf("environment autonomy = %+v, want ask with withheld=full", st)
	}

	// Machine beta has no override yet, so it falls back to shared machine config.
	beta := explain("?machine=beta")
	if beta.Machine != "beta" {
		t.Fatalf("beta machine = %q, want beta", beta.Machine)
	}
	if st := byKey(beta)["machine.memory_margin"]; st.Display != "15%" || st.Source != "machine config" {
		t.Fatalf("beta machine.memory_margin = %+v", st)
	}

	// Unknown environment or machine -> 404.
	for _, q := range []string{"?environment=nope", "?machine=nope"} {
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

func TestHTTPConfigSetMachineKey(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "alpha", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{}, nil)
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	const before = "version = 1\n# room for the host\n[machine]\nmemory_margin = \"15%\"   # was 10%\nmax_boxes = 4\n"
	if _, _, err := s.store.putConfig("machine", 0, before); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, value string, want int) string {
		t.Helper()
		var body any
		if method == http.MethodPut {
			body = configSetHTTPRequest{Value: value}
		}
		resp := doHTTPJSON(t, method, ts.URL+path, admin.Secret, body)
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, resp.StatusCode, out, want)
		}
		return string(out)
	}
	content := func(doc string) string {
		t.Helper()
		d, err := s.store.config(doc)
		if err != nil {
			t.Fatal(err)
		}
		return d.Content
	}

	call(http.MethodPut, "/v1/config/machine/machine.memory_margin", "25%", http.StatusOK)
	if got, want := content("machine"), strings.Replace(before, `"15%"`, `"25%"`, 1); got != want {
		t.Fatalf("after set:\n%s\nwant:\n%s", got, want)
	}
	call(http.MethodDelete, "/v1/config/machine/machine.memory_margin", "", http.StatusOK)
	const unset = "version = 1\n# room for the host\n[machine]\nmax_boxes = 4\n"
	if got := content("machine"); got != unset {
		t.Fatalf("after unset:\n%s\nwant:\n%s", got, unset)
	}

	if out := call(http.MethodPut, "/v1/config/machine/machine.memory_margin", "90%", http.StatusBadRequest); !strings.Contains(out, "above the maximum 50%") {
		t.Fatalf("bad value: %s", out)
	}
	call(http.MethodPut, "/v1/config/machine/size.cpu", "2", http.StatusBadRequest)
	call(http.MethodPut, "/v1/config/machine/placement.order?on=alpha", "spread", http.StatusBadRequest)
	call(http.MethodPut, "/v1/config/machine/machine.max_boxes?on=nope", "2", http.StatusNotFound)
	if got := content("machine"); got != unset {
		t.Fatalf("a refused change wrote:\n%s", got)
	}

	call(http.MethodPut, "/v1/config/machine/machine.max_boxes?on=alpha", "2", http.StatusOK)
	if got := content(machineDoc("w1")); got != "version = 1\nmachine.max_boxes = 2\n" {
		t.Fatalf("alpha's config: %q", got)
	}
	call(http.MethodDelete, "/v1/config/machine/machine.max_boxes?on=alpha", "", http.StatusOK)
	if got := content(machineDoc("w1")); got != "version = 1\n" || content("machine") != unset {
		t.Fatalf("after unset on alpha: %q", got)
	}

	// Explain lists an unset setting too, with what the schema says of it.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/config/explain", admin.Secret, nil)
	defer resp.Body.Close()
	var out api.ConfigExplainResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	got := map[string]api.ConfigSetting{}
	for _, st := range out.Settings {
		got[st.Key] = st
	}
	listen := got["api.listen"]
	if listen.Value != nil || listen.Schema == nil || !listen.Schema.Restart || !listen.Schema.PerMachine || listen.Schema.Section != "HTTP API" || listen.Schema.Doc == "" {
		t.Fatalf("api.listen = %+v %+v", listen, listen.Schema)
	}
	if k := got["threads.echo_window"].Schema; k == nil || !k.Internal || k.Type != "duration" || k.Default != "1s" || k.Max != "1m" || !slices.Equal(k.Layers, []string{"machine"}) {
		t.Fatalf("threads.echo_window schema = %+v", k)
	}
	if _, ok := got["machine"]; ok {
		t.Fatal("machine, each computer's own, is listed")
	}
}
