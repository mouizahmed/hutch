package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeviceFlowPendingSlowDownAndSuccess(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/device":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if r.FormValue("client_id") != "cid" || r.FormValue("scope") != "repo" {
				http.Error(w, "bad form", 400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-code-1",
				"user_code":        "ABCD-1234",
				"verification_uri": "https://example.test/activate",
				"expires_in":       60,
				"interval":         1,
			})
		case "/token":
			n := polls.Add(1)
			switch n {
			case 1:
				json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
			case 2:
				json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "gho_real_token_123456",
					"refresh_token": "ghr_refresh_123456",
					"token_type":    "bearer",
					"expires_in":    3600,
				})
			}
		}
	}))
	defer srv.Close()

	cfg := DeviceConfig{
		ClientID:   "cid",
		DeviceURL:  srv.URL + "/device",
		TokenURL:   srv.URL + "/token",
		Scope:      "repo",
		HTTPClient: srv.Client(),
	}
	sess, err := StartDevice(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartDevice: %v", err)
	}
	if sess.UserCode != "ABCD-1234" || sess.VerificationURI != "https://example.test/activate" {
		t.Fatalf("unexpected device session: %+v", sess)
	}
	sess.Interval = 10 * time.Millisecond
	tok, err := PollDevice(context.Background(), cfg, sess)
	if err != nil {
		t.Fatalf("PollDevice: %v", err)
	}
	if tok.AccessToken != "gho_real_token_123456" || tok.RefreshToken != "ghr_refresh_123456" || tok.ExpiresAt.IsZero() {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if polls.Load() != 2 {
		t.Fatalf("expected 2 polls, got %d", polls.Load())
	}
}

func TestDeviceFlowDenied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"error": "access_denied"})
	}))
	defer srv.Close()
	_, err := PollDevice(context.Background(), DeviceConfig{
		ClientID: "cid", TokenURL: srv.URL, HTTPClient: srv.Client(),
	}, &DeviceSession{DeviceCode: "d", Interval: time.Millisecond, ExpiresAt: time.Now().Add(time.Minute)})
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("expected access_denied error, got %v", err)
	}
}

func TestPKCEFlowAndStateValidation(t *testing.T) {
	var gotVerifier, gotCode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		gotVerifier = r.FormValue("code_verifier")
		gotCode = r.FormValue("code")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "at_pkce_secret",
			"refresh_token": "rt_pkce_secret",
			"expires_in":    1800,
		})
	}))
	defer srv.Close()

	cfg := PKCEConfig{
		ClientID:    "cid",
		AuthURL:     "https://auth.example.test/authorize",
		TokenURL:    srv.URL + "/token",
		RedirectURI: "http://127.0.0.1:8888/callback",
		Scope:       "openid profile",
		HTTPClient:  srv.Client(),
	}
	sess, err := StartPKCE(cfg)
	if err != nil {
		t.Fatalf("StartPKCE: %v", err)
	}
	// Verify S256 challenge matches verifier.
	sum := sha256.Sum256([]byte(sess.Verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); sess.Challenge != want {
		t.Fatalf("challenge mismatch: got %q want %q", sess.Challenge, want)
	}
	// Verify authorize URL contains challenge and state.
	au, err := url.Parse(sess.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	if au.Query().Get("state") != sess.State || au.Query().Get("code_challenge") != sess.Challenge {
		t.Fatalf("bad authorize URL: %s", sess.AuthorizeURL)
	}
	// Reject wrong state.
	if _, err := ParseCallbackURL("http://127.0.0.1:8888/callback?code=abc&state=wrong", sess.State); err == nil {
		t.Fatal("expected state mismatch error")
	}
	// Accept valid callback URL.
	code, err := ParseCallbackURL("http://127.0.0.1:8888/callback?code=authcode123&state="+sess.State, sess.State)
	if err != nil || code != "authcode123" {
		t.Fatalf("ParseCallbackURL: %q, %v", code, err)
	}
	// Accept bare code#state form.
	code2, err := ParseCallbackURL("authcode456#"+sess.State, sess.State)
	if err != nil || code2 != "authcode456" {
		t.Fatalf("ParseCallbackURL bare: %q, %v", code2, err)
	}
	tok, err := ExchangePKCE(context.Background(), cfg, sess, code)
	if err != nil {
		t.Fatalf("ExchangePKCE: %v", err)
	}
	if gotCode != "authcode123" || gotVerifier != sess.Verifier || tok.AccessToken != "at_pkce_secret" {
		t.Fatalf("unexpected exchange: code=%q tok=%+v", gotCode, tok)
	}
}

func TestJWTExpiryAndHealth(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	payload, _ := json.Marshal(map[string]any{"exp": now.Add(5 * time.Minute).Unix()})
	jwt := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." +
		base64.RawURLEncoding.EncodeToString(payload) + ".sig123456"
	exp, ok := JWTExpiry(jwt)
	if !ok || !exp.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("JWTExpiry: got %v, %v", exp, ok)
	}
	if h := EvaluateHealth("oauth", exp, false, now, 10*time.Minute); h != HealthExpiring {
		t.Fatalf("want expiring, got %s", h)
	}
	if h := EvaluateHealth("oauth", now.Add(-time.Second), false, now, 10*time.Minute); h != HealthExpired {
		t.Fatalf("want expired, got %s", h)
	}
	if h := EvaluateHealth("oauth", exp, true, now, 10*time.Minute); h != HealthRevoked {
		t.Fatalf("want revoked, got %s", h)
	}
	if h := EvaluateHealth("api_key", time.Time{}, false, now, 10*time.Minute); h != HealthAPIKey {
		t.Fatalf("want api_key, got %s", h)
	}
}

func TestValidateRedirectLoopback(t *testing.T) {
	port, uri, host, err := ValidateRedirectLoopback("http://localhost:1455/auth/callback?code=abc&state=xyz")
	if err != nil || port != 1455 || uri != "/auth/callback?code=abc&state=xyz" || host != "localhost:1455" {
		t.Fatalf("valid loopback failed: %d %q %q %v", port, uri, host, err)
	}
	for _, bad := range []string{
		"https://localhost:1455/cb",
		"http://evil.example:1455/cb",
		"http://169.254.169.254:80/latest/meta-data/",
		"http://localhost/cb",
		"http://localhost:99999/cb",
		"http://localhost:1455/cb\r\nX-Injected: 1",
	} {
		if _, _, _, err := ValidateRedirectLoopback(bad); err == nil {
			t.Errorf("expected rejection for %q", bad)
		}
	}
}
