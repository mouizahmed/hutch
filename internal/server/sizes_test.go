package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestSizeFitsHTTPMatchesCLI(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []api.Worker{
		{ID: "vm", Name: "vm", Class: "linux/fc-1", CPUs: 2, MemMiB: 5120},
		{ID: "sandbox", Name: "sandbox", Class: "linux/gvisor-1", CPUs: 2, MemMiB: 4000},
		{ID: "draining", Name: "draining", CPUs: 2, MemMiB: 8192},
		{ID: "offline", Name: "offline", CPUs: 2, MemMiB: 8192},
	} {
		if w.ID == "offline" {
			if err := s.store.ensureWorker(w.ID, w.Name); err != nil {
				t.Fatal(err)
			}
			if err := s.store.workerSeen(w.ID, w); err != nil {
				t.Fatal(err)
			}
			continue
		}
		serveWorkerWithStreams(t, s, w.ID, w, rpc.Mux{}, nil)
	}
	if err := s.store.setDraining("draining", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putConfig(machineDoc("vm"), 0, "machine.memory_margin = \"20%\"\n"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	makeToken := func(scope string) string {
		t.Helper()
		tok, err := s.createToken(api.TokenCreateParams{Name: scope, Scopes: []string{scope}})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Secret
	}
	fleetRead := makeToken("boxes:read")
	for _, tt := range []struct {
		query, token string
		status       int
	}{
		{"", "", http.StatusUnauthorized},
		{"", makeToken("events"), http.StatusForbidden},
		{"?cpu=1", fleetRead, http.StatusBadRequest},
		{"?cpu=1&mem_mib=0", fleetRead, http.StatusBadRequest},
		{"?cpu=word&mem_mib=1024", fleetRead, http.StatusBadRequest},
	} {
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/sizes"+tt.query, tt.token, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != tt.status {
			t.Fatalf("GET /v1/sizes%s = %d, want %d", tt.query, resp.StatusCode, tt.status)
		}
	}

	clientConn, serverConn := net.Pipe()
	client, err := yamux.Client(clientConn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := yamux.Server(serverConn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go rpc.Serve(t.Context(), server, s.apiMux(), nil)

	check := func(query string, configured api.BoxSize) []api.SizeFit {
		t.Helper()
		var cli, httpFits []api.SizeFit
		if err := rpc.Call(t.Context(), client, api.SizesList, configured, &cli); err != nil {
			t.Fatal(err)
		}
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/sizes"+query, fleetRead, nil)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/sizes%s = %d", query, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&httpFits); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(httpFits, cli) {
			t.Fatalf("HTTP fits %+v, CLI fits %+v", httpFits, cli)
		}
		return httpFits
	}
	defaults := check("", api.BoxSize{CPU: 4, MemMiB: 8192})
	if len(defaults) != 4 || !defaults[1].Current {
		t.Fatalf("default sizes = %+v", defaults)
	}

	custom := api.BoxSize{CPU: 1, MemMiB: 1024}
	query := "?cpu=1&mem_mib=1024"
	idle := check(query, custom)
	if len(idle) != 5 || !idle[4].Current || idle[4].Memory != "1 GB" || idle[4].Fits["vm"] != 4 {
		t.Fatalf("idle sizes = %+v", idle)
	}
	if want := (api.SizeFit{CPU: 2, Memory: "4 GB", Fits: map[string]int{"vm": 1, "sandbox": 1, "draining": 0}, Caps: []string{"sandbox"}}); !reflect.DeepEqual(idle[0], want) {
		t.Fatalf("idle 4 GB fit = %+v, want %+v", idle[0], want)
	}
	box := api.Box{ID: "probe", Worker: "vm", State: api.BoxRunning, VCPUs: 1, MemMiB: 1024, Created: time.Now()}
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	busy := check(query, custom)
	if busy[0].Fits["vm"] != 0 || busy[4].Fits["vm"] != 3 || busy[1].Fits["vm"] != 0 {
		t.Fatalf("busy sizes = %+v", busy)
	}
	box.State = api.BoxAsleep
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	if asleep := check(query, custom); !reflect.DeepEqual(asleep, idle) {
		t.Fatalf("sleeping box lowered capacity: %+v", asleep)
	}
}
