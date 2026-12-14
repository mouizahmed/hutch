package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

// A handover waits for changes under way and refuses new ones; one that
// doesn't finish in time calls it off, and changes go on.
func TestHandoverPausesChanges(t *testing.T) {
	s := &Server{}
	started, finish := make(chan struct{}), make(chan struct{})
	mux := rpc.Mux{
		api.ConfigPut: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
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

	go call(api.ConfigPut)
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
	if err := call(api.ProjectInit); err == nil || !strings.Contains(err.Error(), "handing the lead") {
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
	s.store.db.Close()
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
		p, _ := json.Marshal(api.ConfigPutParams{Name: "machine", On: on, BaseVersion: versions[on], Content: "version = 1\n" + content})
		res, err := s.configPut(t.Context(), p, nil)
		if err != nil || res.(api.ConfigPutResult).Conflict {
			t.Fatal(res, err)
		}
		versions[on] = res.(api.ConfigPutResult).Doc.Version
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
