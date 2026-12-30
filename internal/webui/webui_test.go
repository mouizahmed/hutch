package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPWAFiles(t *testing.T) {
	h := Handler()
	get := func(path string) (*http.Response, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		res := rec.Result()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, res.StatusCode)
		}
		return res, string(b)
	}
	res, body := get("/sw.js")
	if cc := res.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("sw.js Cache-Control = %q; want no-cache", cc)
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("sw.js Content-Type = %q", ct)
	}
	for _, want := range []string{`addEventListener("push"`, `addEventListener("notificationclick"`, "openWindow"} {
		if !strings.Contains(body, want) {
			t.Errorf("sw.js has no %s", want)
		}
	}
	res, body = get("/manifest.webmanifest")
	if ct := res.Header.Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("manifest Content-Type = %q", ct)
	}
	type icon struct{ Src, Sizes string }
	var m struct {
		Display  string `json:"display"`
		StartURL string `json:"start_url"`
		Scope    string `json:"scope"`
		Icons    []icon `json:"icons"`
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if m.Display != "standalone" || m.StartURL != "/" || m.Scope != "/" || len(m.Icons) == 0 {
		t.Fatalf("manifest = %+v", m)
	}
	for _, ic := range append(m.Icons, icon{Src: "/apple-touch-icon.png"}) {
		if res, _ := get(ic.Src); res.Header.Get("Content-Type") != "image/png" {
			t.Errorf("%s Content-Type = %q", ic.Src, res.Header.Get("Content-Type"))
		}
	}
	if _, body := get("/"); !strings.Contains(body, `rel="manifest"`) || !strings.Contains(body, `rel="apple-touch-icon"`) {
		t.Error("index.html doesn't link the manifest and the Apple touch icon")
	}
}

func TestSPAPathFallback(t *testing.T) {
	h := Handler()
	for _, p := range []string{"/machines", "/boxes/dev-1", "/boxes/dev-1/git?file=README.md", "/environments/github.com%2Fme%2Frepo", "/mcp/callback?code=abc&state=xyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d; want 200", p, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("GET %s Content-Type = %q; want text/html", p, ct)
		}
		if !strings.Contains(rec.Body.String(), `<div id="root">`) {
			t.Errorf("GET %s did not return index.html", p)
		}
	}
	for _, p := range []string{"/v1/boxes", "/v1", "/mcp"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d; want 404", p, rec.Code)
		}
	}
}

func TestConsoleContentSecurityPolicy(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	got := map[string]string{}
	for _, d := range strings.Split(rec.Header().Get("Content-Security-Policy"), ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(d), " ")
		got[name] = value
	}
	for name, want := range map[string]string{
		"default-src": "'self'", "script-src": "'self'", "connect-src": "'self'",
		"frame-ancestors": "'none'", "base-uri": "'none'", "form-action": "'self'",
	} {
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}
}
