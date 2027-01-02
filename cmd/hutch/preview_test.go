//go:build linux

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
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
		"": "b1 has no desktop: add one with hutch desktop b1 --add",
	} {
		streams := v1Stream(t, answers{"GET /v1/boxes/b1/desktop/link": func(w http.ResponseWriter, _ *http.Request) {
			if want != "" {
				w.WriteHeader(http.StatusConflict)
			}
			_, _ = w.Write([]byte(answer))
		}})
		openCommandServer = func(context.Context) (*yamux.Session, error) {
			return testPeer(t, rpc.Mux{api.BoxList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				return []api.Box{{ID: "b1", Desktop: answer != ""}}, nil
			}}, streams), nil
		}
		out, err := runHutch(t, "desktop", "b1")
		if want == "" && (err != nil || out != link+"\n") || want != "" && (err == nil || !strings.Contains(err.Error(), want) || out != "") {
			t.Errorf("%s: printed %q, %v", answer, out, err)
		}
	}
}

func TestDesktopAdd(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := openCommandServer
	defer func() { openCommandServer = old }()
	for answer, want := range map[string]string{
		`{"type":"done"}`: "https://x.example/\n",
		`{"type":"error","error":"needs 2 GB of memory"}`: "",
	} {
		added := false
		streams := v1Stream(t, answers{
			"POST /v1/boxes/b1/desktop/install": func(w http.ResponseWriter, _ *http.Request) {
				added = true
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"type\":\"stdout\",\"text\":\"installing\"}\n\ndata: " + answer + "\n\n"))
			},
			"GET /v1/boxes/b1/desktop/link": func(w http.ResponseWriter, _ *http.Request) {
				if !added {
					t.Error("asked for the link first")
				}
				_, _ = w.Write([]byte(`{"url":"https://x.example/"}`))
			}})
		openCommandServer = func(context.Context) (*yamux.Session, error) { return testPeer(t, rpc.Mux{}, streams), nil }
		if out, err := runHutch(t, "desktop", "b1", "--add"); out != want || (err == nil) != (want != "") {
			t.Errorf("%s: printed %q, %v", answer, out, err)
		}
	}
}

func TestDesktopScreenshot(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := openCommandServer
	defer func() { openCommandServer = old }()
	for reply, want := range map[string]string{"\x89PNG\r\n": "", `{"error":"box \"b1\" isn't awake","code":"box_asleep"}`: "isn't awake"} {
		openCommandServer = func(context.Context) (*yamux.Session, error) {
			return testPeer(t, rpc.Mux{}, v1Stream(t, answers{"GET /v1/boxes/b1/desktop/screenshot": func(w http.ResponseWriter, _ *http.Request) {
				if want != "" {
					w.WriteHeader(http.StatusConflict)
				}
				_, _ = w.Write([]byte(reply))
			}})), nil
		}
		file := filepath.Join(t.TempDir(), "screen.png")
		out, err := runHutch(t, "desktop", "b1", "--screenshot", file)
		got, _ := os.ReadFile(file)
		if want == "" && (err != nil || out != "" || string(got) != reply) || want != "" && (err == nil || !strings.Contains(err.Error(), want) || got != nil) {
			t.Errorf("%q: saved %q, printed %q, %v", reply, got, out, err)
		}
	}
}
