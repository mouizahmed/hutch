package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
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
