package server

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
)

func TestHTTPKeysIdentity(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := s.createToken(api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("github.com/test/environment-1", "alpha"); err != nil {
		t.Fatal(err)
	}
	projAdmin, err := s.createToken(api.TokenCreateParams{Name: "environment-admin", Environment: "github.com/test/environment-1", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	for _, tc := range []struct {
		name   string
		token  string
		status int
	}{
		{name: "unauthenticated", token: "", status: http.StatusUnauthorized},
		{name: "non-admin", token: reader.Secret, status: http.StatusForbidden},
		{name: "environment-scoped admin", token: projAdmin.Secret, status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/keys/identity", tc.token, nil)
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("GET /v1/keys/identity (%s) = %d, want %d", tc.name, resp.StatusCode, tc.status)
			}
		})
	}

	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/keys/identity", admin.Secret, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/keys/identity (admin) = %d", resp.StatusCode)
	}
	var got keys.PublicIdentity
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	rpcRes, err := s.keysIdentity(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := rpcRes.(keys.PublicIdentity)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GET /v1/keys/identity = %+v, want %+v", got, want)
	}
	if !strings.HasPrefix(got.Issuer, "urn:hutch:") || len(got.Keys) != 1 || got.Keys[0].Alg != "EdDSA" {
		t.Fatalf("unexpected public identity shape: %+v", got)
	}
}

func TestHTTPIdentityHostsConfigAndProxy(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "box-1", Environment: "environment-1", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	userDoc, err := s.store.config("user")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putConfig("user", userDoc.Version, "archive_after = \"14d\"\n"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Fetch public identity via HTTP so we can verify signed tokens against it.
	idResp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/keys/identity", admin.Secret, nil)
	defer idResp.Body.Close()
	if idResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/keys/identity = %d", idResp.StatusCode)
	}
	var pub keys.PublicIdentity
	if err := json.NewDecoder(idResp.Body).Decode(&pub); err != nil {
		t.Fatal(err)
	}

	// Read current user config, add identity_hosts while keeping archive_after.
	cfgResp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/config", admin.Secret, nil)
	defer cfgResp.Body.Close()
	if cfgResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/config = %d", cfgResp.StatusCode)
	}
	var cfgs api.Configs
	if err := json.NewDecoder(cfgResp.Body).Decode(&cfgs); err != nil {
		t.Fatal(err)
	}
	putResp := doHTTPJSON(t, http.MethodPut, ts.URL+"/v1/config", admin.Secret, api.ConfigPutParams{
		Name:        "user",
		BaseVersion: cfgs.User.Version,
		Content:     cfgs.User.Content + "\n[keys]\nidentity_hosts = [\"id.example.com\"]\n",
	})
	defer putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /v1/config = %d", putResp.StatusCode)
	}
	var updated api.ConfigDoc
	if err := json.NewDecoder(putResp.Body).Decode(&updated); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updated.Content, `archive_after = "14d"`) {
		t.Fatalf("unrelated user config key was lost: %q", updated.Content)
	}

	tb, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	if !tb.Identifies("box-1", "id.example.com") || !tb.Intercepts("id.example.com") {
		t.Fatalf("expected keysTable to identify and intercept id.example.com for box-1")
	}
	p := keys.NewProxy()
	if err := p.Set(tb); err != nil {
		t.Fatal(err)
	}
	tok, err := p.SignIdentity("box-1", "id.example.com")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok.Token, ".")
	if len(parts) != 3 {
		t.Fatalf("expected JWT, got %q", tok.Token)
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(pub.Keys[0].X)
	if err != nil {
		t.Fatal(err)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), []byte(parts[0]+"."+parts[1]), sigBytes) {
		t.Fatalf("token signature did not verify against GET /v1/keys/identity public key")
	}

	// Remove the host via PUT /v1/config and verify the proxy stops identifying it.
	rmResp := doHTTPJSON(t, http.MethodPut, ts.URL+"/v1/config", admin.Secret, api.ConfigPutParams{
		Name:        "user",
		BaseVersion: updated.Version,
		Content:     "archive_after = \"14d\"\n\n[keys]\nidentity_hosts = []\n",
	})
	defer rmResp.Body.Close()
	if rmResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /v1/config (remove) = %d", rmResp.StatusCode)
	}
	tb2, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	if tb2.Identifies("box-1", "id.example.com") || tb2.Intercepts("id.example.com") {
		t.Fatalf("expected keysTable to stop identifying id.example.com after removal")
	}
}
