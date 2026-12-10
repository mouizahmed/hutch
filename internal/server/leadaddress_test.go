package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

// The HTTP API's addresses are one machine's: they can be set per machine,
// and an address this machine doesn't have falls back to loopback instead of
// stopping hutchd (MOU-88).
func TestAPIListenPerMachine(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "desktop", Online: true}, rpc.Mux{})
	p, _ := json.Marshal(api.ConfigPutParams{Name: "machine", On: "desktop", Content: "version = 1\napi.listen = \"100.80.143.52:7420\"\napi.preview_listen = \"100.80.143.52:7421\"\n"})
	if _, err := s.configPut(t.Context(), p, nil); err != nil {
		t.Fatalf("api.listen set on one machine: %v", err)
	}
	if c, _ := s.settingsOn("w1"); c.String("api.listen") != "100.80.143.52:7420" {
		t.Fatalf("desktop's api.listen = %q", c.String("api.listen"))
	}
	if c, _ := s.settingsOn("other"); c.String("api.listen") != "" {
		t.Fatalf("another machine's api.listen = %q", c.String("api.listen"))
	}

	ln, err := s.listenHere("the HTTP API", "api.listen", "192.0.2.1:0") // TEST-NET-1: never this machine's
	if err != nil {
		t.Fatalf("listen on another machine's address: %v", err)
	}
	defer ln.Close()
	if !strings.HasPrefix(ln.Addr().String(), "127.0.0.1:") {
		t.Fatalf("fell back to %s, want loopback", ln.Addr())
	}
	r, err := s.doctor(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range r.(api.DoctorResult).Checks {
		found = found || c.Name == "http api" && c.Status == "warn" && strings.Contains(c.Detail, "192.0.2.1:0")
	}
	if !found {
		t.Fatal("doctor doesn't say the HTTP API fell back to loopback")
	}
}

// Handover takes the new lead's own machine.address, never one set for every
// machine, and refuses an address other machines can't dial before anything
// changes (MOU-89).
func TestHandoverAddress(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "desktop", Online: true, Version: version.String()}, rpc.Mux{})
	lead := func(addr string) error {
		t.Helper()
		p, _ := json.Marshal(api.MachineLeadParams{ID: "w1", Address: addr})
		_, err := s.machineLead(t.Context(), p, nil)
		return err
	}
	for _, addr := range []string{"localhost", "127.0.0.1", "::1", "0.0.0.0", ""} {
		if err := lead(addr); err == nil || !strings.Contains(err.Error(), "nothing changed") {
			t.Errorf("handover to %q: %v", addr, err)
		}
	}
	// Every machine's machine.address names the old lead: not desktop's.
	put := func(on, content string) {
		t.Helper()
		p, _ := json.Marshal(api.ConfigPutParams{Name: "machine", On: on, Content: content})
		if _, err := s.configPut(t.Context(), p, nil); err != nil {
			t.Fatal(err)
		}
	}
	put("", "version = 1\nmachine.address = \"100.90.31.22\"\n")
	if err := lead("localhost"); err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Errorf("handover with only every machine's address: %v", err)
	}
	put("desktop", "version = 1\nmachine.address = \"100.80.143.52\"\n")
	if err := lead("localhost"); err == nil || strings.Contains(err.Error(), "dial") {
		t.Errorf("handover with desktop's own address: %v, want it past the address check", err)
	}
}

// Setting the lead's own machine.address moves where workers dial (MOU-89).
func TestLeadAddressFollowsConfig(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir(), Local: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true}, rpc.Mux{})
	if _, err := s.store.ensureLink("localhost"); err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(api.ConfigPutParams{Name: "machine", On: "homelab", Content: "version = 1\nmachine.address = \"100.90.31.22\"\n"})
	if _, err := s.configPut(context.Background(), p, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		l, err := s.store.link()
		if err != nil {
			t.Fatal(err)
		}
		if l.address == "100.90.31.22" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("link address %q, want 100.90.31.22", l.address)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
