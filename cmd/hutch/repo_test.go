//go:build linux

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// hutch repo add sends what hutch env repo add would, and hutch local --repo
// takes a box's other repository, which its environment may not know, only into
// a checkout of the same one.
func TestBoxRepositories(t *testing.T) {
	var sent string
	mux := rpc.Mux{
		api.BoxList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return []api.Box{{ID: "work"}}, nil },
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			if p.Dir != "/workspace/lib" {
				t.Errorf("ran %q in %q", p.Argv, p.Dir)
			}
			if p.Argv[0] == "git" {
				return rpc.ExitCode(0), out.Stdout([]byte("https://github.com/acme/lib.git\n"))
			}
			return rpc.ExitCode(1), out.Stderr([]byte("far enough"))
		}),
	}
	streams := v1Stream(t, answers{
		"POST /v1/boxes/work/repos": func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			sent = strings.TrimSpace(string(body))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"done\"}\n\n")
		},
		"GET /v1/boxes/work/git/status": map[string]any{"base": "main", "repos": []string{"lib"}},
	})
	old := openCommandServer
	t.Cleanup(func() { openCommandServer = old })
	openCommandServer = func(context.Context) (*yamux.Session, error) { return testPeer(t, mux, streams), nil }

	if _, err := runHutch(t, "repo", "add", "work", "github.com/acme/lib:lib@dev", "--add-to-environment"); err != nil {
		t.Fatal(err)
	}
	if want := `{"repo":"github.com/acme/lib","path":"lib","ref":"dev","add_to_environment":true}`; sent != want {
		t.Errorf("sent %s, want %s", sent, want)
	}

	for name, want := range map[string]string{"other": "run this in a checkout of github.com/acme/lib", "lib": "far enough"} {
		dir := t.TempDir()
		for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:acme/" + name}} {
			if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", args, out)
			}
		}
		// Unasked, it is the box's first repository.
		if _, err := bringBack(t.Context(), testPeer(t, mux, streams), "work", "", dir, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("into %s: %v, want %q", name, err, want)
		}
	}
}
