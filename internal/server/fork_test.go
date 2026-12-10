package server

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A fork of a project box is a project box: stored under its own uid, on its
// own branch, with the source's base (MOU-91).
func TestForkProjectBox(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		forks []api.ForkParams
		execs [][]string
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forks = append(forks, p)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: "base", VCPUs: 2, MemMiB: 2048, Created: time.Now().UTC()}, nil
		},
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			execs = append(execs, p.Argv)
			mu.Unlock()
			if len(p.Argv) > 3 && strings.Contains(p.Argv[2], "git switch") {
				stdout, _ := out.Writers()
				_, _ = io.WriteString(stdout, p.Argv[5]+"\n") // the base it was given
			}
			return rpc.ExitCode(0), nil
		},
	}, nil)
	if err := s.store.putBox(api.Box{ID: "src", Worker: "w1", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("src", boxMeta{project: "p1", commit: "abc", version: 3, uid: "b-src"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxGit("src", "hutch/src", "develop"); err != nil {
		t.Fatal(err)
	}

	fork := func(p api.ForkParams) api.Box {
		t.Helper()
		raw, _ := json.Marshal(p)
		res, err := s.boxFork(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.Box)
	}
	all := []string{"*"}
	named := fork(api.ForkParams{Source: "src", ID: "f1", Branch: "feature-x", Credentials: all})
	plain := fork(api.ForkParams{Source: "src", ID: "f2", Credentials: all})

	for _, c := range []struct {
		b      api.Box
		branch string
	}{{named, "feature-x"}, {plain, "hutch/f2"}} {
		if c.b.Project != "p1" || c.b.Branch != c.branch || c.b.Base != "develop" {
			t.Errorf("%s: project %q branch %q base %q, want p1 %s develop", c.b.ID, c.b.Project, c.b.Branch, c.b.Base, c.branch)
		}
		if c.b.UID == "" || c.b.UID == "b-src" {
			t.Errorf("%s: uid %q, want its own", c.b.ID, c.b.UID)
		}
		st, err := s.storeOf(c.b)
		if err != nil || st.Project != "p1" || !strings.HasSuffix(st.Prefix, "/boxes/"+c.b.UID) {
			t.Errorf("%s: storeOf = %+v, %v", c.b.ID, st, err)
		}
		m, _ := s.store.meta(c.b.ID)
		if m.commit != "abc" || m.version != 3 {
			t.Errorf("%s: meta %+v, want the source's commit and version", c.b.ID, m)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range forks {
		if p.Store == nil || p.Store.Project != "p1" || p.Branch != "" {
			t.Errorf("worker got fork %s with store %+v, branch %q", p.ID, p.Store, p.Branch)
		}
	}
	if !slices.ContainsFunc(execs, func(a []string) bool { return len(a) > 4 && a[4] == "feature-x" }) {
		t.Errorf("no exec switched to feature-x: %q", execs)
	}

	raw, _ := json.Marshal(api.ForkParams{Source: "src", ID: "f3", Branch: "-x", Credentials: all})
	if _, err := s.boxFork(t.Context(), raw, nil); err == nil {
		t.Error("fork with branch -x succeeded")
	}
}
