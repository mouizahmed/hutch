//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/guesttest"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/server"
)

func TestParseRepo(t *testing.T) {
	for spec, want := range map[string]api.EnvironmentRepo{
		"github.com/o/r":                      {Repo: "github.com/o/r"},
		"https://github.com/o/r.git":          {Repo: "https://github.com/o/r.git"},
		"https://u@host.dev:8443/o/r:api":     {Repo: "https://u@host.dev:8443/o/r", Path: "api"},
		"ssh://git@gitlab.com/o/s/r@v1":       {Repo: "ssh://git@gitlab.com/o/s/r", Ref: "v1"},
		"git@github.com:o/r":                  {Repo: "git@github.com:o/r"},
		"git@github.com:o/r.git:docs/x@main":  {Repo: "git@github.com:o/r.git", Path: "docs/x", Ref: "main"},
		"github.com/o/r:.@release/v2":         {Repo: "github.com/o/r", Path: ".", Ref: "release/v2"},
		"https://github.com/o/r:private@main": {Repo: "https://github.com/o/r", Path: "private", Ref: "main"},
	} {
		if got, err := parseRepo(spec); err != nil || got != want {
			t.Errorf("parseRepo(%q) = %+v, %v; want %+v", spec, got, err, want)
		}
	}
	for _, spec := range []string{"github.com/o/r@", "github.com/o/r:"} {
		if _, err := parseRepo(spec); err == nil {
			t.Errorf("parseRepo(%q) succeeded", spec)
		}
	}
	got, err := parseRepos([]string{"github.com/o/app", "git@github.com:o/lib.git", "github.com/o/x:docs"})
	if err != nil || got[0].Path != "." || got[1].Path != "lib" || got[2].Path != "docs" {
		t.Errorf("parseRepos = %+v, %v", got, err)
	}
	got, err = parseRepos([]string{"github.com/o/lib", "github.com/o/app:."})
	if err != nil || got[0].Path != "lib" || got[1].Path != "." {
		t.Errorf("parseRepos with a named root = %+v, %v", got, err)
	}
}

// runHutch runs one command and returns what it printed.
func runHutch(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRoot()
	cmd.SetArgs(args)
	return captureStdout(t, cmd.Execute)
}

func captureStdout(t *testing.T, run func() error) (string, error) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	old := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = old }()
	err = run()
	b, rerr := os.ReadFile(out.Name())
	if rerr != nil {
		t.Fatal(rerr)
	}
	return string(b), err
}

// testMachine is a real hutchd with a stand-in worker, which the commands reach
// over its socket. It runs in a directory that is no Git checkout.
func testMachine(t *testing.T) (asked func() []any) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hutch")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Chdir(t.TempDir())
	socket := filepath.Join(dir, "s")
	s, err := server.New(server.Config{Dir: filepath.Join(dir, "data"), Socket: socket})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-stopped })

	var mu sync.Mutex
	boxes := map[string]api.Box{}
	box := func(id string, state api.BoxState) api.Box {
		mu.Lock()
		defer mu.Unlock()
		b, ok := boxes[id]
		if !ok {
			b = api.Box{ID: id, VCPUs: 1, MemMiB: 1024, Created: time.Now().UTC()}
		}
		b.State = state
		boxes[id] = b
		return b
	}
	ok := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
	var askedMu sync.Mutex
	var calls []any
	record := func(p any) {
		askedMu.Lock()
		defer askedMu.Unlock()
		calls = append(calls, p)
	}
	asked = func() []any {
		askedMu.Lock()
		defer askedMu.Unlock()
		return slices.Clone(calls)
	}
	mux := rpc.Mux{
		api.WorkerHello: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, nil
		},
		api.WorkerSettings: ok, api.WorkerKeys: ok, api.BoxFiles: ok, api.BoxRm: ok,
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return guestproto.Version, nil },
		api.ImageBuild: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return api.Image{Name: "base"}, nil
		},
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			if len(p.Argv) == 2 && p.Argv[1] == guestproto.InitStatusPath {
				return rpc.ExitCode(0), out.Stdout([]byte("[]"))
			}
			return rpc.ExitCode(0), nil
		}),
		api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			record(p)
			return box(p.ID, api.BoxRunning), nil
		}),
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			record(p)
			return box(p.ID, api.BoxRunning), nil
		}),
		api.BoxSleep: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b := box(p.ID, api.BoxAsleep)
			b.Generation++
			return b, nil
		}),
		api.BoxSave: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			record(p)
			return box(p.ID, api.BoxRunning), nil
		}),
		api.BoxWake: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			return box(p.ID, api.BoxRunning), nil
		}),
		api.BoxRename: rpc.Typed(func(_ context.Context, p api.RenameParams, _ *rpc.Out) (any, error) {
			b := box(p.NewID, api.BoxAsleep)
			return b, nil
		}),
		api.BoxNetwork: rpc.Typed(func(_ context.Context, p api.NetworkParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning}, nil
		}),
		api.BoxThreadOp: rpc.Typed(func(_ context.Context, p api.ThreadOpParams, _ *rpc.Out) (any, error) {
			if p.ID == "no-terminal" {
				return nil, errors.New("this machine is handing the lead to another: try again in a minute")
			}
			record(p)
			return &guestproto.ThreadStatus{N: 1}, nil
		}),
	}
	left, right := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	worker, err := yamux.Server(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { worker.Close() })
	go rpc.Serve(ctx, worker, mux, guesttest.Streams(mux, nil))
	go s.AttachWorker(ctx, "w1", "m1", left)

	old := openCommandServer
	t.Cleanup(func() { openCommandServer = old })
	openCommandServer = func(context.Context) (*yamux.Session, error) {
		var conn net.Conn
		var err error
		for range 500 {
			if conn, err = net.Dial("unix", socket); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err != nil {
			return nil, err
		}
		return yamux.Client(conn, cfg)
	}
	for range 500 {
		sess, err := openCommandServer(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ws, err := listWorkers(ctx, sess)
		sess.Close()
		if err == nil && slices.ContainsFunc(ws, func(w api.Worker) bool { return w.Online }) {
			return asked
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the worker never connected")
	return nil
}

func TestEnvironmentCommands(t *testing.T) {
	testMachine(t)
	run := func(want []string, args ...string) string {
		t.Helper()
		out, err := runHutch(t, args...)
		if err != nil {
			t.Fatalf("hutch %v: %v\n%s", args, err, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Fatalf("hutch %v: no %q in\n%s", args, w, out)
			}
		}
		return out
	}
	fail := func(want string, args ...string) {
		t.Helper()
		if out, err := runHutch(t, args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("hutch %v = %v, want %q\n%s", args, err, want, out)
		}
	}

	run([]string{"Created environment sand (repositories: none)"}, "env", "create", "sand")
	run([]string{"acme/app"}, "env", "create", "One", "--repo", "github.com/acme/app")
	run([]string{"acme/app, acme/private"}, "env", "create", "Two", "--repo", "https://github.com/acme/app@main", "--repo", "github.com/acme/private")
	run([]string{`"isolated": true`}, "env", "create", "third", "--isolated", "--image", "ubuntu:24.04", "--json")
	run([]string{"version = 1", `image = "ubuntu:24.04"`}, "env", "recipe", "get", "third", "hutch.toml")
	fail("is taken", "env", "create", "sand", "--slug", "sand")
	run([]string{"sand", "none", "none (isolated)", "acme/app, acme/private"}, "env", "ls")
	run([]string{`"slug": "sand"`, `"version_in_use"`, `"slug": "third"`}, "env", "ls", "--json")

	run([]string{"private", "github.com/acme/private"}, "env", "repo", "ls", "two")
	run([]string{"libs/x", "v1"}, "env", "repo", "add", "two", "github.com/acme/x", "--path", "libs/x", "--ref", "v1")
	if out := run(nil, "env", "repo", "rm", "two", "libs/x"); strings.Contains(out, "libs/x") {
		t.Fatalf("still there: %s", out)
	}
	fail(`has no repository at "nope"`, "env", "repo", "rm", "two", "nope")
	fail("once", "env", "repo", "add", "two", "github.com/acme/x:a", "--path", "b")

	script := filepath.Join(t.TempDir(), "on-create.sh")
	if err := os.WriteFile(script, []byte("echo one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run([]string{"at r1"}, "env", "recipe", "set", "sand", "on-create.sh", script)
	run([]string{"r1", "on-create.sh"}, "env", "recipe", "ls", "sand")
	if got := run(nil, "env", "recipe", "get", "sand", "on-create.sh"); got != "echo one\n" {
		t.Fatalf("get = %q", got)
	}
	fail("changed", "env", "recipe", "set", "sand", "on-create.sh", script, "--sha", "stale")
	stdin, err := os.Open(script)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	oldIn := os.Stdin
	os.Stdin = stdin
	run([]string{"at r2"}, "env", "recipe", "set", "sand", "verify.sh", "-")
	os.Stdin = oldIn
	run([]string{"Deleted verify.sh"}, "env", "recipe", "rm", "sand", "verify.sh")
	fail("recipe has no verify.sh", "env", "recipe", "get", "sand", "verify.sh")

	// Outside any checkout, from a blank environment to a box.
	fail("which environment", "template", "versions")
	run(nil, "template", "build", "--env", "sand")
	run([]string{"New boxes in this environment start from v1"}, "template", "publish", "--env", "sand")
	run([]string{"v1"}, "template", "ls", "--env", "sand")
	run([]string{"v1"}, "env", "ls")
	run([]string{"w1-box/1"}, "new", "--env", "sand", "--name", "w1-box", "--agent", "claude")
	run([]string{"No boxes have older config."}, "env", "apply", "sand")
	fail("nope is not a box of sand", "env", "apply", "sand", "nope")

	// An isolated environment's plan says what its box really gets.
	run([]string{"third is isolated"}, "env", "isolated", "third", "on")
	run([]string{"sand is isolated"}, "env", "isolated", "sand", "on")
	run(nil, "template", "publish", "--env", "sand")
	plan := run([]string{"none (isolated)"}, "new", "--env", "sand", "--dry-run", "--name", "p")
	if !strings.Contains(strings.Join(strings.Fields(plan), " "), "Egress deny") {
		t.Fatalf("plan:\n%s", plan)
	}
	fail("isolation unchanged", "env", "isolated", "sand", "off")
	run([]string{"sand is not isolated"}, "env", "isolated", "sand", "off", "--yes")
	fail("say on or off", "env", "isolated", "sand", "maybe")

	// Scoped items name the environment by its slug.
	run([]string{"Environment: sand"}, "api", "token", "create", "ci", "--scopes", "boxes:read", "--env", "sand")
	if out := run([]string{"sand"}, "api", "token", "ls"); strings.Contains(out, "env_") {
		t.Fatalf("token ls shows an ID:\n%s", out)
	}
	run(nil, "mcp", "add", "docs", "--url", "https://mcp.example.com/mcp", "--environment", "sand")
	run([]string{"environment:sand"}, "mcp", "list")

	// Two environments share a repository: a checkout of it is ambiguous.
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/acme/app.git"}} {
		if _, err := git(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(repo)
	fail("more than one environment", "new", "--name", "amb")
	fail("name one of them", "env", "profile", "--env", "github.com/acme/app")
	fail("more than one environment", "template", "versions")
}

func TestEnvironmentRename(t *testing.T) {
	testMachine(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := runHutch(t, args...)
		if err != nil {
			t.Fatalf("hutch %v: %v", args, err)
		}
		return out
	}
	run("env", "create", "before")
	if out := run("env", "rename", "before", "--name", "After", "--slug", "after"); !strings.Contains(out, "after-template") {
		t.Fatalf("rename did not name the new template box: %q", out)
	}
	if out := run("env", "rename", "after", "--name", "New name", "--json"); !strings.Contains(out, `"name": "New name"`) || !strings.Contains(out, `"slug": "after"`) {
		t.Fatalf("name-only rename = %s", out)
	}
	run("template", "publish", "--env", "after")
	if _, err := runHutch(t, "env", "rename", "after", "--slug", "later"); err == nil || !strings.Contains(err.Error(), "remove them before changing its slug") {
		t.Fatalf("changing the slug with a template = %v", err)
	}
}

func TestNetworkAndPreviewCommands(t *testing.T) {
	testMachine(t)
	run := func(t *testing.T, args ...string) string {
		t.Helper()
		out, err := runHutch(t, args...)
		if err != nil {
			t.Fatalf("hutch %v: %v", args, err)
		}
		return out
	}
	run(t, "env", "create", "sand")
	run(t, "template", "publish", "--env", "sand")
	run(t, "new", "--env", "sand", "--name", "work")
	t.Run("network", func(t *testing.T) {
		if out := run(t, "network", "work"); !strings.Contains(out, "Egress     open") {
			t.Fatalf("initial policy = %q", out)
		}
		out := run(t, "network", "work", "--egress", "allowlist", "--domains", "EXAMPLE.com,github.com", "--inbound", "locked")
		for _, want := range []string{"allowlist", "example.com", "github.com", "locked", "applied live"} {
			if !strings.Contains(out, want) {
				t.Fatalf("changed policy lacks %q: %s", want, out)
			}
		}
		out = run(t, "network", "work", "--inbound", "proxy", "--egress", "open", "--domains=", "--json")
		if !strings.Contains(out, `"domains": []`) || !strings.Contains(out, `"egress": "open"`) {
			t.Fatalf("clearing the domain list = %s", out)
		}
	})
	t.Run("preview", func(t *testing.T) {
		run(t, "config", "set", "--machine", "api.preview_listen", "0.0.0.0:18274")
		out := run(t, "preview", "work", "3000", "--json")
		var res struct{ URL string }
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatal("preview did not return JSON")
		}
		link, err := url.Parse(res.URL)
		if err != nil || link.Host != "3000.work.localhost:18274" || link.Path != "/_hutch_preview" ||
			!strings.HasPrefix(link.Query().Get("code"), "pv_") {
			t.Fatal("preview did not return a one-time link for work:3000")
		}
		if _, err := runHutch(t, "preview", "missing", "3000"); err == nil {
			t.Fatal("preview accepted a missing box")
		}
	})
}

func TestPRInAnotherRepository(t *testing.T) {
	var mu sync.Mutex
	var ran []api.ExecParams
	mux := rpc.Mux{
		api.BoxList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return []api.Box{{ID: "work", Environment: "env_000000000001", Base: "main"}}, nil
		},
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, _ *rpc.Out) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			ran = append(ran, p)
			return rpc.ExitCode(0), nil
		}),
	}
	old := openCommandServer
	t.Cleanup(func() { openCommandServer = old })
	streams := v1Stream(t, answers{"GET /v1/environments/": map[string]any{"environment": api.Environment{ID: "env_000000000001", Slug: "app", Repos: []api.EnvironmentRepo{
		{Repo: "github.com/acme/app", Path: "."}, {Repo: "github.com/acme/private", Path: "private"}}}},
		"GET /v1/boxes/work/git/status": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("repo") != "private" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, `{"base":"dev","repos":[".","private"]}`)
		}})
	openCommandServer = func(context.Context) (*yamux.Session, error) { return testPeer(t, mux, streams), nil }
	for _, args := range [][]string{{"pr", "work"}, {"pr", "work", "--repo", "private"}, {"diff", "work", "--repo", "private"}} {
		if _, err := runHutch(t, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runHutch(t, "pr", "work", "--repo", "../x"); err == nil || !strings.Contains(err.Error(), "has no repository at") {
		t.Fatalf("outside: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 3 || ran[0].Dir != "/workspace" || ran[0].Argv[4] != "main" || ran[1].Dir != "/workspace/private" || ran[1].Argv[4] != "dev" || ran[2].Dir != "/workspace/private" || ran[2].Argv[4] != "dev" {
		t.Fatalf("ran %+v", ran)
	}
}
