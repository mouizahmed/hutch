package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

// TestOperatorOnlyHTTP is MOU-27's exit: a request without operator auth, a
// forged Origin, and a cross-site request through a name pointed at this
// machine (DNS rebinding) are each refused; the operator gets through.
func TestOperatorOnlyHTTP(t *testing.T) {
	s := newTestServer(t)
	raw, _ := json.Marshal(api.TokenCreateParams{Name: "operator", Scopes: []string{"admin"}})
	res, err := s.tokenCreate(t.Context(), raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	secret := res.(api.TokenCreateResult).Secret
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(ts.URL, "http://"), ":")

	do := func(method, path, host string, hdr ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader("{}"))
		if host != "" {
			req.Host = host
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	cookie := sessionCookieName + "=" + secret
	for _, c := range []struct {
		name    string
		method  string
		host    string
		hdr     []string
		code    int
		errCode string
	}{
		{"no operator auth", "GET", "", nil, http.StatusUnauthorized, "unauthorized"},
		{"bad token", "GET", "", []string{"Authorization", "Bearer nope"}, http.StatusUnauthorized, "unauthorized"},
		{"forged Origin on a cookie write", "DELETE", "", []string{"Cookie", cookie, "Origin", "https://evil.example"}, http.StatusForbidden, "origin_forbidden"},
		{"rebound name, with a token", "GET", "evil.example:" + port, []string{"Authorization", "Bearer " + secret}, http.StatusForbidden, "host_forbidden"},
		{"rebound name, no auth at all", "GET", "evil.example:" + port, nil, http.StatusForbidden, "host_forbidden"},
		{"operator by token", "GET", "", []string{"Authorization", "Bearer " + secret}, http.StatusOK, ""},
		{"operator by cookie", "GET", "", []string{"Cookie", cookie}, http.StatusOK, ""},
		{"operator through localhost", "GET", "localhost:" + port, []string{"Authorization", "Bearer " + secret}, http.StatusOK, ""},
	} {
		path := "/v1/boxes"
		if c.method == "DELETE" {
			path = "/v1/boxes/nobox"
		}
		code, body := do(c.method, path, c.host, c.hdr...)
		if code != c.code || (c.errCode != "" && !strings.Contains(body, `"code":"`+c.errCode+`"`)) {
			t.Errorf("%s: %d %s, want %d %s", c.name, code, strings.TrimSpace(body), c.code, c.errCode)
		}
	}

	// A name the operator configured is this machine too.
	put, _ := json.Marshal(api.ConfigPutParams{Name: "machine", Content: "api.hosts = [\"homelab.tailnet.ts.net\"]\n"})
	if _, err := s.configPut(t.Context(), put, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := do("GET", "/v1/boxes", "homelab.tailnet.ts.net:"+port, "Authorization", "Bearer "+secret); code != http.StatusOK {
		t.Errorf("configured name: %d %s, want 200", code, body)
	}
}
