package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMCPOAuthDiscoveryRegisterRefreshRevoke(t *testing.T) {
	var sawResourceRefresh, sawRevoke bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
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
			})
		case "/oauth/register":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id": "dyn-client-1",
			})
		case "/oauth/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") == "refresh_token" {
				if r.Form.Get("resource") == srv.URL+"/mcp" {
					sawResourceRefresh = true
				}
				if r.Form.Get("refresh_token") == "revoked-rt" {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "new-at-1234567890",
					"refresh_token": "new-rt-1234567890",
					"expires_in":    3600,
				})
				return
			}
			if r.Form.Get("resource") != srv.URL+"/mcp" {
				t.Errorf("token exchange missing resource param: %v", r.Form)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-1234567890",
				"refresh_token": "rt-1234567890",
				"expires_in":    600,
			})
		case "/oauth/revoke":
			sawRevoke = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	prm, asm, err := DiscoverMCPMetadata(ctx, srv.Client(), srv.URL+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if prm.Resource != srv.URL+"/mcp" || asm.RegistrationEndpoint == "" {
		t.Fatalf("unexpected metadata: prm=%+v asm=%+v", prm, asm)
	}
	reg, err := RegisterOAuthClient(ctx, srv.Client(), asm.RegistrationEndpoint, "http://127.0.0.1:49152/callback")
	if err != nil || reg.ClientID != "dyn-client-1" {
		t.Fatalf("register: reg=%+v err=%v", reg, err)
	}
	cfg := PKCEConfig{
		ClientID:    reg.ClientID,
		AuthURL:     asm.AuthorizationEndpoint,
		TokenURL:    asm.TokenEndpoint,
		RedirectURI: "http://127.0.0.1:49152/callback",
		Scope:       strings.Join(prm.ScopesSupported, " "),
		Resource:    prm.Resource,
		HTTPClient:  srv.Client(),
	}
	ps, err := StartPKCE(cfg)
	if err != nil {
		t.Fatal(err)
	}
	au, _ := url.Parse(ps.AuthorizeURL)
	if au.Query().Get("resource") != prm.Resource {
		t.Fatalf("authorize URL missing resource param: %s", ps.AuthorizeURL)
	}
	tok, err := ExchangePKCE(ctx, cfg, ps, "code-1")
	if err != nil || tok.AccessToken != "at-1234567890" {
		t.Fatalf("exchange: tok=%+v err=%v", tok, err)
	}
	refreshed, err := RefreshMCPToken(ctx, srv.Client(), asm.TokenEndpoint, tok.RefreshToken, reg.ClientID, "", "none", prm.Resource)
	if err != nil || refreshed.AccessToken != "new-at-1234567890" || !sawResourceRefresh {
		t.Fatalf("refresh: tok=%+v sawResource=%v err=%v", refreshed, sawResourceRefresh, err)
	}
	_, err = RefreshMCPToken(ctx, srv.Client(), asm.TokenEndpoint, "revoked-rt", reg.ClientID, "", "none", prm.Resource)
	if !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("expected ErrInvalidGrant, got %v", err)
	}
	if err := RevokeOAuthToken(ctx, srv.Client(), asm.RevocationEndpoint, refreshed.AccessToken, "access_token", reg.ClientID, "", "none"); err != nil || !sawRevoke {
		t.Fatalf("revoke: saw=%v err=%v", sawRevoke, err)
	}
}

// The console and the CLI send a browser to this address.
func TestMCPSignInPageMustBeHTTPS(t *testing.T) {
	for _, page := range []string{"javascript://localhost/%0aalert(1)", "file://localhost/etc/passwd", "http://example.com/authorize"} {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_servers":  []string{srv.URL},
				"authorization_endpoint": page,
				"token_endpoint":         srv.URL + "/token",
			})
		}))
		_, _, err := DiscoverMCPMetadata(t.Context(), srv.Client(), srv.URL+"/mcp")
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "authorization endpoint") {
			t.Errorf("%s: err = %v", page, err)
		}
	}
}
