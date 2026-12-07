package keys

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNormalizeDomain(t *testing.T) {
	valid := map[string]string{
		"github.com":         "github.com",
		"API.GitHub.com.":    "api.github.com",
		"*.npmjs.org":        "*.npmjs.org",
		"  proxy.golang.org": "proxy.golang.org",
	}
	for in, want := range valid {
		got, err := NormalizeDomain(in)
		if err != nil || got != want {
			t.Errorf("NormalizeDomain(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	invalid := []string{"", "*", "*.", "1.2.3.4", "https://github.com", "foo/bar", "bad..domain", ".leading.com"}
	for _, in := range invalid {
		if got, err := NormalizeDomain(in); err == nil {
			t.Errorf("NormalizeDomain(%q) = %q, expected error", in, got)
		}
	}
}

func TestEgressPolicyAllowsHost(t *testing.T) {
	pol := EgressPolicy{
		Mode:    EgressAllowlist,
		Domains: []string{"proxy.golang.org", "*.npmjs.org"},
	}
	cases := []struct {
		name     string
		host     string
		port     string
		allow    []string
		hasLogin bool
		want     bool
	}{
		{"exact_domain", "proxy.golang.org", "443", nil, false, true},
		{"subdomain", "sum.proxy.golang.org", "443", nil, false, true},
		{"wildcard_sub", "registry.npmjs.org", "443", nil, false, true},
		{"wildcard_apex", "npmjs.org", "443", nil, false, true},
		{"suffix_attack_blocked", "evilproxy.golang.org", "443", nil, false, false},
		{"unrelated_blocked", "exfil.example.com", "443", nil, false, false},
		{"raw_ip_blocked", "1.1.1.1", "443", nil, false, false},
		{"granted_login_allowed", "api.anthropic.com", "443", nil, true, true},
		{"explicit_network_allow_allowed", "db.internal", "5432", []string{"db.internal:5432"}, false, true},
		{"explicit_network_allow_wrong_port", "db.internal", "443", []string{"db.internal:5432"}, false, false},
	}
	for _, tc := range cases {
		if got := pol.AllowsHost(tc.host, tc.port, tc.allow, tc.hasLogin); got != tc.want {
			t.Errorf("%s: AllowsHost(%q:%s) = %v, want %v", tc.name, tc.host, tc.port, got, tc.want)
		}
	}

	open := EgressPolicy{Mode: EgressOpen}
	if !open.AllowsHost("anything.example", "443", nil, false) {
		t.Fatal("open egress should allow any host")
	}

	deny := EgressPolicy{Mode: EgressDeny, Domains: []string{"github.com"}}
	if !deny.AllowsHost("api.anthropic.com", "443", nil, true) {
		t.Fatal("deny egress must still allow granted Auth v2 login hosts")
	}
	if !deny.AllowsHost("10.0.0.5", "5432", []string{"10.0.0.5:5432"}, false) {
		t.Fatal("deny egress must allow explicit network.allow targets")
	}
	if deny.AllowsHost("github.com", "443", nil, false) {
		t.Fatal("deny egress must block public hosts even when Domains is set")
	}
}

func TestProxyAllowlistBlocksDisallowedConnect(t *testing.T) {
	p := NewProxy()
	cert, key, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Set(Table{
		CACert: cert,
		CAKey:  key,
		Grants: map[string][]string{"box-1": {"claude"}},
		Logins: []Login{{
			Name:    "claude",
			Adapter: "claude",
			Hosts:   []string{"api.anthropic.com"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	h := &boxHandler{
		p:      p,
		box:    "box-1",
		egress: EgressPolicy{Mode: EgressAllowlist, Domains: []string{"proxy.golang.org"}},
	}

	// Disallowed host -> 403 Forbidden
	req := httptest.NewRequest(http.MethodConnect, "https://evil.example:443", nil)
	req.Host = "evil.example:443"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disallowed CONNECT status = %d, want 403 (body=%q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "allowlist") {
		t.Fatalf("expected allowlist error message, got %q", rec.Body.String())
	}

	// Raw IP -> 403 Forbidden
	reqIP := httptest.NewRequest(http.MethodConnect, "https://8.8.8.8:443", nil)
	reqIP.Host = "8.8.8.8:443"
	recIP := httptest.NewRecorder()
	h.ServeHTTP(recIP, reqIP)
	if recIP.Code != http.StatusForbidden {
		t.Fatalf("raw IP CONNECT status = %d, want 403", recIP.Code)
	}
}
