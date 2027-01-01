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

// hutch desktop prints the machine's link, or why there is none, and no link.
func TestDesktopCommand(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const link = "https://hutch-lab.example.ts.net:7500/_hutch_preview?code=pv_1"
	old := openCommandServer
	defer func() { openCommandServer = old }()
	for answer, want := range map[string]string{
		`{"url":"` + link + `"}`: "",
		`{"error":"a desktop opens only over HTTPS","code":"needs_https"}`: "only over HTTPS",
		`{"error":"b1 has no desktop","code":"no_desktop"}`:                "has no desktop",
	} {
		streams := v1Stream(t, answers{"GET /v1/boxes/b1/desktop/link": func(w http.ResponseWriter, _ *http.Request) {
			if want != "" {
				w.WriteHeader(http.StatusConflict)
			}
			_, _ = w.Write([]byte(answer))
		}})
		openCommandServer = func(context.Context) (*yamux.Session, error) { return testPeer(t, rpc.Mux{}, streams), nil }
		out, err := runHutch(t, "desktop", "b1")
		if want == "" && (err != nil || out != link+"\n") || want != "" && (err == nil || !strings.Contains(err.Error(), want) || out != "") {
			t.Errorf("%s: printed %q, %v", answer, out, err)
		}
	}
}
