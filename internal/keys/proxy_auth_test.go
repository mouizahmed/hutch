package keys

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGrantedProfileIsolation(t *testing.T) {
	for _, tc := range []struct {
		grants []string
		login  string
		want   bool
	}{
		{[]string{"work:*"}, "work:claude", true},
		{[]string{"work:*"}, "work:provider/openrouter", true},
		{[]string{"work:*"}, "default:claude", false},
		{[]string{"work:claude"}, "work:claude", true},
		{[]string{"work:claude"}, "work:gh", false},
		{[]string{"work:claude"}, "default:claude", false},
		// User-layer logins (MCP keys, gateways) go with the adapter in any profile.
		{[]string{"work:*"}, "claude", true},
		{[]string{"work:claude"}, "claude", true},
		{[]string{"work:gh"}, "claude", false},
		// A grant from before profiles reaches no profiled login.
		{[]string{"*"}, "default:claude", false},
		{[]string{"*"}, "claude", true},
		{[]string{"claude"}, "claude", true},
		{nil, "claude", false},
	} {
		if got := Granted(tc.grants, tc.login); got != tc.want {
			t.Errorf("Granted(%v, %q) = %v, want %v", tc.grants, tc.login, got, tc.want)
		}
	}
	if p := GrantProfile([]string{"work:claude", "work:gh"}); p != "work" {
		t.Fatalf("GrantProfile = %q", p)
	}
}

func TestUsageTapReaderJSONAndSSE(t *testing.T) {
	var tr usageTracker
	tr.recordRequest("box-a", "claude", false)
	// Anthropic SSE stream with cumulative output_tokens across chunks.
	sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":120,\"output_tokens\":1}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":45}}\n\n"
	tap := &usageTapReader{rc: io.NopCloser(strings.NewReader(sse)), box: "box-a", login: "claude", track: &tr}
	buf := make([]byte, 17) // tiny chunks to force boundary overlaps
	for {
		_, err := tap.Read(buf)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	tap.Close()

	// OpenAI JSON response.
	tr.recordRequest("box-b", "provider/openrouter", false)
	oai := `{"id":"chatcmpl-1","usage":{"prompt_tokens":200,"completion_tokens":80,"total_tokens":280}}`
	tap2 := &usageTapReader{rc: io.NopCloser(strings.NewReader(oai)), box: "box-b", login: "provider/openrouter", track: &tr}
	if _, err := io.ReadAll(tap2); err != nil {
		t.Fatal(err)
	}
	tap2.Close()

	snap := tr.snapshot()
	if len(snap) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(snap), snap)
	}
	if snap[0].Box != "box-a" || snap[0].Requests != 1 || snap[0].InputTokens != 120 || snap[0].OutputTokens != 45 {
		t.Fatalf("unexpected box-a usage: %+v", snap[0])
	}
	if snap[1].Box != "box-b" || snap[1].Requests != 1 || snap[1].InputTokens != 200 || snap[1].OutputTokens != 80 {
		t.Fatalf("unexpected box-b usage: %+v", snap[1])
	}
}

func TestProactiveRefreshAndRevocation(t *testing.T) {
	var mu sync.Mutex
	mode := "ok"
	var gotClientID, gotClientSecret string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		gotClientID = r.FormValue("client_id")
		gotClientSecret = r.FormValue("client_secret")
		mu.Lock()
		m := mode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if m == "revoked" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "real-rt-1" {
			http.Error(w, "bad token", 400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "real-at-2",
			"refresh_token": "real-rt-2",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	var stored []Change
	var storedExp time.Time
	var revokedLogin string
	p := NewProxy()
	defer p.Shutdown()
	p.Refreshed = func(_ context.Context, login string, changes []Change, expiresAt time.Time) error {
		stored = append(stored, changes...)
		storedExp = expiresAt
		return nil
	}
	p.Revoked = func(login string) {
		revokedLogin = login
	}
	cert, key, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Set(Table{
		CACert: cert,
		CAKey:  key,
		Logins: []Login{{
			Name:     "claude",
			Adapter:  "claude",
			Hosts:    []string{"127.0.0.1"},
			TokenURL: srv.URL + "/oauth/token",
			Secrets: []Secret{
				{Key: Norm("access_token"), Real: "real-at-1", Placeholders: []string{"ph-at-1"}},
				{Key: Norm("refresh_token"), Real: "real-rt-1", Placeholders: []string{"ph-rt-1"}},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	exp, err := p.ProactiveRefresh(context.Background(), "claude", "cid-1", "csec-1", srv.Client().Transport)
	if err != nil {
		t.Fatalf("ProactiveRefresh: %v", err)
	}
	if gotClientID != "cid-1" || gotClientSecret != "csec-1" {
		t.Fatalf("client credentials = (%q, %q), want (cid-1, csec-1)", gotClientID, gotClientSecret)
	}
	if exp.Before(time.Now().Add(30 * time.Minute)) {
		t.Fatalf("unexpected expiry: %v", exp)
	}
	if !storedExp.Equal(exp) {
		t.Fatalf("stored expiry = %v, want %v", storedExp, exp)
	}
	if len(stored) != 2 {
		t.Fatalf("expected 2 stored changes, got %+v", stored)
	}

	// Revocation path triggers p.Revoked.
	mu.Lock()
	mode = "revoked"
	mu.Unlock()
	if _, err := p.ProactiveRefresh(context.Background(), "claude", "cid-1", "csec-1", srv.Client().Transport); err == nil {
		t.Fatal("expected error on revoked refresh")
	}
	if revokedLogin != "claude" {
		t.Fatalf("expected revoked callback for claude, got %q", revokedLogin)
	}
}
