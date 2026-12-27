package keys

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/klauspost/compress/zstd"
)

// A request can finish after another box rotated the login. Its old header
// values must still be removed from the response.
func TestResponseDuringRotation(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-release
		io.WriteString(w, r.Header.Get("Authorization"))
	}))
	defer upstream.Close()
	l := refreshLogin("")
	table := Table{Grants: map[string][]string{"box": {"agent"}}, Logins: []Login{l}}
	p, client := proxied(t, table, upstream, "auth.example")
	done := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "https://auth.example/", nil)
		req.Header.Set("Authorization", "Bearer at-hutch-access")
		resp, err := client.Do(req)
		if err != nil {
			done <- err.Error()
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		done <- string(data)
	}()
	<-arrived
	table.CACert, table.CAKey = p.table.CACert, p.table.CAKey
	table.Logins = []Login{refreshLogin("")}
	table.Logins[0].Secrets[0].Real = "at-REAL-rotated-access-value-0123456789"
	if err := p.Set(table); err != nil {
		t.Fatal(err)
	}
	close(release)
	if got := <-done; got != "Bearer at-hutch-access" {
		t.Errorf("response after rotation: %q", got)
	}
}

// Token fields are not the only places a provider can repeat values. Scrub
// successful refresh responses after learning the newly issued tokens too.
func TestRefreshResponseExtraFields(t *testing.T) {
	const nextAccess = "at-REAL-next-access-value-0123456789"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  nextAccess,
			"refresh_token": "rt-REAL-next-refresh-value-0123456789",
			"details":       map[string]string{"previous": realRefresh, "issued": nextAccess},
		})
	}))
	defer upstream.Close()
	p, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}},
		Logins: []Login{refreshLogin("https://auth.example/oauth/token")}}, upstream, "auth.example")
	p.Refreshed = func(context.Context, string, []Change, time.Time) error { return nil }
	r, _ := http.NewRequest(http.MethodPost, "https://auth.example/oauth/token", strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"rt-hutch-refresh"}`))
	r.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(data), "REAL") {
		t.Errorf("refresh exposed a real value: %d %s", resp.StatusCode, data)
	}
}

// A lost acknowledgement can resend a successful store. Retrying it, including
// after a later refresh, must never recreate an older secret or shadow its alias.
func TestApplyChangesReplay(t *testing.T) {
	first := Change{Key: "accesstoken", Old: "access-a", New: "access-b", Placeholder: "access-ph"}
	second := Change{Key: "accesstoken", Old: "access-b", New: "access-c", Placeholder: "access-ph"}
	secrets := []Secret{{Key: first.Key, Real: first.Old, Placeholders: []string{first.Placeholder}}}
	for _, c := range []Change{first, first, second, first, second} {
		secrets = ApplyChanges(secrets, []Change{c})
	}
	if len(secrets) != 1 || secrets[0].Real != second.New {
		t.Fatalf("refresh retries duplicated or regressed the secret: %+v", secrets)
	}
}

// Tables confirming multiple refreshes must clear the pending overlay. Applying
// that overlay to a confirmed table must not add old values back.
func TestPendingRepeatedRefreshes(t *testing.T) {
	p := NewProxy()
	cert, key, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	table := Table{CACert: cert, CAKey: key, Logins: []Login{refreshLogin("")}}
	if err := p.Set(table); err != nil {
		t.Fatal(err)
	}
	first := Change{Key: "refreshtoken", Old: realRefresh, New: "refresh-b", Placeholder: "rt-hutch-refresh"}
	second := Change{Key: "refreshtoken", Old: first.New, New: "refresh-c", Placeholder: first.Placeholder}
	p.pending["agent"] = []pendingChange{{Change: first, source: "agent"}, {Change: second, source: "agent"}}
	table.Logins = []Login{refreshLogin("")}
	table.Logins[0].Secrets = ApplyChanges(table.Logins[0].Secrets, []Change{first, second})
	if err := p.Set(table); err != nil {
		t.Fatal(err)
	}
	if len(p.pending) != 0 || len(p.allLogins()[0].Secrets) != 2 {
		t.Errorf("confirmed refreshes left a stale overlay or duplicates: pending=%v secrets=%v", p.pending, p.allLogins()[0].Secrets)
	}
}

// A refresh's token that the server's table doesn't carry, such as Google's
// id_token, doesn't keep the refresh pending once the rest is confirmed.
func TestPendingUntrackedToken(t *testing.T) {
	p := NewProxy()
	cert, key, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	table := Table{CACert: cert, CAKey: key, Logins: []Login{refreshLogin("")}}
	if err := p.Set(table); err != nil {
		t.Fatal(err)
	}
	access := Change{Key: "accesstoken", Old: "at-REAL-access-token-value-0123456789", New: "access-b", Placeholder: "at-hutch-access"}
	for i := range 3 {
		id := Change{Key: "idtoken", New: fmt.Sprintf("id-%d", i), Placeholder: fmt.Sprintf("id-ph-%d", i)}
		p.pending["agent"] = append(p.pending["agent"], pendingChange{Change: access, source: "agent"}, pendingChange{Change: id, source: "agent"})
		table.Logins = []Login{refreshLogin("")}
		table.Logins[0].Secrets = ApplyChanges(table.Logins[0].Secrets, []Change{access})
		if err := p.Set(table); err != nil {
			t.Fatal(err)
		}
		if len(p.pending) != 0 {
			t.Fatalf("refresh %d: pending = %v", i, p.pending)
		}
	}
}

// A retry after losing the store's acknowledgement must finish before the next
// refresh is saved, even though both boxes already have their answers, and each
// keeps its own expiry.
func TestRefreshStoreOrder(t *testing.T) {
	p := NewProxy()
	first, second := []Change{{New: "first"}}, []Change{{New: "second"}}
	firstExp := time.Now().Add(time.Hour).UTC()
	secondExp := time.Now().Add(2 * time.Hour).UTC()
	st := &refreshState{}
	type attempt struct {
		name string
		exp  time.Time
	}
	attempts := make(chan attempt, 4)
	calls := 0
	p.Refreshed = func(_ context.Context, _ string, changes []Change, expiresAt time.Time) error {
		attempts <- attempt{changes[0].New, expiresAt}
		calls++
		if calls == 1 {
			return io.ErrUnexpectedEOF
		}
		return nil
	}
	p.queueStore(st, Login{Name: "agent"}, first, firstExp)
	if got := <-attempts; got.name != "first" || !got.exp.Equal(firstExp) {
		t.Fatalf("first attempt = %+v, want first with expiry %v", got, firstExp)
	}
	p.queueStore(st, Login{Name: "agent"}, second, secondExp)
	for _, want := range []attempt{
		{"first", firstExp},
		{"second", secondExp},
	} {
		select {
		case got := <-attempts:
			if got.name != want.name || !got.exp.Equal(want.exp) {
				t.Fatalf("store order: got %+v, want %+v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("refresh queue stopped")
		}
	}
}

func TestRefreshSurvivesClientCancellation(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-release
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"next-access","refresh_token":"next-refresh"}`)
	}))
	defer upstream.Close()
	p, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}},
		Logins: []Login{refreshLogin("https://auth.example/oauth/token")}}, upstream, "auth.example")
	stored := make(chan []Change, 1)
	p.Refreshed = func(_ context.Context, _ string, changes []Change, _ time.Time) error {
		stored <- changes
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://auth.example/oauth/token", strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"rt-hutch-refresh"}`))
	r.Header.Set("Content-Type", "application/json")
	done := make(chan error, 1)
	go func() {
		resp, err := client.Do(r)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	<-arrived
	cancel()
	if err := <-done; err == nil {
		t.Fatal("client cancellation had no effect")
	}
	close(release)
	select {
	case changes := <-stored:
		found := false
		for _, c := range changes {
			found = found || c.Key == "refreshtoken" && c.New == "next-refresh"
		}
		if !found {
			t.Fatal("cancelled client lost the provider's rotated token")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client cancellation interrupted refresh persistence")
	}
}

func TestResponseEncodingsAndTrailers(t *testing.T) {
	for _, kind := range []string{"basic", "gzip-range", "trailer"} {
		t.Run(kind, func(t *testing.T) {
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch kind {
				case "basic":
					io.WriteString(w, r.Header.Get("Authorization"))
				case "gzip-range":
					w.Header().Set("Content-Encoding", "gzip")
					gz := gzip.NewWriter(w)
					io.WriteString(gz, realRefresh)
					gz.Close()
				case "trailer":
					w.Header().Set("Trailer", "X-Token")
					io.WriteString(w, "done")
					w.Header().Set("X-Token", realRefresh)
				}
			}))
			defer upstream.Close()
			_, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}},
				Logins: []Login{refreshLogin("")}}, upstream, "auth.example")
			r, _ := http.NewRequest(http.MethodGet, "https://auth.example/", nil)
			r.SetBasicAuth("agent", "rt-hutch-refresh")
			if kind == "gzip-range" {
				r.Header.Set("Range", "bytes=0-")
			}
			resp, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body io.Reader = resp.Body
			if resp.Header.Get("Content-Encoding") == "gzip" {
				gz, err := gzip.NewReader(body)
				if err != nil {
					t.Fatal(err)
				}
				defer gz.Close()
				body = gz
			}
			data, err := io.ReadAll(body)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "basic" {
				data, err = base64.StdEncoding.DecodeString(strings.TrimPrefix(string(data), "Basic "))
				if err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(string(data), "REAL") || strings.Contains(resp.Trailer.Get("X-Token"), "REAL") {
				t.Fatalf("response disclosed a real token: %q trailer=%v", data, resp.Trailer)
			}
		})
	}
}

func TestZstdResponseDecoding(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "zstd")
		zw, err := zstd.NewWriter(w)
		if err != nil {
			t.Error(err)
			return
		}
		io.WriteString(zw, "prefix "+realRefresh+" suffix")
		zw.Close()
	}))
	defer upstream.Close()
	_, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}},
		Logins: []Login{refreshLogin("")}}, upstream, "auth.example")
	resp, err := client.Get("https://auth.example/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "REAL") {
		t.Fatalf("zstd response disclosed real token: %q", data)
	}
	if string(data) != "prefix rt-hutch-refresh suffix" {
		t.Fatalf("zstd decoded response mismatch: got %q", data)
	}
}

func TestSwapHeadersBasicCaseInsensitive(t *testing.T) {
	l := refreshLogin("")
	creds := base64.StdEncoding.EncodeToString([]byte("user:rt-hutch-refresh"))
	wantCreds := base64.StdEncoding.EncodeToString([]byte("user:" + realRefresh))
	for _, scheme := range []string{"Basic", "basic", "BASIC", "bAsIc"} {
		h := http.Header{"Authorization": {scheme + " " + creds}}
		swapHeaders(h, []Login{l})
		got := h.Get("Authorization")
		if got != "Basic "+wantCreds {
			t.Errorf("scheme %q: got %q, want %q", scheme, got, "Basic "+wantCreds)
		}
	}
}

func TestRefreshedRejectsDeletedLogin(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should not be called for deleted login")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()
	l := refreshLogin("https://auth.example/oauth/token")
	p, _ := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}}, Logins: []Login{l}}, upstream, "auth.example")

	// Remove the login from the table before refreshed() runs.
	if err := p.Set(Table{CACert: p.table.CACert, CAKey: p.table.CAKey}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"grant_type":"refresh_token","refresh_token":"rt-hutch-refresh"}`)
	req, _ := http.NewRequest(http.MethodPost, "https://auth.example/oauth/token", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if _, err := p.refreshed(t.Context(), "box", "auth.example:443", l, req, body, time.Minute, p.transport); err == nil {
		t.Fatal("expected error refreshing deleted login, got nil")
	}
}

func FuzzScrubReader(f *testing.F) {
	f.Add([]byte("hello "+realRefresh+" world"), 1)
	f.Add([]byte(realRefresh+realRefresh), 7)
	f.Add([]byte("rt-REAL-partial"), 3)
	f.Add([]byte("no secrets here at all"), 16)
	f.Add([]byte{}, 1)
	s := scrubberOf([]Login{refreshLogin("")})
	f.Fuzz(func(t *testing.T, data []byte, step int) {
		if step <= 0 {
			step = 1
		}
		var r io.Reader = bytes.NewReader(data)
		if step == 1 {
			r = iotest.OneByteReader(r)
		}
		got, err := io.ReadAll(s.reader(r))
		if err != nil {
			t.Fatal(err)
		}
		want := s.bytes(data)
		if !bytes.Equal(got, want) {
			t.Fatalf("scrubReader mismatch:\ngot:  %q\nwant: %q", got, want)
		}
		if bytes.Contains(got, []byte(realRefresh)) {
			t.Fatalf("real secret leaked in output: %q", got)
		}
	})
}
