package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// forkEnvironment makes a box of p's environment as hutch new does, taking the
// Git work of src when there is one.
func (s *Server) forkEnvironment(ctx context.Context, p api.ForkParams, src api.Box, stdout, stderr io.Writer) (api.Box, error) {
	n := &newBox{ForkParams: p, source: src}
	n.FromBox = src.ID
	unpin, err := s.newFromTemplate(n)
	if err != nil {
		return api.Box{}, err
	}
	defer unpin()
	b, _, err := s.makeBox(ctx, n, stdout, stderr)
	return b, err
}

// forkEnvironmentBox copies the box p.Source, past the checks of its request.
func (s *Server) forkEnvironmentBox(ctx context.Context, _ *workerConn, _ api.Box, p api.ForkParams, stderr io.Writer) (api.Box, error) {
	// Its caller has already checked the logins; this one asks for none in particular.
	if p.Credentials == nil {
		p.Credentials = []string{"*"}
	}
	n := &newBox{ForkParams: p}
	if err := s.newCopy(n); err != nil {
		return api.Box{}, err
	}
	b, _, err := s.makeBox(ctx, n, io.Discard, stderr)
	return b, err
}

// A template box that fails part way through starting from a version is
// removed: the next call makes it again instead of returning it as ready.
func TestHalfMadeTemplateBoxIsRemoved(t *testing.T) {
	e := &copyEnv{s: newTestServer(t)}
	serveWorkerWithStreams(t, e.s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		// The box exists; setting it up doesn't work.
		api.BoxExec: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return rpc.ExitCode(1), nil },
	}, nil)
	env := e.environment(t, "app", "", false)
	githubBox(t, e.s, "app-v1", env, api.BoxAsleep)
	for _, err := range []error{
		e.s.store.putMeta("app-v1", boxMeta{environment: env, kind: api.BoxVersion}),
		e.s.store.setBoxCredentials("app-v1", []string{}),
		e.s.store.addTemplate(api.Template{Environment: env, Version: 1, Box: "app-v1", VCPUs: 1, MemMiB: 1024, Created: time.Now()}),
		e.s.store.addTemplateBuild(env, 1, "c1", "app-v1"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	raw := mustJSON(api.TemplateParams{Environment: env})
	for try := 1; try <= 2; try++ {
		if _, err := e.s.templateBox(t.Context(), raw, nil); err == nil {
			t.Fatalf("try %d succeeded, though the box can't be set up", try)
		}
		if _, err := e.s.store.box("app-template"); err == nil {
			t.Fatalf("try %d left the half-made template box", try)
		}
	}
}

// checkpoints counts the checkpoints taken of box id.
func checkpoints(t *testing.T, s *Server, id string) (n int) {
	t.Helper()
	if err := s.store.readDB.QueryRow(`SELECT count(*) FROM events WHERE box_id = ? AND kind = ?`, id, api.BoxSnapshot).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Every way of copying a running box takes what it holds now, unless its last
// snapshot is asked for; a refused copy takes no checkpoint.
func TestCopyOfRunningBoxIsCheckpointed(t *testing.T) {
	e := newCopyEnv(t)
	e.source(t, "src", "", keys.EgressDeny)
	if err := e.s.store.putBox(api.Box{ID: "src", Worker: "w1", State: api.BoxRunning, VCPUs: 1, MemMiB: 1024, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		path  string
		body  map[string]any
		code  int
		takes int
	}{
		{"/v1/boxes", map[string]any{"from": "src"}, 201, 1},
		{"/v1/boxes/src/fork", map[string]any{}, 201, 1},
		{"/v1/snapshots/src@0/restore", map[string]any{}, 200, 1},
		{"/v1/boxes", map[string]any{"from": "src", "from_state": "snapshot"}, 201, 0},
		{"/v1/boxes/src/fork", map[string]any{"from": "snapshot"}, 201, 0},
		{"/v1/boxes", map[string]any{"from": "src", "from_state": "latest"}, 400, 0},
		{"/v1/boxes/src/fork", map[string]any{"from": "latest"}, 400, 0},
		{"/v1/boxes/src/fork", map[string]any{"vcpus": -3}, 400, 0},
		{"/v1/boxes", map[string]any{"image": "base", "from_state": "snapshot"}, 400, 0},
		{"/v1/boxes", map[string]any{"from": "src", "dry_run": true}, 400, 0},
		{"/v1/boxes", map[string]any{"from": "src", "mem_mib": 900000}, 400, 0},
		{"/v1/boxes/src/fork", map[string]any{"vcpus": 900}, 400, 0},
		{"/v1/boxes", map[string]any{"from": "src", "disk_bytes": 1 << 30}, 400, 0},
		{"/v1/boxes", map[string]any{"from": "src", "image": "base"}, 400, 0},
		{"/v1/boxes", map[string]any{"from": "src", "branch": "topic"}, 400, 0},
	} {
		before := checkpoints(t, e.s, "src")
		code, got := e.post(t, e.admin.Secret, tc.path, tc.body)
		if code != tc.code {
			t.Errorf("%d: %s %v = %d %s, want %d", i, tc.path, tc.body, code, got, tc.code)
		}
		if n := checkpoints(t, e.s, "src") - before; n != tc.takes {
			t.Errorf("%d: %s %v took %d checkpoints, want %d", i, tc.path, tc.body, n, tc.takes)
		}
	}
	if boxes, err := e.s.store.boxes(); err != nil || len(boxes) != 6 {
		t.Errorf("boxes = %d, %v: want the source and the five copies made", len(boxes), err)
	}
}

// A box with another's Git work is no looser than that box and takes no login it
// lacks.
func TestFromBoxKeepsItsSourcesLimits(t *testing.T) {
	v := newRepoVM(t, "app")
	v.environment("app", map[string]string{".": "app"})
	v.snapshot("app", map[string]any{})
	// As a box made with no logins from a template that has none.
	e, err := v.s.lookupEnvironment("app")
	if err != nil {
		t.Fatal(err)
	}
	version, err := v.s.store.templates(e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.s.store.setBoxCredentials(version[0].Box, []string{}); err != nil {
		t.Fatal(err)
	}
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "app", "credentials": []string{}}, http.StatusCreated)
	if err := v.s.store.recordBoxNetwork("work", keys.EgressDeny, nil, nil, api.InboundLocked); err != nil {
		t.Fatal(err)
	}
	// Its dry run says what it gets.
	planned := func(from string) (p api.Plan) {
		t.Helper()
		if err := json.Unmarshal(v.call(http.MethodPost, "/v1/boxes", map[string]any{"from_box": from, "dry_run": true}, http.StatusOK), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := planned("work"); p.Egress != keys.EgressDeny || p.Inbound != api.InboundLocked || p.Logins == nil || len(p.Logins) != 0 {
		t.Errorf("planned egress %q, inbound %q, logins %v; want its source's deny, locked, none", p.Egress, p.Inbound, p.Logins)
	}
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "other", "from_box": "work"}, http.StatusCreated)
	if egress, _, inbound := v.s.store.boxNetwork("other"); egress != keys.EgressDeny || inbound != api.InboundLocked {
		t.Errorf("from_box has egress %q, inbound %q; want its source's deny, locked", egress, inbound)
	}
	if creds, err := v.s.store.boxCredentials("other"); err != nil || len(creds) != 0 {
		t.Errorf("from_box holds %v, %v; its source holds nothing", creds, err)
	}
	// Asked for none, over the CLI's RPC too, it gets none.
	if err := v.s.store.setBoxCredentials("work", []string{"claude"}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.s.boxFork(t.Context(), mustJSON(api.ForkParams{FromBox: "work", ID: "none", Credentials: []string{}}), nil); err != nil {
		t.Fatal(err)
	}
	if creds, err := v.s.store.boxCredentials("none"); err != nil || len(creds) != 0 {
		t.Errorf("asked for no logins, from_box holds %v, %v", creds, err)
	}
	if err := v.s.store.setBoxCredentials("work", []string{}); err != nil {
		t.Fatal(err)
	}
	// Your settings limit it as they would any new box of the environment.
	if err := v.s.store.recordBoxNetwork("work", keys.EgressOpen, nil, nil, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.s.store.putConfig("user", 0, "version = 1\nnetwork.egress = \"deny\"\n"); err != nil {
		t.Fatal(err)
	}
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "settled", "from_box": "work"}, http.StatusCreated)
	if egress, _, _ := v.s.store.boxNetwork("settled"); egress != keys.EgressDeny {
		t.Errorf("from_box of an open box has egress %q though your settings deny", egress)
	}
	body := v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "more", "from_box": "work", "credentials": []string{"claude"}}, http.StatusBadRequest)
	if !strings.Contains(string(body), "lacks") {
		t.Errorf("granting a login the source lacks: %s", body)
	}
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"from_box": "work", "credentials": []string{"claude"}, "dry_run": true}, http.StatusBadRequest)
}

// An environment's agents setting wins over yours in what's installed for it.
func TestEnvironmentAgents(t *testing.T) {
	s := newTestServer(t)
	if _, _, err := s.store.putConfig("user", 0, "version = 1\nagents = [\"claude\"]\n"); err != nil {
		t.Fatal(err)
	}
	names := func(toml string) (out []string) {
		install, _ := s.agentsToInstall(agents.Builtin(), []byte(toml))
		for _, a := range install {
			out = append(out, a.Name)
		}
		return out
	}
	if got := names("agents = [\"codex\"]\n"); !slices.Equal(got, []string{"codex"}) {
		t.Errorf("with the environment's: %v", got)
	}
	if got := names(""); !slices.Equal(got, []string{"claude"}) {
		t.Errorf("without one: %v", got)
	}
}
