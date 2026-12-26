package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os/exec"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/boxgit/boxgittest"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// What hutch runs to look at a repository, in a box or on this computer, leaves
// its index alone.
func TestGitReadsOnlyRead(t *testing.T) {
	sh := func(dir string, argv ...string) (string, error) {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = dir
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil && cmd.ProcessState.ExitCode() != 3 {
			return "", fmt.Errorf("%w: %s", err, errOut.String())
		}
		return out.String(), nil
	}
	for name, read := range map[string]func(t *testing.T, dir string) (string, error){
		"hutch diff": func(_ *testing.T, dir string) (string, error) {
			return sh(dir, "sh", "-c", diffScript(""), "sh", "main")
		},
		"hutch diff --stat": func(_ *testing.T, dir string) (string, error) {
			return sh(dir, "sh", "-c", diffScript(" --stat"), "sh", "main")
		},
		"hutch diff --json": func(t *testing.T, dir string) (string, error) {
			d, err := boxDiff(t.Context(), execSession(t, dir), api.Box{ID: "b1", Base: "main"}, true)
			if err != nil {
				return "", err
			}
			b, err := json.Marshal(d)
			return string(b), err
		},
		// It stops at the uncommitted changes, with exit 3.
		"hutch pr": func(_ *testing.T, dir string) (string, error) {
			return sh(dir, "bash", "-c", boxPRScript, "bash", "main")
		},
		"the note on what a template build leaves out": func(t *testing.T, dir string) (string, error) {
			t.Chdir(dir)
			return notBuilt(api.Environment{Repos: []api.EnvironmentRepo{{Path: api.RootPath, Repo: "github.com/acme/app", Ref: "main"}}}, ""), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := boxgittest.Repo(t)
			if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", "https://github.com/acme/app.git").CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			out := boxgittest.OnlyReads(t, dir, func() (string, error) { return read(t, dir) })
			if strings.Contains(out, "same.txt") {
				t.Errorf("a file that was only touched shows:\n%s", out)
			}
		})
	}
}

// execSession is a hutchd that runs a box's commands in dir.
func execSession(t *testing.T, dir string) *yamux.Session {
	t.Helper()
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput, cfg.Logger = nil, log.New(io.Discard, "", 0)
	srv, err := yamux.Server(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	client, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	go rpc.Serve(context.Background(), srv, rpc.Mux{
		api.BoxExec: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			cmd := exec.CommandContext(ctx, p.Argv[0], p.Argv[1:]...)
			cmd.Dir = dir
			stdout, err := cmd.Output()
			if err != nil {
				return nil, err
			}
			return rpc.ExitCode(0), out.Stdout(stdout)
		},
	}, nil)
	return client
}
