package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/keys"
)

// rotating is a provider that ends a refresh token once it's used.
type rotating struct {
	*httptest.Server
	mu      sync.Mutex
	n       int
	live    string // the refresh token it takes
	expires int
	hold    chan struct{} // when set, an answer waits for it to close
	at      chan struct{} // gets a value when a request is in
	ended   []string      // tokens revoked
}

func newRotating(t *testing.T) *rotating {
	p := &rotating{live: "rt-0", expires: 1800, at: make(chan struct{}, 100)}
	p.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.mu.Lock()
		if r.URL.Path == "/revoke" {
			p.ended = append(p.ended, r.Form.Get("token"))
			p.mu.Unlock()
			return
		}
		ok, hold := r.Form.Get("refresh_token") == p.live, p.hold
		if ok {
			p.n++
			p.live = fmt.Sprintf("rt-%d", p.n)
		}
		answer := map[string]any{"access_token": fmt.Sprintf("at-%d", p.n), "refresh_token": p.live, "expires_in": p.expires}
		p.mu.Unlock()
		p.at <- struct{}{}
		if hold != nil {
			<-hold
		}
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			answer = map[string]any{"error": "invalid_grant"}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(p.Close)
	return p
}

type mcpFixture struct {
	*testing.T
	s *Server
	p *rotating
}

func newMCPFixture(t *testing.T) *mcpFixture {
	f := &mcpFixture{T: t, s: newTestServer(t), p: newRotating(t)}
	f.s.authHTTPClient = f.p.Client()
	f.profile("work")
	f.signIn("work", "rt-0")
	return f
}

func (f *mcpFixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *mcpFixture) profile(name string) {
	f.Helper()
	_, err := f.s.createProfile(f.Context(), api.ProfileParams{Name: name})
	f.must(err)
}

func (f *mcpFixture) rename(from, to string) {
	f.Helper()
	_, err := f.s.updateProfile(f.Context(), api.ProfileParams{Name: from, Rename: to})
	f.must(err)
}

func (f *mcpFixture) signIn(prof, rt string) {
	f.Helper()
	rec, _ := json.Marshal(mcpOAuthRecord{Name: "x", Profile: prof, TokenURL: f.p.URL + "/token", RevocationURL: f.p.URL + "/revoke", ClientID: "c"})
	secs, _ := json.Marshal([]keys.Secret{{Key: keys.Norm("access_token"), Real: "at-" + rt}, {Key: keys.Norm("refresh_token"), Real: rt}})
	meta, _ := json.Marshal(authMeta{ExpiresAt: time.Now().Add(30 * 24 * time.Hour), Updated: time.Now()})
	f.must(f.s.store.putLayerParts(map[string][]byte{mcpOAuthRecordPart(prof, "x"): rec, mcpOAuthKeysPart(prof, "x"): secs, mcpOAuthMetaPart(prof, "x"): meta}))
}

func (f *mcpFixture) refuseWrites(refuse bool) {
	f.Helper()
	q := `DROP TRIGGER refuse`
	if refuse {
		q = `CREATE TRIGGER refuse BEFORE UPDATE ON user_layer BEGIN SELECT RAISE(ABORT, 'disk full'); END`
	}
	_, err := f.s.store.writeDB.Exec(q)
	f.must(err)
}

func (f *mcpFixture) refresh(prof, want string) {
	f.Helper()
	if tok, err := f.s.refreshMCPOAuth(f.Context(), prof+":mcp/x"); err != nil || tok != want {
		f.Fatalf("refresh of %s: %q, %v; want %q", prof, tok, err, want)
	}
}

func (f *mcpFixture) stored(prof, want string) {
	f.Helper()
	secs, err := f.s.mcpOAuthSecrets(prof, "x")
	if got := secretReal(secs, "refresh_token"); err != nil || got != want {
		f.Fatalf("%s holds %q, %v; want %q", prof, got, err, want)
	}
}

func (f *mcpFixture) revoked(prof string) bool {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return f.s.revoked[prof+":mcp/x"]
}

// held runs during while the provider has a refresh of prof it hasn't answered.
func (f *mcpFixture) held(prof string, during func()) {
	f.Helper()
	hold := make(chan struct{})
	f.p.mu.Lock()
	f.p.hold = hold
	f.p.mu.Unlock()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		_, _ = f.s.refreshMCPOAuth(context.Background(), prof+":mcp/x")
	}()
	<-f.p.at
	f.p.mu.Lock()
	f.p.hold = nil
	f.p.mu.Unlock()
	during()
	close(hold)
	<-answered
}

// The newest token of an MCP sign-in is never lost, however its refresh meets a
// failing disk, a restart, a rename, or a sign-in or sign-out meanwhile.
func TestMCPRefreshKeepsTheNewestToken(t *testing.T) {
	for name, test := range map[string]func(f *mcpFixture){
		"saved by the next round": func(f *mcpFixture) {
			f.refuseWrites(true)
			f.refresh("work", "at-1")
			f.refuseWrites(false)
			f.s.checkProactiveRefreshes(f.Context())
			f.stored("work", "rt-1")
		},
		"saved by a stop": func(f *mcpFixture) {
			f.refuseWrites(true)
			f.refresh("work", "at-1")
			f.refuseWrites(false)
			f.s.Drain(time.Second)
			f.stored("work", "rt-1")
		},
		"expired before it was saved": func(f *mcpFixture) {
			f.p.expires = 1
			f.refuseWrites(true)
			f.refresh("work", "at-1")
			f.refresh("work", "at-1")
			time.Sleep(1100 * time.Millisecond)
			f.refresh("work", "at-2")
			f.refuseWrites(false)
			f.must(f.s.saveMCPRefreshes(f.Context()))
			f.stored("work", "rt-2")
		},
		"its profile renamed and the name taken": func(f *mcpFixture) {
			f.refuseWrites(true)
			f.refresh("work", "at-1")
			f.refuseWrites(false)
			f.rename("work", "job")
			f.profile("work")
			f.refresh("job", "at-1")
			f.stored("job", "rt-1")
			f.refresh("job", "at-2")
		},
		"the same while it's at the provider": func(f *mcpFixture) {
			f.held("work", func() {
				f.rename("work", "job")
				f.profile("work")
			})
			f.stored("job", "rt-1")
		},
		"refreshed under the new name too": func(f *mcpFixture) {
			second := make(chan string, 1)
			f.held("work", func() {
				f.rename("work", "job")
				go func() {
					tok, _ := f.s.refreshMCPOAuth(context.Background(), "job:mcp/x")
					second <- tok
				}()
				time.Sleep(50 * time.Millisecond)
			})
			if tok := <-second; tok != "at-1" || f.revoked("job") {
				f.Fatalf("the second got %q, revoked %v", tok, f.revoked("job"))
			}
			f.stored("job", "rt-1")
		},
		"signed in again meanwhile": func(f *mcpFixture) {
			f.p.live = "ended"
			f.held("work", func() { f.signIn("work", "rt-new") })
			if f.revoked("work") {
				f.Fatal("the new sign-in is marked refused")
			}
			f.stored("work", "rt-new")
		},
		"signed out before it was saved": func(f *mcpFixture) {
			f.refuseWrites(true)
			f.refresh("work", "at-1")
			f.refuseWrites(false)
			f.must(f.s.logoutMCPOAuth(f.Context(), "work", "x"))
			f.must(f.s.saveMCPRefreshes(f.Context()))
			f.stored("work", "")
			if !slices.Contains(f.p.ended, "rt-1") || len(f.s.mcpUnsaved) != 0 {
				f.Fatalf("revoked at the provider: %v; still waiting: %d", f.p.ended, len(f.s.mcpUnsaved))
			}
		},
		"signed out while it's at the provider": func(f *mcpFixture) {
			f.held("work", func() { f.must(f.s.logoutMCPOAuth(f.Context(), "work", "x")) })
			if !slices.Contains(f.p.ended, "rt-1") {
				f.Fatalf("the new token still works; revoked %v", f.p.ended)
			}
		},
		"signed out with the client still in use": func(f *mcpFixture) {
			f.profile("home")
			f.signIn("home", "rt-home")
			f.held("work", func() { f.must(f.s.logoutMCPOAuth(f.Context(), "work", "x")) })
			if slices.Contains(f.p.ended, "rt-1") {
				f.Fatal("revoked a token of a client that another sign-in has")
			}
		},
		"stopped while it's at the provider": func(f *mcpFixture) {
			drained := make(chan struct{})
			f.held("work", func() {
				go func() { f.s.Drain(time.Second); close(drained) }()
				select {
				case <-drained:
					f.Error("stopped before the refresh was stored")
				case <-time.After(200 * time.Millisecond):
				}
			})
			<-drained
			f.stored("work", "rt-1")
		},
		"held by two sign-ins": func(f *mcpFixture) {
			f.profile("home")
			f.signIn("home", "rt-0")
			f.refresh("work", "at-1")
			f.stored("work", "rt-1")
			f.stored("home", "rt-1")
			f.p.live = "ended"
			_, _ = f.s.refreshMCPOAuth(f.Context(), "work:mcp/x")
			if !f.revoked("work") || !f.revoked("home") {
				f.Fatalf("refused, marked: work %v, home %v", f.revoked("work"), f.revoked("home"))
			}
		},
		"held by another provider's sign-in": func(f *mcpFixture) {
			other := newRotating(f.T)
			mine := f.p
			f.profile("home")
			f.p = other
			f.signIn("home", "rt-0")
			f.p = mine
			f.refresh("work", "at-1")
			f.stored("work", "rt-1")
			f.stored("home", "rt-0")
		},
		"asked for by a caller that has left": func(f *mcpFixture) {
			ctx, cancel := context.WithCancel(f.Context())
			cancel()
			for range 20 {
				_, _ = f.s.refreshMCPOAuth(ctx, "work:mcp/x")
			}
			if f.p.n != 0 {
				f.Fatalf("%d of 20 went to the provider", f.p.n)
			}
		},
		"another's provider is slow": func(f *mcpFixture) {
			slow := f.p
			f.p = newRotating(f.T)
			f.p.live = "rt-home"
			f.profile("home")
			f.signIn("home", "rt-home")
			slow.expires = 1
			f.refuseWrites(true)
			f.refresh("work", "at-1")
			f.refresh("home", "at-1")
			time.Sleep(1100 * time.Millisecond)
			f.refuseWrites(false)
			<-slow.at
			f.p = slow
			f.held("work", func() {
				ctx, cancel := context.WithTimeout(f.Context(), 200*time.Millisecond)
				defer cancel()
				if err := f.s.saveMCPRefreshes(ctx); err == nil {
					f.Error("the slow one was saved")
				}
				f.stored("home", "rt-1")
			})
			f.stored("work", "rt-2")
		},
		"refused": func(f *mcpFixture) {
			f.p.live = "ended"
			if _, err := f.s.refreshMCPOAuth(f.Context(), "work:mcp/x"); err == nil || !f.revoked("work") {
				f.Fatalf("%v, revoked %v", err, f.revoked("work"))
			}
		},
	} {
		t.Run(name, func(t *testing.T) { test(newMCPFixture(t)) })
	}
}

// Many callers at once, some giving up, over a disk that comes and goes and a
// profile that is renamed: afterwards the sign-in holds what the provider takes.
func TestMCPRefreshesAtOnce(t *testing.T) {
	f := newMCPFixture(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(1+i)*time.Millisecond)
				for _, prof := range []string{"work", "job"} {
					if _, err := f.s.refreshMCPOAuth(ctx, prof+":mcp/x"); err != nil && strings.Contains(err.Error(), "invalid_grant") {
						t.Error(err)
					}
				}
				cancel()
			}
		})
	}
	names := []string{"work", "job"}
	for i := range 10 {
		f.refuseWrites(true)
		time.Sleep(10 * time.Millisecond)
		f.refuseWrites(false)
		f.rename(names[i%2], names[(i+1)%2])
		if err := f.s.saveMCPRefreshes(t.Context()); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
	f.must(f.s.saveMCPRefreshes(t.Context()))
	f.stored("work", f.p.live)
	if f.revoked("work") || f.revoked("job") || f.s.mcpRefreshLocks.len() != 0 {
		t.Fatalf("revoked %v, locks left %d", f.s.revoked, f.s.mcpRefreshLocks.len())
	}
}

// A read that doesn't end holds a trim, and with it other writes, up only briefly.
func TestTrimWALGivesUpOnAReader(t *testing.T) {
	st, err := openStore(t.TempDir()+"/hutch.db", durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	tx, err := st.readDB.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	st.event("", "x", strings.Repeat("x", 100000))
	start := time.Now()
	st.trimWAL(1)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("writes waited %s", took)
	}
	var timeout int
	if err := st.writeDB.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("busy_timeout is %d, %v", timeout, err)
	}
}
