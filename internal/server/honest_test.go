package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// failingEnv is an environment with a published template whose boxes'
// on-create.sh fails.
func failingEnv(t *testing.T) (*copyEnv, string) {
	t.Helper()
	e := &copyEnv{s: newTestServer(t)}
	serveWorkerWithStreams(t, e.s, "w1", api.Worker{ID: "w1", Name: "m1", Class: "c1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now().UTC()}, nil
		}),
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxSnapshot: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			return e.s.store.box(p.ID)
		}),
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			if slices.Contains(p.Argv, recipeDir+"/on-create.sh") {
				return rpc.ExitCode(1), nil
			}
			if slices.ContainsFunc(p.Argv, func(arg string) bool { return strings.Contains(arg, "git switch") }) {
				return rpc.ExitCode(0), out.Stdout([]byte("main\n"))
			}
			return rpc.ExitCode(0), nil
		}),
	}, nil)
	env := e.environment(t, "app", "", false)
	githubBox(t, e.s, "app-v1", env, api.BoxAsleep)
	for _, err := range []error{
		e.s.store.putMeta("app-v1", boxMeta{environment: env, kind: api.BoxVersion}),
		e.s.store.setBoxCredentials("app-v1", []string{}),
		e.s.store.addTemplate(api.Template{Environment: env, Version: 1, Box: "app-v1", VCPUs: 1, MemMiB: 1024, Created: time.Now()}),
		e.s.store.addTemplateBuild(env, 1, "c1", "app-v1"),
		e.s.store.setTemplateParams(env, 1, `{"agents":["codex"]}`),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return e, env
}

// A failed on-create.sh is in the create's answer, stays on the box and its
// copies, and is in its events.
func TestFailedOnCreateStaysOnTheBox(t *testing.T) {
	e, env := failingEnv(t)
	tok := &api.APIToken{Name: "admin", Scopes: []string{"admin"}}
	made, _, err := e.s.createBoxFromReq(t.Context(), tok, createBoxHTTPRequest{ID: "work", Environment: env})
	if err != nil {
		t.Fatal(err)
	}
	says := func(what string, warnings []string) {
		t.Helper()
		if len(warnings) != 1 || !strings.Contains(warnings[0], "on-create.sh failed") {
			t.Errorf("%s: warnings %q", what, warnings)
		}
	}
	says("the create", made.Warnings)
	got, err := e.s.getBoxByID(t.Context(), "work")
	if err != nil {
		t.Fatal(err)
	}
	says("the box later", got.Warnings)
	var events int
	if err := e.s.store.readDB.QueryRow(`SELECT count(*) FROM events WHERE box_id = 'work' AND kind = 'warning'`).Scan(&events); err != nil || events != 1 {
		t.Errorf("%d warning events, %v", events, err)
	}
	copied, _, err := e.s.createBoxFromReq(t.Context(), tok, createBoxHTTPRequest{ID: "copy", From: "work"})
	if err != nil {
		t.Fatal(err)
	}
	says("its copy", copied.Warnings)

	// The record goes with the box: another of its name starts clean.
	if err := e.s.removeBox(t.Context(), "copy"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.putBox(api.Box{ID: "copy", Worker: "w1", State: api.BoxAsleep}); err != nil {
		t.Fatal(err)
	}
	if b, err := e.s.store.box("copy"); err != nil || b.Warnings != nil {
		t.Errorf("a removed box's warnings stayed: %q %v", b.Warnings, err)
	}
}

// A repository added since the template was built is left out, and the box
// keeps saying so.
func TestLeftOutRepositoryStaysOnTheBox(t *testing.T) {
	e, _ := failingEnv(t)
	environment, err := e.s.store.addEnvironment(api.Environment{Slug: "two", Repos: []api.EnvironmentRepo{
		{Repo: "github.com/me/app", Path: api.RootPath}, {Repo: "github.com/me/lib", Path: "lib"}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	githubBox(t, e.s, "two-v1", environment.ID, api.BoxAsleep)
	for _, err := range []error{
		e.s.store.putMeta("two-v1", boxMeta{environment: environment.ID, kind: api.BoxVersion}),
		e.s.store.setBoxCredentials("two-v1", []string{}),
		e.s.store.addTemplate(api.Template{Environment: environment.ID, Version: 1, Box: "two-v1", Commits: map[string]string{api.RootPath: "c1"}, VCPUs: 1, MemMiB: 1024, Created: time.Now()}),
		e.s.store.addTemplateBuild(environment.ID, 1, "c1", "two-v1"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	made, _, err := e.s.createBoxFromReq(t.Context(), &api.APIToken{Scopes: []string{"admin"}}, createBoxHTTPRequest{ID: "partial", Environment: environment.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(made.Warnings, func(w string) bool { return strings.HasPrefix(w, "github.com/me/lib was added after template v1") }) {
		t.Errorf("warnings %q", made.Warnings)
	}
}

// A dry run says the template lacks the agent its terminal asks for.
func TestDryRunWarnsOfAnAgentTheTemplateLacks(t *testing.T) {
	e, env := failingEnv(t)
	tok := &api.APIToken{Name: "admin", Scopes: []string{"admin"}}
	for agent, want := range map[string]bool{"claude": true, "codex": false} {
		plan, _, err := e.s.planBoxFromReq(t.Context(), tok, createBoxHTTPRequest{Environment: env, Thread: &createThreadOpts{Agent: agent}})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(plan.Warnings, "; "), "wasn't built with "+agent); got != want {
			t.Errorf("%s: warnings %q", agent, plan.Warnings)
		}
	}
}

// What would be ignored is refused, naming the field, and nothing is made.
func TestFieldsThatDontApplyAreRefused(t *testing.T) {
	e, env := failingEnv(t)
	tok := &api.APIToken{Name: "admin", Scopes: []string{"admin"}}
	// A box of an environment that has no repository.
	e.source(t, "plain", env, keys.EgressOpen)
	for field, req := range map[string]createBoxHTTPRequest{
		"vcpus":      {Environment: env, VCPUs: 2},
		"mem_mib":    {Environment: env, MemMiB: 2048},
		"disk_bytes": {Environment: env, DiskBytes: 1 << 30},
		"image":      {Environment: env, Image: "base"},
		"branch":     {Image: "base", Branch: "main"},
		"branch ":    {From: "plain", Branch: "main"},
		"thread.cmd": {Environment: env, Thread: &createThreadOpts{Cmd: "true", Model: "opus"}},
	} {
		req.ID = "no"
		_, status, err := e.s.createBoxWithThread(t.Context(), tok, req)
		// A status of 0 is the error's to say.
		if err == nil || status != http.StatusBadRequest && rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: %d %v", field, status, err)
		}
		if req.Thread == nil && req.Environment != "" {
			if _, _, err := e.s.planBoxFromReq(t.Context(), tok, req); err == nil || !strings.Contains(err.Error(), field) {
				t.Errorf("%s, dry run: %v", field, err)
			}
		}
		if _, err := e.s.store.box("no"); err == nil {
			t.Fatalf("%s: a box was made", field)
		}
	}
}

// The size and image chosen for a new environment are in its recipe, so every
// build has them.
func TestNewEnvironmentKeepsItsSizeAndImage(t *testing.T) {
	s := newTestServer(t)
	create, err := s.planEnvironment(t.Context(), environmentCreateHTTPRequest{Slug: "sized", VCPUs: 3, MemMiB: 6144, DiskGB: 30, Image: "node:22",
		Recipe: map[string]string{"hutch.toml": "version = 1\nsize.cpu = 1\n"}})
	if err != nil {
		t.Fatal(err)
	}
	environment, err := create.register(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.baseWebTemplateParams(environment, environmentTemplateHTTPRequest{})
	if err != nil || p.VCPUs != 3 || p.MemMiB != 6144 || p.DiskBytes != 30<<30 || p.Image != "node:22" {
		t.Fatalf("its next build: %d vCPU, %d MiB, %d disk, image %q, %v", p.VCPUs, p.MemMiB, p.DiskBytes, p.Image, err)
	}
}

func TestUnknownFieldsAreNamed(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{`{"vcpu":1}`, `unknown field "vcpu": did you mean "vcpus"?`},
		{`{"thread":{"agnet":"x"}}`, `unknown field "thread.agnet": did you mean "thread.agent"?`},
		{`{"zebra":1}`, `unknown field "zebra": the fields here are branch, `},
		{`{"ID":"a","Environment":"b"}`, ""},
	} {
		var req createBoxHTTPRequest
		err := api.DecodeStrict([]byte(c.body), &req)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.HasPrefix(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.body, err, c.want)
		}
	}
}
