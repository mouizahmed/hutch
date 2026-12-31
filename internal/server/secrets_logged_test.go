package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/keys"
)

// Secrets are used and made to fail, with a provider that says back
// what it was sent, and none shows in the log, an error, an event or a row of
// the database.
func TestSecretsAreNeverLogged(t *testing.T) {
	logs := &lockedBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// The refresh token ends with the rotating provider's only live one, so it
	// is refused.
	const (
		providerKey  = "planted-provider-key"
		envSecret    = "planted-env-file-password"
		webhookKey   = "planted-webhook-secret"
		refreshToken = "planted-refresh-token"
		clientSecret = "planted-client-secret"
		pushPath     = "planted-push-endpoint"
		signature    = "planted-presigned-signature"
		accessKey    = "PLANTEDACCESSKEY"
		bucketKey    = "planted-bucket-secret-key"
		passphrase   = "planted-recovery-passphrase"
		newPass      = "planted-second-passphrase"
		wrongPass    = "planted-mistyped-passphrase"
		githubToken  = "planted-github-token"
		webCode      = "planted-web-login-code"
	)
	planted := []string{providerKey, envSecret, webhookKey, refreshToken, clientSecret, pushPath, signature, accessKey, bucketKey, passphrase, newPass, wrongPass, githubToken, webCode}

	echo := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusBadRequest)
		said, _ := json.Marshal(fmt.Sprint(r.Header, string(body)))
		fmt.Fprintf(w, `{"error":"invalid_client","error_description":%s}`, said)
	}))
	t.Cleanup(echo.Close)

	s := newTestServer(t)
	s.authHTTPClient = echo.Client()
	s.pushClient = &http.Client{Transport: rtErr{}}
	v1 := adminAPI(t, s)
	var seen []string
	call := func(method, path, body string, want int) {
		seen = append(seen, string(v1(method, path, body, want)))
	}
	failed := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("it was meant to fail")
		}
		seen = append(seen, err.Error())
		log.Print(err)
	}

	// A token that may not do this, and a login link opened twice.
	reader, err := s.createToken(api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	planted = append(planted, reader.Secret)
	s.webCodes = map[string]webCodeEntry{webCode: {expires: time.Now().Add(time.Minute)}}
	for _, req := range []*http.Request{
		httptest.NewRequest("GET", "http://localhost/v1/bucket", nil),
		httptest.NewRequest("POST", "http://localhost/v1/session", strings.NewReader(`{"code":"`+webCode+`"}`)),
		httptest.NewRequest("POST", "http://localhost/v1/session", strings.NewReader(`{"code":"`+webCode+`"}`)),
	} {
		req.Header.Set("Authorization", "Bearer "+reader.Secret)
		rec := httptest.NewRecorder()
		s.HTTPHandler().ServeHTTP(rec, req)
		seen = append(seen, rec.Body.String())
	}

	newFakeGitHub(t)
	call("POST", "/v1/github/accounts", `{"token":"`+githubToken+`"}`, http.StatusBadRequest)

	addProvider(t, s, api.ProviderAddParams{Name: "acme", BaseURL: echo.URL, Protocol: "openai", APIKey: providerKey})
	call("GET", "/v1/models?refresh=true", "", http.StatusOK)

	if _, err := s.store.addTestEnvironment("github.com/acme/demo", "demo"); err != nil {
		t.Fatal(err)
	}
	secretFile := "/v1/environments/demo/secrets/file"
	call("POST", secretFile, `{"path":".env","text":"`+envSecret+`"}`, http.StatusOK)
	call("POST", secretFile, `{"path":"../out","text":"`+envSecret+`"}`, http.StatusBadRequest)

	// The answer to adding it shows the secret, once, to who added it.
	v1("POST", "/v1/webhooks", `{"url":"`+echo.URL+`","secret":"`+webhookKey+`"}`, http.StatusCreated)
	hooks, err := s.store.webhooks()
	if err != nil || len(hooks) != 1 {
		t.Fatal(hooks, err)
	}
	call("POST", "/v1/webhooks/"+hooks[0].ID+"/test", "", http.StatusOK)

	rec, _ := json.Marshal(mcpOAuthRecord{Name: "x", Profile: "default", TokenURL: echo.URL, ClientID: "c", ClientSecret: clientSecret, AuthMethod: "client_secret_post"})
	secs, _ := json.Marshal([]keys.Secret{{Key: keys.Norm("access_token"), Real: "at"}, {Key: keys.Norm("refresh_token"), Real: refreshToken}})
	meta, _ := json.Marshal(authMeta{ExpiresAt: time.Now(), Updated: time.Now().Add(-time.Hour)})
	if err := s.store.putLayerParts(map[string][]byte{mcpOAuthRecordPart("default", "x"): rec, mcpOAuthKeysPart("default", "x"): secs, mcpOAuthMetaPart("default", "x"): meta}); err != nil {
		t.Fatal(err)
	}
	s.checkProactiveRefreshes(t.Context())
	if !strings.Contains(logs.String(), "proactive MCP refresh") {
		t.Fatalf("no refused refresh was logged: %s", logs.String())
	}

	sub := newPushBrowser(t).sub("https://push.example.com/"+pushPath, "phone")
	if _, err := s.pushSubscribe(sub); err != nil {
		t.Fatal(err)
	}
	s.pushAlert(pushMessage{Title: "t"})
	waitFor(t, "the failed push", func() bool { return strings.Contains(logs.String(), "push ") })
	call("POST", "/v1/notify/test", "", http.StatusOK)

	// What a worker does with a bucket URL it was lent.
	gone := httptest.NewServer(nil)
	gone.Close()
	urls := &bucket.URLs{Puts: map[string]string{"chunk": gone.URL + "/b/chunk?X-Amz-Signature=" + signature}}
	failed(urls.Put(t.Context(), "chunk", nil, false))

	fake := bucket.NewFakeS3()
	fake.Config = bucket.Config{Name: "backups", Region: "us-east-1", AccessKey: accessKey, SecretKey: bucketKey}
	s3 := httptest.NewServer(fake)
	t.Cleanup(s3.Close)
	setBucket := func(endpoint, pass string, want int) {
		cfg := fake.Config
		cfg.Endpoint = endpoint
		body, _ := json.Marshal(api.BucketSetParams{Bucket: cfg, Passphrase: pass})
		call("PUT", "/v1/bucket", string(body), want)
	}
	key := `{"access_key":"` + accessKey + `-2","secret_key":"` + bucketKey + `"}`
	setPass := func(method, path, pass string, want int) {
		call(method, path, `{"passphrase":"`+pass+`"}`, want)
	}
	setPass("PUT", "/v1/bucket/passphrase", newPass, http.StatusConflict)
	setPass("POST", "/v1/bucket/passphrase/check", wrongPass, http.StatusConflict)
	call("PUT", "/v1/bucket/key", key, http.StatusConflict)
	setBucket(echo.URL, passphrase, http.StatusBadRequest)
	fake.Config.Endpoint = s3.URL
	setBucket(s3.URL, passphrase, http.StatusOK)
	setBucket(s3.URL, passphrase, http.StatusConflict)
	call("PUT", "/v1/bucket/key", key, http.StatusBadRequest)
	fake.Keys = map[string]string{accessKey + "-2": bucketKey}
	call("PUT", "/v1/bucket/key", key, http.StatusOK)
	setPass("PUT", "/v1/bucket/passphrase", newPass, http.StatusOK)
	setPass("POST", "/v1/bucket/passphrase/check", newPass, http.StatusOK)
	setPass("POST", "/v1/bucket/passphrase/check", wrongPass, http.StatusOK)
	fake.Keys = map[string]string{}
	setPass("PUT", "/v1/bucket/passphrase", passphrase, http.StatusConflict)
	setPass("POST", "/v1/bucket/passphrase/check", passphrase, http.StatusInternalServerError)

	// Changing and disconnecting: refused, failed and done.
	fake.Keys = nil
	more := bucket.NewFakeS3()
	more.Config = fake.Config
	more.Config.Name = "more"
	other := httptest.NewServer(more)
	t.Cleanup(other.Close)
	change := func(endpoint, pass string, want int) {
		cfg := more.Config
		cfg.Endpoint = endpoint
		body, _ := json.Marshal(api.BucketSetParams{Bucket: cfg, Passphrase: pass, Replace: true})
		call("PUT", "/v1/bucket", string(body), want)
	}
	change(echo.URL, passphrase, http.StatusBadRequest)
	s.gate.beginHandover()
	change(other.URL, passphrase, http.StatusConflict)
	call("DELETE", "/v1/bucket", "", http.StatusConflict)
	s.gate.endHandover()
	change(other.URL, passphrase, http.StatusOK)
	call("DELETE", "/v1/bucket", "", http.StatusConflict)
	// As after the restart.
	s.switched.Store(nil)
	s.gate.endHandover()
	s.gate.setClosed(false)
	call("DELETE", "/v1/bucket", "", http.StatusOK)

	tables, err := queryAll(s.store.readDB, `SELECT name FROM sqlite_master WHERE type = 'table'`,
		func(r *sql.Rows) (name string, err error) { return name, r.Scan(&name) })
	if err != nil {
		t.Fatal(err)
	}
	var db strings.Builder
	for _, table := range tables {
		if _, err := queryAll(s.store.readDB, `SELECT * FROM `+table, func(r *sql.Rows) (struct{}, error) {
			columns, err := r.Columns()
			values := make([]any, len(columns))
			for i := range values {
				values[i] = new(sql.RawBytes)
			}
			if err == nil {
				err = r.Scan(values...)
			}
			for i, v := range values {
				fmt.Fprintf(&db, "%s.%s = %s\n", table, columns[i], *v.(*sql.RawBytes))
			}
			return struct{}{}, err
		}); err != nil {
			t.Fatal(err)
		}
	}

	for where, text := range map[string]string{"log": logs.String(), "answer": strings.Join(seen, "\n"), "database": db.String()} {
		for _, secret := range planted {
			if i := strings.Index(text, secret); i >= 0 {
				t.Errorf("%s in the %s: …%s…", secret, where, text[max(0, i-200):min(len(text), i+100)])
			}
		}
	}
}
