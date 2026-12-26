package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

func TestMCPOAuthLifecycleProfileCopyAndRevoke(t *testing.T) {
	var revokedServer atomic.Bool
	var invalidGrant atomic.Bool
	var atProvider atomic.Value
	atProvider.Store(func() {})
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srv.URL + "/mcp",
				"authorization_servers": []string{srv.URL + "/api/auth"},
				"scopes_supported":      []string{"track"},
			})
		case "/.well-known/oauth-authorization-server/api/auth":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 srv.URL + "/api/auth",
				"authorization_endpoint": srv.URL + "/oauth/authorize",
				"token_endpoint":         srv.URL + "/oauth/token",
				"registration_endpoint":  srv.URL + "/oauth/register",
				"revocation_endpoint":    srv.URL + "/oauth/revoke",
				"scopes_supported":       []string{"openid", "offline_access", "track"},
			})
		case "/oauth/register":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "cli-1"})
		case "/oauth/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") == "refresh_token" {
				atProvider.Load().(func())()
				if invalidGrant.Load() {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "mcp-at-refreshed-1234",
					"refresh_token": "mcp-rt-refreshed-1234",
					"expires_in":    1800,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "mcp-at-initial-123456",
				"refresh_token": "mcp-rt-initial-123456",
				"expires_in":    1800,
			})
		case "/oauth/revoke":
			revokedServer.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.authHTTPClient = srv.Client()
	ctx := context.Background()

	// Start and complete sign-in.
	start, err := s.startMCPOAuth(ctx, api.MCPOAuthStartParams{URL: srv.URL + "/mcp", Name: "track"})
	if err != nil {
		t.Fatal(err)
	}
	au, _ := url.Parse(start.AuthorizeURL)
	// The resource lists only "track"; offline_access is added for a refresh token.
	if got := au.Query().Get("scope"); got != "track offline_access" {
		t.Fatalf("scope = %q, want track offline_access", got)
	}
	cb := start.RedirectURI + "?code=abc&state=" + url.QueryEscape(au.Query().Get("state"))
	var entry api.MCPOAuthSignIn
	if err := s.completeMCPOAuthByID(ctx, start.SessionID, cb, &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Name != "track" || entry.Health != "valid" {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	// Signing in also shares the server, so agents in boxes list it.
	if shared, err := s.sharedMCPRecord("default", "track"); err != nil || shared == nil || shared.URL != srv.URL+"/mcp" {
		t.Fatalf("sign-in didn't share the server: %+v, %v", shared, err)
	}

	// The proxy table carries the access token only: hutchd refreshes.
	tbl, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, l := range tbl.Logins {
		if l.Name == "default:mcp/track" {
			found = true
			if !l.Inject || !l.ExactHost {
				t.Fatalf("expected Inject and ExactHost on %+v", l)
			}
		}
	}
	if !found {
		t.Fatal("default:mcp/track missing from keysTable")
	}
	for _, l := range tbl.Logins {
		for _, sec := range l.Secrets {
			if l.Inject && sec.Key == keys.Norm("refresh_token") {
				t.Fatal("proxy table must not include MCP refresh_token")
			}
		}
	}

	// Copying a profile must NOT copy MCP sign-ins.
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "copy", CopyFrom: "default"}); err != nil {
		t.Fatal(err)
	}
	copied, err := s.mcpOAuthSignIns("copy")
	if err != nil || len(copied) != 0 {
		t.Fatalf("copied profile should have no MCP sign-ins, got %+v err=%v", copied, err)
	}

	// Refresh succeeds and updates access token.
	newTok, err := s.refreshMCPOAuth(ctx, "default:mcp/track")
	if err != nil || newTok != "mcp-at-refreshed-1234" {
		t.Fatalf("refresh: tok=%q err=%v", newTok, err)
	}

	// A rotated token that can't be saved is used, kept and saved again (HUTCH-384).
	stored := func() string {
		secs, err := s.mcpOAuthSecrets("default", "track")
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(secs)
	}
	if err := s.store.putLayerParts(map[string][]byte{mcpOAuthKeysPart("default", "track"): []byte(`[{"key":"refreshtoken","real":"mcp-rt-old"}]`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.writeDB.Exec(`CREATE TRIGGER fail_refresh BEFORE UPDATE ON user_layer BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if tok, err := s.refreshMCPOAuth(ctx, "default:mcp/track"); err != nil || tok != "mcp-at-refreshed-1234" {
		t.Fatalf("a refresh that can't be saved: tok=%q err=%v", tok, err)
	}
	if got := stored(); !strings.Contains(got, "mcp-rt-old") {
		t.Fatalf("saved although it couldn't be: %s", got)
	}
	// Until then the next refresh gets it, without asking the provider with a
	// token it ended, and a handover would lose it.
	invalidGrant.Store(true)
	if tok, err := s.refreshMCPOAuth(ctx, "default:mcp/track"); err != nil || tok != "mcp-at-refreshed-1234" {
		t.Fatalf("a refresh after one that wasn't saved: tok=%q err=%v", tok, err)
	}
	invalidGrant.Store(false)
	if err := s.saveMCPRefreshes(ctx); err == nil {
		t.Fatal("a handover would lose the token")
	}
	if _, err := s.store.writeDB.Exec(`DROP TRIGGER fail_refresh`); err != nil {
		t.Fatal(err)
	}
	// Whatever its profile is called by now.
	for _, to := range [][2]string{{"default", "moved"}, {"moved", "default"}} {
		if _, err := s.updateProfile(ctx, api.ProfileParams{Name: to[0], Rename: to[1]}); err != nil {
			t.Fatal(err)
		}
		if err := s.saveMCPRefreshes(ctx); err != nil {
			t.Fatal(err)
		}
		secs, err := s.mcpOAuthSecrets(to[1], "track")
		if err != nil || secretReal(secs, "refresh_token") != "mcp-rt-refreshed-1234" {
			t.Fatalf("in %s: %v, %v", to[1], secs, err)
		}
		if rec, err := s.mcpOAuthRecord(to[1], "track"); err != nil || rec == nil || rec.TokenURL == "" || rec.ClientID == "" || rec.Profile != to[1] {
			t.Fatalf("a rename to %s left the sign-in %+v, %v", to[1], rec, err)
		}
	}

	// A caller that gives up doesn't lose a token the provider has rotated.
	gone, giveUp := context.WithCancel(ctx)
	atProvider.Store(func() { giveUp(); time.Sleep(50 * time.Millisecond) })
	if tok, err := s.refreshMCPOAuth(gone, "default:mcp/track"); err != nil || tok != "mcp-at-refreshed-1234" {
		t.Fatalf("a refresh whose caller gave up: tok=%q err=%v", tok, err)
	}
	atProvider.Store(func() {})

	// Signed out while a token waits to be saved: it stays signed out.
	if err := s.store.putLayerParts(map[string][]byte{mcpOAuthKeysPart("default", "gone"): []byte(`[{"key":"refreshtoken","real":"mcp-rt-old"}]`),
		mcpOAuthRecordPart("default", "gone"): []byte(`{"name":"gone","profile":"default","token_url":"` + srv.URL + `/oauth/token"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.writeDB.Exec(`CREATE TRIGGER fail_refresh BEFORE UPDATE ON user_layer BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.refreshMCPOAuth(ctx, "default:mcp/gone"); err != nil {
		t.Fatal(err)
	}
	if err := s.logoutMCPOAuth(ctx, "default", "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.writeDB.Exec(`DROP TRIGGER fail_refresh`); err != nil {
		t.Fatal(err)
	}
	if err := s.saveMCPRefreshes(ctx); err != nil || len(s.mcpUnsaved) != 0 {
		t.Fatalf("a signed-out login still waits to be saved: %v", err)
	}
	if secs, err := s.mcpOAuthSecrets("default", "gone"); err != nil || len(secs) != 0 {
		t.Fatalf("signed out, then saved again: %v %v", secs, err)
	}

	// Revocation (invalid_grant) stops injection and reports revoked in doctor & list.
	invalidGrant.Store(true)
	if _, err := s.refreshMCPOAuth(ctx, "default:mcp/track"); err == nil {
		t.Fatal("expected invalid_grant error")
	}
	list, err := s.mcpOAuthSignIns("default")
	if err != nil || len(list) != 1 || list[0].Health != "revoked" {
		t.Fatalf("expected revoked status, got %+v err=%v", list, err)
	}
	tbl, err = s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range tbl.Logins {
		if l.Name == "default:mcp/track" {
			t.Fatal("revoked MCP sign-in must not be in keysTable")
		}
	}

	// doctor flags revoked MCP sign-in and old in-box mcpOAuth cache.
	filesData, _ := json.Marshal(map[string][]guestproto.File{
		"claude": {{Path: "~/.claude/.credentials.json", Data: []byte(`{"mcpOAuth":{"track":{}}}`)}},
	})
	_ = s.store.putLayerParts(map[string][]byte{
		"config":      []byte(`{}`),
		userFilesPart: filesData,
	})
	checks := s.doctorUser("claude")
	var sawRevoked, sawCache bool
	for _, c := range checks {
		if c.Name == "MCP sign-in track" && c.Status == "fail" && strings.Contains(c.Detail, "sign in again") {
			sawRevoked = true
		}
		if strings.HasPrefix(c.Name, "MCP OAuth cache ") && c.Status == "warn" {
			sawCache = true
		}
	}
	if !sawRevoked || !sawCache {
		t.Fatalf("doctor checks missing revoked=%v cache=%v: %+v", sawRevoked, sawCache, checks)
	}

	// Sign-out calls revocation endpoint and removes stored sign-in.
	if err := s.logoutMCPOAuth(ctx, "default", "track"); err != nil {
		t.Fatal(err)
	}
	if !revokedServer.Load() {
		t.Fatal("expected revocation endpoint to be called")
	}
	list, err = s.mcpOAuthSignIns("default")
	if err != nil || len(list) != 0 {
		t.Fatalf("expected empty list after logout, got %+v err=%v", list, err)
	}
}

func TestMCPRedirectAllowed(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://hutch-a.ts.net/v1/mcp/oauth/start", nil)
	req.Host = "hutch-a.ts.net"
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://hutch-a.ts.net")

	cases := []struct {
		uri  string
		want bool
	}{
		{"", true},
		{"http://127.0.0.1:49152/callback", true},
		{"http://localhost:5199/mcp/callback", true},
		{"http://[::1]:8080/callback", true},
		{"https://hutch-a.ts.net/mcp/callback", true},
		{"http://hutch-a.ts.net/mcp/callback", false},
		{"https://evil.example/mcp/callback", false},
		{"https://user@hutch-a.ts.net/mcp/callback", false},
		{"javascript:alert(1)", false},
	}
	for _, tc := range cases {
		if got := mcpRedirectAllowed(req, tc.uri); got != tc.want {
			t.Errorf("mcpRedirectAllowed(%q) = %v, want %v", tc.uri, got, tc.want)
		}
	}
}

// A server that refuses the console's redirect at registration gets the
// loopback one instead, which the console finishes by paste-back.
func TestMCPOAuthStartFallsBackToLoopbackRedirect(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL}})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token", "registration_endpoint": srv.URL + "/register"})
		case "/register":
			var body struct {
				RedirectURIs []string `json:"redirect_uris"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.RedirectURIs) != 1 || !strings.HasPrefix(body.RedirectURIs[0], "http://127.0.0.1:") {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_redirect_uri"})
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "loopback-only"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.authHTTPClient = srv.Client()
	start, err := s.startMCPOAuth(context.Background(), api.MCPOAuthStartParams{URL: srv.URL + "/mcp", Name: "strict", RedirectURI: "https://hutch.example.ts.net/mcp/callback"})
	if err != nil {
		t.Fatal(err)
	}
	if start.RedirectURI != defaultMCPRedir {
		t.Fatalf("redirect = %q, want the loopback fallback %q", start.RedirectURI, defaultMCPRedir)
	}
}
