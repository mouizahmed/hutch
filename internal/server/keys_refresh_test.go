package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

func newRefreshStore(t *testing.T) (*Server, *store) {
	t.Helper()
	st, err := openStore(filepath.Join(t.TempDir(), "refresh.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	s := &Server{store: st}
	files, _ := json.Marshal([]guestproto.File{{Path: "~/.codex/auth.json", Data: []byte(`{"tokens":{"access_token":"access-a","refresh_token":"refresh-a"}}`)}})
	if _, _, err := st.putLayerPart(loginFilesPart(defaultProfile, "codex"), 0, files); err != nil {
		t.Fatal(err)
	}
	if err := s.putLoginSecrets(defaultProfile, "codex", []keys.Secret{
		{Key: "accesstoken", Real: "access-a", Placeholders: []string{"access-ph"}},
		{Key: "refreshtoken", Real: "refresh-a", Placeholders: []string{"refresh-ph"}},
	}); err != nil {
		t.Fatal(err)
	}
	return s, st
}

func TestRefreshStoreAtomicAndReplayable(t *testing.T) {
	s, st := newRefreshStore(t)
	files, err := st.layerPart(loginFilesPart(defaultProfile, "codex"))
	if err != nil {
		t.Fatal(err)
	}
	oldUpdated := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	oldMeta, _ := json.Marshal(authMeta{
		ExpiresAt: time.Now().Add(time.Hour).UTC().Truncate(time.Second),
		ClientID:  "client-made-up",
		Flow:      agents.OAuthDevice,
		Account:   "ada@example.com",
		Updated:   oldUpdated,
	})
	if _, _, err := st.putLayerPart(accountMetaPart(defaultProfile, "codex", primaryAccount), 0, oldMeta); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().Add(15 * time.Minute).UTC().Truncate(time.Second)
	p := api.KeysRefreshedParams{Adapter: "default:codex", Changes: []keys.Change{
		{Key: "accesstoken", Old: "access-a", New: "access-b", Placeholder: "access-ph"},
		{Key: "refreshtoken", Old: "refresh-a", New: "refresh-b", Placeholder: "refresh-ph"},
	}, ExpiresAt: expiresAt}
	if _, err := st.writeDB.Exec(`CREATE TRIGGER fail_refresh BEFORE UPDATE ON user_layer WHEN NEW.part = '` + loginKeysPart(defaultProfile, "codex") + `' BEGIN SELECT RAISE(ABORT, 'synthetic interrupted write'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.storeRefresh(&p); err == nil {
		t.Fatal("injected write failure was ignored")
	}
	unchanged, err := st.layerPart(loginFilesPart(defaultProfile, "codex"))
	if err != nil || unchanged.version != 1 || !bytes.Equal(unchanged.content, files.content) {
		t.Fatalf("failed refresh partially changed stored credentials: version=%d err=%v", unchanged.version, err)
	}
	unchangedKeys, err := st.layerPart(loginKeysPart(defaultProfile, "codex"))
	if err != nil || unchangedKeys.version != 1 {
		t.Fatalf("failed refresh partially changed stored keys: version=%d err=%v", unchangedKeys.version, err)
	}
	unchangedMeta, err := st.layerPart(accountMetaPart(defaultProfile, "codex", primaryAccount))
	if err != nil || unchangedMeta.version != 1 || !bytes.Equal(unchangedMeta.content, oldMeta) {
		t.Fatalf("failed refresh partially changed stored expiry: version=%d err=%v", unchangedMeta.version, err)
	}
	if _, err := st.writeDB.Exec(`DROP TRIGGER fail_refresh`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.storeRefresh(&p); err != nil {
			t.Fatal(err)
		}
	}
	secrets, err := s.loginSecrets(defaultProfile, "codex")
	if err != nil || len(secrets) != 2 {
		t.Fatalf("replayed store duplicated secrets: %v err=%v", secrets, err)
	}
	stored, err := st.layerPart(loginFilesPart(defaultProfile, "codex"))
	if err != nil || bytes.Contains(stored.content, []byte("access-a")) || bytes.Contains(stored.content, []byte("refresh-a")) {
		t.Fatal("successful refresh left the old login in the credential files")
	}
	meta, err := s.authMeta(defaultProfile, "codex")
	if err != nil || !meta.ExpiresAt.Equal(expiresAt) || meta.ClientID != "client-made-up" ||
		meta.Flow != agents.OAuthDevice || meta.Account != "ada@example.com" || !meta.Updated.After(oldUpdated) {
		t.Fatalf("stored meta after refresh = %+v, err=%v; want expiry %v and preserved fields", meta, err, expiresAt)
	}
	for name, part := range map[string]string{
		"files": loginFilesPart(defaultProfile, "codex"),
		"keys":  loginKeysPart(defaultProfile, "codex"),
		"meta":  accountMetaPart(defaultProfile, "codex", primaryAccount),
	} {
		p, err := st.layerPart(part)
		if err != nil || p.version != stored.version {
			t.Fatalf("%s version = %d, err=%v; want all three parts written together at version %d", name, p.version, err, stored.version)
		}
	}
}

func TestRefreshClearsStaleExpiryWithoutExpiresIn(t *testing.T) {
	s, st := newRefreshStore(t)
	oldMeta, _ := json.Marshal(authMeta{
		ExpiresAt: time.Now().Add(time.Hour).UTC().Truncate(time.Second),
		ClientID:  "client-made-up",
		Account:   "ada@example.com",
	})
	if _, _, err := st.putLayerPart(accountMetaPart(defaultProfile, "codex", primaryAccount), 0, oldMeta); err != nil {
		t.Fatal(err)
	}
	p := api.KeysRefreshedParams{Adapter: "default:codex", Changes: []keys.Change{
		{Key: "accesstoken", Old: "access-a", New: "access-b", Placeholder: "access-ph"},
		{Key: "refreshtoken", Old: "refresh-a", New: "refresh-b", Placeholder: "refresh-ph"},
	}}
	if err := s.storeRefresh(&p); err != nil {
		t.Fatal(err)
	}
	meta, err := s.authMeta(defaultProfile, "codex")
	if err != nil || !meta.ExpiresAt.IsZero() || meta.ClientID != "client-made-up" || meta.Account != "ada@example.com" {
		t.Fatalf("refresh without expires_in stored meta = %+v, err=%v; want cleared expiry with other fields kept", meta, err)
	}
}

// Signing in again during a refresh leaves the new login's tokens and expiry.
func TestRefreshOfReplacedLoginKeepsExpiry(t *testing.T) {
	s, st := newRefreshStore(t)
	newExp := time.Now().Add(8 * time.Hour).UTC().Truncate(time.Second)
	meta, _ := json.Marshal(authMeta{ExpiresAt: newExp, Account: "ada@example.com"})
	if _, _, err := st.putLayerPart(accountMetaPart(defaultProfile, "codex", primaryAccount), 0, meta); err != nil {
		t.Fatal(err)
	}
	if err := s.storeRefresh(&api.KeysRefreshedParams{Adapter: "default:codex", Changes: []keys.Change{
		{Key: "accesstoken", Old: "access-old", New: "access-old-2", Placeholder: "access-ph"},
		{Key: "refreshtoken", Old: "refresh-old", New: "refresh-old-2", Placeholder: "refresh-ph"},
	}, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	secrets, err := s.loginSecrets(defaultProfile, "codex")
	if err != nil {
		t.Fatal(err)
	}
	for _, sec := range secrets {
		if sec.Real != "access-a" && sec.Real != "refresh-a" {
			t.Errorf("the old login's refresh replaced %s with %q", sec.Key, sec.Real)
		}
	}
	if got, err := s.authMeta(defaultProfile, "codex"); err != nil || !got.ExpiresAt.Equal(newExp) {
		t.Errorf("expiry = %v, err=%v; want the new login's, %v", got.ExpiresAt, err, newExp)
	}
}

// Google's refresh answer carries an id_token that the login keeps but the
// proxy's copy of it leaves out, so after a restart the proxy reports it with no
// old value. The refresh is still the current login's, and its expiry is kept.
func TestRefreshWithUntrackedTokenKeepsExpiry(t *testing.T) {
	s, st := newRefreshStore(t)
	secrets, err := s.loginSecrets(defaultProfile, "codex")
	if err != nil {
		t.Fatal(err)
	}
	secrets = append(secrets, keys.Secret{Key: "idtoken", Real: "id-a", Placeholders: []string{"id-ph-a"}})
	data, _ := json.Marshal(secrets)
	if _, _, err := st.putLayerPart(loginKeysPart(defaultProfile, "codex"), -1, data); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if err := s.storeRefresh(&api.KeysRefreshedParams{Adapter: "default:codex", Changes: []keys.Change{
		{Key: "accesstoken", Old: "access-a", New: "access-b", Placeholder: "access-ph"},
		{Key: "idtoken", New: "id-b", Placeholder: "id-ph-b"},
	}, ExpiresAt: expiresAt}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.authMeta(defaultProfile, "codex"); err != nil || !got.ExpiresAt.Equal(expiresAt) {
		t.Errorf("expiry = %v, err=%v; want %v", got.ExpiresAt, err, expiresAt)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAgyRefreshUpdatesBoxLoginExpiry(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	sess := &oauthSession{adapter: "agy", profile: defaultProfile, flow: agents.OAuthPKCE}
	if _, err := s.storeHostOAuthToken(ctx, sess, &auth.Token{
		AccessToken: "access-one-made-up", RefreshToken: "refresh-one-made-up",
		IDToken:   fakeJWT(map[string]any{"email": "ada@example.com"}),
		ExpiresAt: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(bytes.NewBufferString(`{"access_token":"access-two-made-up","expires_in":1800}`)), Request: r}, nil
	})
	exp, err := s.keyProxy.ProactiveRefresh(ctx, "default:agy", "", "", transport)
	if err != nil || exp.IsZero() {
		t.Fatalf("refresh returned expiry %v, err=%v", exp, err)
	}
	files, err := s.boxFiles([]string{"default:agy"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Path != "~/.gemini/antigravity-cli/antigravity-oauth-token" {
			continue
		}
		var doc struct {
			AuthMethod string `json:"auth_method"`
			Email      string `json:"id_token_email"`
			Token      struct {
				Expiry    time.Time `json:"expiry"`
				ExpiresIn int       `json:"expires_in"`
			} `json:"token"`
		}
		if err := json.Unmarshal(f.Data, &doc); err != nil {
			t.Fatal(err)
		}
		if !doc.Token.Expiry.Equal(exp) || doc.Token.ExpiresIn < 1790 || doc.Token.ExpiresIn > 1800 {
			t.Errorf("box token expiry = %v, expires_in = %d, want %v and about 1800s", doc.Token.Expiry, doc.Token.ExpiresIn, exp)
		}
		if doc.AuthMethod != "consumer" || doc.Email != "ada@example.com" {
			t.Error("refresh lost agy's auth method or account email")
		}
		return
	}
	t.Fatal("agy's token file is missing from the box files")
}

// A refresh reported to the server by the proxy updates the stored expiry from
// expires_in, and clears a stale expiry when the provider sends none.
func TestProxyRefreshStoresAndClearsExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		wantExp  bool
	}{
		{"with expires_in", `{"access_token":"access-two-made-up","refresh_token":"refresh-two-made-up","expires_in":1800}`, true},
		{"without expires_in", `{"access_token":"access-two-made-up","refresh_token":"refresh-two-made-up"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			ctx := t.Context()
			idToken := fakeJWT(map[string]any{"email": "ada@example.com", "exp": time.Now().Add(time.Hour).Unix()})
			oldExp := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
			sess := &oauthSession{adapter: "codex", profile: defaultProfile, flow: agents.OAuthDevice,
				deviceCfg: auth.DeviceConfig{ClientID: "client-made-up"}}
			if _, err := s.storeHostOAuthToken(ctx, sess, &auth.Token{
				AccessToken: "access-one-made-up", RefreshToken: "refresh-one-made-up", IDToken: idToken, ExpiresAt: oldExp,
			}); err != nil {
				t.Fatal(err)
			}
			before, err := s.authMeta(defaultProfile, "codex")
			if err != nil || before.ClientID != "client-made-up" || !before.ExpiresAt.Equal(oldExp) {
				t.Fatalf("initial meta = %+v, err=%v", before, err)
			}
			transport := rtFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK",
					Header: http.Header{"Content-Type": {"application/json"}},
					Body:   io.NopCloser(bytes.NewReader([]byte(tc.response))), Request: r}, nil
			})
			exp, err := s.keyProxy.ProactiveRefresh(ctx, "default:codex", before.ClientID, before.ClientSecret, transport)
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			after, err := s.authMeta(defaultProfile, "codex")
			if err != nil {
				t.Fatal(err)
			}
			if after.ClientID != before.ClientID || after.ClientSecret != before.ClientSecret ||
				after.Flow != before.Flow || after.Account != before.Account {
				t.Fatalf("refresh lost meta fields: before %+v, after %+v", before, after)
			}
			if tc.wantExp {
				if left := time.Until(exp); exp.IsZero() || left < 29*time.Minute || left > 31*time.Minute {
					t.Fatalf("refresh expiry = %v (%s from now), want about 30m", exp, left)
				}
				if !after.ExpiresAt.Equal(exp) {
					t.Fatalf("stored expiry = %v, want %v", after.ExpiresAt, exp)
				}
			} else {
				if !exp.IsZero() {
					t.Fatalf("refresh without expires_in returned expiry %v", exp)
				}
				if !after.ExpiresAt.IsZero() {
					t.Fatalf("refresh without expires_in left stored expiry %v", after.ExpiresAt)
				}
			}
			secrets, err := s.loginSecrets(defaultProfile, "codex")
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]string{}
			for _, sec := range secrets {
				found[sec.Key] = sec.Real
			}
			if found[keys.Norm("access_token")] != "access-two-made-up" || found[keys.Norm("refresh_token")] != "refresh-two-made-up" {
				t.Fatalf("stored secrets after refresh = %+v", found)
			}
		})
	}
}
