package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

// A handover waits for changes under way and refuses new ones; one that
// doesn't finish in time calls it off, and changes go on.
func TestHandoverPausesChanges(t *testing.T) {
	s := &Server{}
	started, finish := make(chan struct{}), make(chan struct{})
	mux := rpc.Mux{
		api.ServerGC: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			close(started)
			<-finish
			return nil, nil
		},
		api.BoxList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	}
	for _, m := range changing {
		if mux[m] == nil {
			mux[m] = func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
		}
	}
	s.gated(mux)
	call := func(m string) error {
		_, err := mux[m](context.Background(), nil, nil)
		return err
	}

	go call(api.ServerGC)
	<-started
	if err := s.pause(50 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "handover_timeout") {
		t.Fatalf("a pause past a change under way: %v", err)
	}
	if err := call(api.BoxBoot); err != nil {
		t.Fatalf("a change after a called-off handover: %v", err)
	}

	paused := make(chan error)
	go func() { paused <- s.pause(5 * time.Second) }()
	time.Sleep(20 * time.Millisecond)
	if err := call(api.WorkerRm); err == nil || !strings.Contains(err.Error(), "handing the lead") {
		t.Fatalf("a new change during a handover: %v", err)
	}
	if err := call(api.BoxList); err != nil {
		t.Fatalf("a read during a handover: %v", err)
	}
	select {
	case err := <-paused:
		t.Fatalf("the pause didn't wait for the change under way: %v", err)
	default:
	}
	close(finish)
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
}

// HTTP writes stop for a handover like RPC changes do, and a write under way
// holds the pause; reads go on (MOU-64).
func TestHandoverPausesHTTPWrites(t *testing.T) {
	s := &Server{}
	started, finish := make(chan struct{}), make(chan struct{})
	h := s.handoverGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(started)
			<-finish
		}
		w.WriteHeader(http.StatusOK)
	}))
	do := func(method, path string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code
	}
	go do(http.MethodPost, "/slow")
	<-started
	paused := make(chan error)
	go func() { paused <- s.pause(5 * time.Second) }()
	time.Sleep(20 * time.Millisecond)
	if code := do(http.MethodPost, "/v1/boxes"); code != http.StatusServiceUnavailable {
		t.Fatalf("a write during a handover: %d", code)
	}
	if code := do(http.MethodGet, "/v1/boxes"); code != http.StatusOK {
		t.Fatalf("a read during a handover: %d", code)
	}
	// The pause waits for operations, so one can still be given up.
	if code := do(http.MethodPost, "/v1/operations/op-1/give-up"); code != http.StatusOK {
		t.Fatalf("giving up an operation during a handover: %d", code)
	}
	select {
	case err := <-paused:
		t.Fatalf("the pause didn't wait for the write under way: %v", err)
	default:
	}
	close(finish)
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
}

// The new lead's copy has the old lead as a linked worker, and the new lead's
// address and term.
func TestHandoverCopy(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.ensureLink("old.example"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w-old", "old"); err != nil {
		t.Fatal(err)
	}
	data, err := s.handoverCopy(t.Context(), "w-old", "new.example", 5)
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/copy.db"
	if err := writeFile(path, data); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var linked, term int
	var address string
	if err := db.QueryRow(`SELECT linked FROM workers WHERE id = 'w-old'`).Scan(&linked); err != nil || linked != 1 {
		t.Fatalf("the old lead's row: linked %d %v", linked, err)
	}
	if err := db.QueryRow(`SELECT term, address FROM link WHERE id = 1`).Scan(&term, &address); err != nil || term != 5 || address != "new.example" {
		t.Fatalf("the link: term %d, address %q, %v", term, address, err)
	}
	if l, _ := s.store.link(); l.term != 1 || l.address != "old.example" {
		t.Fatalf("the old lead's own database changed: %+v", l)
	}
}

func writeFile(path string, data []byte) error { return os.WriteFile(path, data, 0o600) }

// Lead state set aside keeps the link CA's certificate beside it, so the
// machine is known as one of this setup's when it's added back.
func TestSetAsideKeepsTheLinkCA(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.store.ensureLink("lead.example")
	if err != nil {
		t.Fatal(err)
	}
	s.store.close()
	if err := SetAside(dir); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "stale-lead-*", "ca.pem"))
	if len(matches) != 1 {
		t.Fatalf("ca.pem beside the state: %v", matches)
	}
	got, _ := os.ReadFile(matches[0])
	if string(got) != string(l.ca.PEM) {
		t.Fatal("the kept CA isn't the link CA")
	}
	if _, err := os.Stat(filepath.Join(dir, "hutch.db")); err == nil {
		t.Fatal("the database wasn't set aside")
	}
}

// POST /v1/workers/{id}/lead is for admin tokens only, and it isn't held by
// the write pause it starts itself: a request inside the gate would wait on
// its own count until machines.handover_timeout (HUTCH-48).
func TestHandoverRoute(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir(), Local: "w0"})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "desktop", Online: true, Version: version.String()}, rpc.Mux{})
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := s.createToken(api.TokenCreateParams{Name: "writer", Scopes: []string{"boxes:read", "boxes:write"}})
	if err != nil {
		t.Fatal(err)
	}
	lead := func(tok, id string, body any) (int, map[string]string) {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/workers/"+id+"/lead", tok, body)
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, _ := lead(writer.Secret, "w1", nil); code != http.StatusForbidden {
		t.Errorf("a non-admin token: %d, want 403", code)
	}
	if code, _ := lead("", "w1", nil); code != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", code)
	}

	s.gate.setClosed(true)
	defer s.gate.setClosed(false)
	if code, out := lead(admin.Secret, "w9", nil); code != http.StatusConflict || !strings.Contains(out["error"], "isn't connected") {
		t.Errorf("a machine that isn't connected, during a pause: %d %v, want 409 from the handover, not the gate", code, out)
	}
	if code, out := lead(admin.Secret, "w0", nil); code != http.StatusConflict || !strings.Contains(out["error"], "already leads") {
		t.Errorf("the lead itself: %d %v", code, out)
	}
	if code, out := lead(admin.Secret, "w1", map[string]string{"address": "localhost"}); code != http.StatusBadRequest || !strings.Contains(out["error"], "nothing changed") {
		t.Errorf("an address only it can dial: %d %v", code, out)
	}
	if _, n := s.gate.state(); n != 0 {
		t.Errorf("%d requests counted in the gate", n)
	}
}

// A handover from HTTP that names no address takes the host of the machine's
// SSH target, when it resolves.
func TestHandoverWorkerHost(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "desktop", Online: true}, rpc.Mux{})
	for ssh, want := range map[string]string{
		"":                           "", // the link connection's address; a pipe here has none
		"admin@10.1.2.3":             "10.1.2.3",
		"ssh://admin@[fd00::5]:2222": "fd00::5",
		"localhost":                  "localhost",
		"no-such-host.invalid":       "",
	} {
		if _, err := s.store.exec(`UPDATE workers SET ssh = ? WHERE id = 'w1'`, ssh); err != nil {
			t.Fatal(err)
		}
		if got := s.workerHost("w1"); got != want {
			t.Errorf("ssh %q: %q, want %q", ssh, got, want)
		}
	}
}

// The console follows the lead to its own api.listen, or stays on the tailnet
// node, which moves with the lead.
func TestNextConsoleURL(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "desktop", Online: true}, rpc.Mux{})
	versions := map[string]int64{}
	put := func(on, content string) {
		t.Helper()
		doc, conflict, err := s.configPut(t.Context(), api.ConfigPutParams{Name: "machine", On: on, BaseVersion: versions[on], Content: "version = 1\n" + content})
		if err != nil || conflict {
			t.Fatal(conflict, err)
		}
		versions[on] = doc.Version
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/workers/w1/lead", nil)
	if got := s.nextConsoleURL(r, "w1", "10.0.0.5"); got != "" {
		t.Errorf("no api.listen: %q", got)
	}
	put("", `api.listen = "0.0.0.0:7420"`)
	if got := s.nextConsoleURL(r, "w1", "10.0.0.5"); got != "http://10.0.0.5:7420/" {
		t.Errorf("every machine's api.listen on all addresses: %q", got)
	}
	put("desktop", `api.listen = "192.168.1.9:8080"`)
	if got := s.nextConsoleURL(r, "w1", "10.0.0.5"); got != "http://192.168.1.9:8080/" {
		t.Errorf("its own api.listen: %q", got)
	}
	put("", "api.listen = \"0.0.0.0:7420\"\napi.web = false\n")
	if got := s.nextConsoleURL(r, "w1", "10.0.0.5"); got != "" {
		t.Errorf("no console: %q", got)
	}
	r.Host = "hutch.tail1234.ts.net:7420"
	r = r.WithContext(context.WithValue(r.Context(), viaTailnetKey{}, true))
	if got := s.nextConsoleURL(r, "w1", "10.0.0.5"); got != "http://hutch.tail1234.ts.net:7420/" {
		t.Errorf("over the tailnet: %q", got)
	}
}

// The handover's answer is whole before its handler returns, which is after
// the tailnet node it went out on has stopped.
func TestWriteJSONNowEndsTheAnswer(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSONNow(w, workerLeadHTTPResponse{ID: "w1", Name: "desktop"})
		<-release
	}))
	defer ts.Close()
	defer close(release)
	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got workerLeadHTTPResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || got.Name != "desktop" {
		t.Fatalf("%+v %v", got, err)
	}
	if b, err := io.ReadAll(resp.Body); err != nil || len(b) != 0 {
		t.Fatalf("the body didn't end while the handler ran: %q %v", b, err)
	}
}

func TestHelloRecordsLeadSSH(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir(), Local: "w0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w0", "lead220"); err != nil {
		t.Fatal(err)
	}
	callHello := func(srv *Server, ssh string) {
		t.Helper()
		raw, _ := json.Marshal(api.Handshake{Protocol: api.Protocol, Version: version.String(), SSH: ssh})
		if _, err := srv.hello(t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	workerSSH := func(srv *Server, id string) string {
		t.Helper()
		ws, err := srv.store.workers()
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if w.ID == id {
				return w.SSH
			}
		}
		t.Fatalf("worker %q not found", id)
		return ""
	}

	// Local/non-SSH handshake leaves workers.ssh empty.
	callHello(s, "")
	if got := workerSSH(s, "w0"); got != "" {
		t.Fatalf("local hello set ssh = %q, want empty", got)
	}

	// First SSH handshake records/backfills workers.ssh.
	callHello(s, "ubuntu@203.0.113.7")
	if got := workerSSH(s, "w0"); got != "ubuntu@203.0.113.7" {
		t.Fatalf("first SSH hello: ssh = %q, want ubuntu@203.0.113.7", got)
	}

	// Subsequent SSH handshakes do not overwrite a non-empty workers.ssh.
	callHello(s, "other@198.51.100.9")
	if got := workerSSH(s, "w0"); got != "ubuntu@203.0.113.7" {
		t.Fatalf("second SSH hello overwrote ssh: got %q, want ubuntu@203.0.113.7", got)
	}

	// If hello arrives during setup before AttachWorker inserts the row, attach applies it.
	s2, err := New(Config{Dir: t.TempDir(), Local: "w0"})
	if err != nil {
		t.Fatal(err)
	}
	callHello(s2, "ubuntu@203.0.113.10")
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = nil
	cfg.Logger = log.New(io.Discard, "", 0)
	ws, err := yamux.Server(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	go rpc.Serve(t.Context(), ws, rpc.Mux{
		api.WorkerHello: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return api.Worker{ID: "w0", Name: "lead220", Version: version.String()}, nil
		},
	}, nil)
	done := make(chan struct{})
	go func() {
		s2.AttachWorker(t.Context(), "w0", "lead220", b)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ws, err := s2.store.workers(); err == nil && len(ws) == 1 && ws[0].SSH == "ubuntu@203.0.113.10" {
			_ = b.Close()
			<-done
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("attach after hello did not record workers.ssh: %+v", func() []api.Worker { ws, _ := s2.store.workers(); return ws }())
}

// After a /v1 handover (POST /v1/workers/{id}/lead), the old lead's workers.ssh
// recorded at setup or on CLI connection survives into the new lead's store so
// upgrade and other SSH commands use user@<ip> rather than its hostname.
func TestWorkerSSHSurvivesV1Handover(t *testing.T) {
	oldDir := filepath.Join(t.TempDir(), "state")
	s, err := New(Config{Dir: oldDir, Local: "w0"})
	if err != nil {
		t.Fatal(err)
	}
	s.vault.Store(&vault{bucket: bucket.NewMem()})
	if _, err := s.store.ensureLink("203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w0", "lead220"); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(api.Handshake{Protocol: api.Protocol, Version: version.String(), SSH: "ubuntu@203.0.113.7"})
	if _, err := s.hello(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}

	var taken api.TakeLeadParams
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "worker220", Online: true, Version: version.String()}, rpc.Mux{
		api.WorkerTakeLead: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			if err := rpc.Decode(params, &taken); err != nil {
				return nil, err
			}
			return nil, nil
		},
	})
	if _, err := s.store.exec(`UPDATE workers SET ssh = ? WHERE id = 'w1'`, "ubuntu@203.0.113.8"); err != nil {
		t.Fatal(err)
	}

	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/workers/w1/lead", admin.Secret, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /v1/workers/w1/lead = %d: %s", resp.StatusCode, b)
	}
	if len(taken.DB) == 0 {
		t.Fatal("new lead did not receive database")
	}

	newDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(newDir, "master.key"), taken.Master); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(newDir, "hutch.db"), taken.DB); err != nil {
		t.Fatal(err)
	}
	next, err := New(Config{Dir: newDir, Local: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the old lead reconnecting as a worker to the new lead.
	if err := next.store.ensureWorker("w0", "lead220"); err != nil {
		t.Fatal(err)
	}
	ws, err := next.workerList()
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.ID == "w0" {
			if w.Lead {
				t.Fatal("old lead w0 still marked Lead after handover")
			}
			if w.SSH != "ubuntu@203.0.113.7" {
				t.Fatalf("old lead w0.SSH = %q, want ubuntu@203.0.113.7", w.SSH)
			}
			return
		}
	}
	t.Fatalf("old lead w0 missing from new lead worker list: %+v", ws)
}
