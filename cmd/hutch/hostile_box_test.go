package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// boxSaying is a machine whose box answers every command with stdout.
func boxSaying(t *testing.T, stdout []byte) *yamux.Session {
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput, cfg.Logger = nil, log.New(io.Discard, "", 0)
	machine, err := yamux.Server(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	client, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close(); machine.Close() })
	go rpc.Serve(context.Background(), machine, rpc.Mux{
		api.BoxExec: func(_ context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
			_ = out.Stdout(stdout)
			return rpc.ExitCode(0), nil
		},
	}, nil)
	return client
}

func TestBringBackTakesOnlySessionFilesFromABox(t *testing.T) {
	var archive strings.Builder
	w := tar.NewWriter(&archive)
	for _, name := range []string{".bashrc", ".ssh/authorized_keys", ".claude/projects/-workspace/a.jsonl"} {
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: 1, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("x"))
	}
	w.Close()
	var warnings strings.Builder
	got, err := boxSessions(t.Context(), boxSaying(t, []byte(archive.String())), "box", agents.Builtin(), []string{"claude"}, "/workspace", &warnings)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].rel != ".claude/projects/-workspace/a.jsonl" {
		t.Fatalf("took %d files: %+v", len(got), got)
	}
	if !strings.Contains(warnings.String(), `left ".bashrc" in box`) {
		t.Fatalf("warnings: %s", warnings.String())
	}
}

func TestBringBackRefusesABranchOrCommitThatIsNotOne(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, answer := range []string{"x:refs/heads/main " + sha + " no", "-f " + sha + " no", "main --orphan no"} {
		if branch, head, _, err := commitBox(t.Context(), boxSaying(t, []byte(answer)), "box"); err == nil {
			t.Errorf("%q was taken as branch %q at %q", answer, branch, head)
		}
	}
	if branch, _, _, err := commitBox(t.Context(), boxSaying(t, []byte("fix/a-b "+sha+" yes")), "box"); err != nil || branch != "fix/a-b" {
		t.Fatal(branch, err)
	}
}

func TestBringBackImportsOpenCodeSessionsOfTheCheckoutOnly(t *testing.T) {
	for _, c := range []struct {
		id, dir string
		want    bool
	}{
		{"ses_1a-b", "/home/me/app", true},
		{"ses_1", "/home/me/app/web", true},
		{"ses_1", "/home/me", false},
		{"ses_1", "/home/me/app-other", false},
		{"ses_1", "/home/me/app/../other", false},
		{"--help", "/home/me/app", false},
		{"ses/../x", "/home/me/app", false},
	} {
		if got := openCodeHereOnly(c.id, c.dir, "/home/me/app"); got != c.want {
			t.Errorf("%q in %q = %v", c.id, c.dir, got)
		}
	}
}
