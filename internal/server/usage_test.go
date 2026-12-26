package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// hutch auth usage counts what workers' keys proxies saw, where boxes' requests
// go, not only the lead's own proxy (MOU-96).
func TestAuthUsageFromWorkers(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "a", Online: true}, rpc.Mux{})
	serveWorker(t, s, "w2", api.Worker{ID: "w2", Name: "b", Online: true}, rpc.Mux{})
	now := time.Now().UTC()
	report := func(worker string, u ...keys.Usage) {
		t.Helper()
		raw, _ := json.Marshal(api.Report{Usage: u})
		if _, err := s.workerMux(worker)[api.WorkerReport](t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	report("w1", keys.Usage{Box: "x", Login: "provider/vercel", Requests: 2, InputTokens: 10, OutputTokens: 3, LastUsed: now})
	report("w2", keys.Usage{Box: "x", Login: "provider/vercel", Requests: 1, Errors: 1, LastUsed: now.Add(time.Minute)})
	// A later report replaces the worker's earlier counts; it doesn't add to them.
	report("w1", keys.Usage{Box: "x", Login: "provider/vercel", Requests: 3, InputTokens: 12, OutputTokens: 4, LastUsed: now})

	res, err := s.authUsage(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	u := res.(api.AuthUsageResult).Usage
	if len(u) != 1 || u[0].Requests != 4 || u[0].Errors != 1 || u[0].InputTokens != 12 || u[0].OutputTokens != 4 || !u[0].LastUsed.Equal(now.Add(time.Minute)) {
		t.Fatalf("usage = %+v", u)
	}
}

// With nothing counted yet, as after a restart, usage is [] in JSON, not null,
// which the console's logins page can't read (HUTCH-209).
func TestAuthUsageEmptyIsList(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.authUsage(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"usage":[]`) {
		t.Fatalf("usage = %s", raw)
	}
}

// A box carries its usage, and the event stream sends a box's new usage at most
// every api.UsageEvery, its latest once that has passed (MOU-20).
func TestBoxUsage(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "a", Online: true}, rpc.Mux{})
	if err := s.store.putBox(api.Box{ID: "x", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	report := func(requests int64) []api.Box {
		t.Helper()
		raw, _ := json.Marshal(api.Report{Usage: []keys.Usage{{Box: "x", Login: "claude", Requests: requests, InputTokens: 10 * requests, OutputTokens: 2, LastUsed: time.Now()}}})
		if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
		boxes, err := s.boxList(t.Context(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return boxes.([]api.Box)
	}
	boxes := report(1)
	if len(boxes) != 1 || len(boxes[0].Usage) != 1 || boxes[0].Usage[0].Login != "claude" || boxes[0].Usage[0].Requests != 1 || boxes[0].Usage[0].InputTokens != 10 {
		t.Fatalf("box usage = %+v", boxes)
	}

	h := newHub()
	ch, _ := h.subscribe()
	usageEvents := func() (n int, last []api.BoxUsage) {
		for {
			select {
			case e := <-ch:
				if e.Type == api.EventUsage {
					n, last = n+1, e.Usage
				}
			default:
				return
			}
		}
	}
	h.update(boxes, nil)
	if n, u := usageEvents(); n != 1 || u[0].Requests != 1 {
		t.Fatalf("first usage: %d events, %+v", n, u)
	}
	h.update(report(2), nil)
	if n, _ := usageEvents(); n != 0 {
		t.Fatalf("%d usage events within api.UsageEvery", n)
	}
	h.usage["x"] = sentUsage{h.usage["x"].usage, time.Now().Add(-api.UsageEvery)}
	h.update(report(3), nil)
	if n, u := usageEvents(); n != 1 || u[0].Requests != 3 {
		t.Fatalf("after api.UsageEvery: %d events, %+v", n, u)
	}
}

// A box's last git report outlives hutchd: after a restart, a sleeping box that
// had unpushed work is still refused by rm without force (MOU-123).
func TestGitStatusSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "a", Online: true}, rpc.Mux{})
	x := api.Box{ID: "x", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}
	if err := s.store.putBox(x); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(api.Report{Boxes: []api.BoxReport{{
		Box: x,
		Git: &guestproto.GitStatus{Branch: "main", Unpushed: 2, Changes: 1},
	}}})
	if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}

	s2, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	rm, _ := json.Marshal(api.RmParams{ID: "x"})
	if _, err := s2.boxRm(t.Context(), rm, nil); err == nil || !strings.Contains(err.Error(), "2 unpushed commits and 1 uncommitted file") {
		t.Fatalf("rm after restart = %v", err)
	}
	boxes, err := s2.boxList(t.Context(), nil, nil)
	if err != nil || len(boxes.([]api.Box)) != 1 || boxes.([]api.Box)[0].Unpushed != 2 {
		t.Fatalf("list after restart = %+v, %v", boxes, err)
	}
}
