//go:build linux

package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/rpc"
)

// What a share says about its address: the port to expose, and when it doesn't open.
func TestShareCommand(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := openCommandServer
	defer func() { openCommandServer = old }()
	const share = `{"id":"sh_1","box":"b1","port":3000,"machine_port":7501,"expires":"2030-01-01T00:00:00Z"`
	streams := v1Stream(t, answers{
		"POST /v1/boxes/b1/ports/3000/shares": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"share":` + share + `},"url":"http://127.0.0.1:7501/_hutch_share?key=hs_1","note":"point a tunnel at port 7501"}`))
		},
		"GET /v1/boxes/b1/shares": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[` + share + `,"problem":"port 7501 is taken"}]`))
		},
	})
	openCommandServer = func(context.Context) (*yamux.Session, error) { return testPeer(t, rpc.Mux{}, streams), nil }
	for want, args := range map[string][]string{
		"point a tunnel at port 7501": {"share", "b1", "3000"},
		"port 7501 is taken":          {"share", "ls", "b1"},
	} {
		out, err := runHutch(t, args...)
		if err != nil || !strings.Contains(out, want) || !strings.Contains(out, "7501") {
			t.Errorf("%v printed %q, %v; want %q", args, out, err, want)
		}
	}
}

func TestShareURL(t *testing.T) {
	name := func() string { return "lead.example" }
	for in, want := range map[string]string{
		"http://0.0.0.0:7421/_hutch_share?key=hs_1":       "http://lead.example:7421/_hutch_share?key=hs_1",
		"http://[::]:7421/_hutch_share?key=hs_1":          "http://lead.example:7421/_hutch_share?key=hs_1",
		"http://100.64.0.1:7421/_hutch_share?key=hs_1":    "http://100.64.0.1:7421/_hutch_share?key=hs_1",
		"http://127.0.0.1:7421/_hutch_share?key=hs_1":     "http://127.0.0.1:7421/_hutch_share?key=hs_1",
		"http://box.tailnet.ts.net:7421/_hutch_share?k=1": "http://box.tailnet.ts.net:7421/_hutch_share?k=1",
	} {
		if got := shareURL(in, name); got != want {
			t.Errorf("shareURL(%q) = %q, want %q", in, got, want)
		}
	}
	if got := shareURL("http://0.0.0.0:7421/x", func() string { return "" }); got != "http://0.0.0.0:7421/x" {
		t.Errorf("with no machine name: %q", got)
	}
}
