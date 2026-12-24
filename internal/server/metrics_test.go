package server

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestWorkerMetricsRingBufferRetention(t *testing.T) {
	s := newTestServer(t)
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "host1", Online: true}, rpc.Mux{})

	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	// Record 1h10m of samples spaced 5m apart -> oldest 2 (>1h old) must be evicted.
	for i := 0; i <= 14; i++ {
		at := base.Add(time.Duration(i*5) * time.Minute)
		s.recordWorkerMetrics("w1", at, api.Disk{Total: 100 << 30, Free: 50 << 30}, 16384, 8192,
			&api.LoadAvg{Load1: float64(i) * 0.1}, &api.MemoryPressure{SomeAvg10: 1.0})
	}
	res, err := s.machineMetrics("w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Samples) != 13 {
		t.Fatalf("len(Samples) = %d, want 13 (1h window)", len(res.Samples))
	}
	if !res.Samples[0].At.Equal(base.Add(10 * time.Minute)) {
		t.Fatalf("oldest sample at %v, want %v", res.Samples[0].At, base.Add(10*time.Minute))
	}

	// Verify maxMetricSamples cap even when all samples fall inside 1 hour.
	for i := 0; i < maxMetricSamples+50; i++ {
		at := base.Add(71*time.Minute + time.Duration(i)*time.Second)
		s.recordWorkerMetrics("w1", at, api.Disk{Total: 100 << 30, Free: 50 << 30}, 16384, 8192,
			&api.LoadAvg{Load1: float64(i)}, nil)
	}
	res, err = s.machineMetrics("w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Samples) != maxMetricSamples {
		t.Fatalf("len(Samples) = %d, want %d cap", len(res.Samples), maxMetricSamples)
	}
	if res.Samples[len(res.Samples)-1].Load.Load1 != float64(maxMetricSamples+49) {
		t.Fatalf("latest Load1 = %v, want %v", res.Samples[len(res.Samples)-1].Load.Load1, float64(maxMetricSamples+49))
	}
}

func TestWorkerMetricsThresholdsAndHysteresis(t *testing.T) {
	s := newTestServer(t)
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "alpha", Online: true}, rpc.Mux{})

	ch, _ := s.events.subscribe()
	defer s.events.unsubscribe(ch)

	drainThresholds := func() []api.MachineThresholdEvent {
		var out []api.MachineThresholdEvent
		for {
			select {
			case ev := <-ch:
				if ev.Type == api.EventMachineThreshold && ev.MachineThreshold != nil {
					out = append(out, *ev.MachineThreshold)
				}
			default:
				return out
			}
		}
	}

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	push := func(step int, psi float64, diskUsedPct float64) {
		total := int64(1000)
		used := int64(diskUsedPct * 10)
		free := total - used
		s.recordWorkerMetrics("w1", t0.Add(time.Duration(step)*5*time.Second),
			api.Disk{Total: total, Free: free, Used: used, UsedPct: diskUsedPct},
			16384, 8192, &api.LoadAvg{Load1: 1.0}, &api.MemoryPressure{SomeAvg10: psi})
	}

	// Below thresholds: no events.
	push(0, 2.0, 50.0)
	push(1, 9.9, 89.9)
	if got := drainThresholds(); len(got) != 0 {
		t.Fatalf("below threshold events = %+v, want none", got)
	}

	// Cross PSI >= 10% and disk >= 90%: fires one high event each.
	push(2, 12.5, 91.0)
	got := drainThresholds()
	if len(got) != 2 {
		t.Fatalf("crossing events = %+v, want 2", got)
	}
	if got[0].Resource != "memory_pressure" || got[0].State != "high" || got[0].Machine != "alpha" {
		t.Fatalf("event[0] = %+v", got[0])
	}
	if got[1].Resource != "disk" || got[1].State != "high" || got[1].Machine != "alpha" {
		t.Fatalf("event[1] = %+v", got[1])
	}

	// Still elevated or inside hysteresis band (PSI > 5%, disk > 85%): no spam!
	push(3, 18.0, 93.0)
	push(4, 7.5, 87.0)
	push(5, 5.1, 85.1)
	if got := drainThresholds(); len(got) != 0 {
		t.Fatalf("hysteresis band events = %+v, want none", got)
	}

	// Drop to recovery thresholds (PSI <= 5%, disk <= 85%): fires recovered once each.
	push(6, 5.0, 85.0)
	got = drainThresholds()
	if len(got) != 2 {
		t.Fatalf("recovery events = %+v, want 2", got)
	}
	if got[0].Resource != "memory_pressure" || got[0].State != "recovered" {
		t.Fatalf("recovery[0] = %+v", got[0])
	}
	if got[1].Resource != "disk" || got[1].State != "recovered" {
		t.Fatalf("recovery[1] = %+v", got[1])
	}

	// Crossing again fires high again.
	push(7, 15.0, 80.0)
	got = drainThresholds()
	if len(got) != 1 || got[0].Resource != "memory_pressure" || got[0].State != "high" {
		t.Fatalf("re-trigger events = %+v", got)
	}
}

func TestHTTPWorkerMetricsAndEventsAuth(t *testing.T) {
	s := newTestServer(t)
	serveWorker(t, s, "w1", api.Worker{
		ID:          "w1",
		Name:        "vps-1",
		Online:      true,
		CPUs:        4,
		MemMiB:      8192,
		Disk:        api.Disk{Total: 100 << 30, Free: 60 << 30, Used: 40 << 30, UsedPct: 40},
		Load:        &api.LoadAvg{Load1: 0.5, Load5: 0.4, Load15: 0.3},
		MemPressure: &api.MemoryPressure{SomeAvg10: 0.1, FullAvg10: 0.0},
	}, rpc.Mux{})

	// Push one WorkerMetrics RPC sample and one WorkerReport sample.
	rawM, _ := json.Marshal(api.WorkerMetricsParams{
		At:           time.Now().UTC().Add(-5 * time.Second),
		Disk:         api.Disk{Total: 100 << 30, Free: 55 << 30, Used: 45 << 30, UsedPct: 45},
		MemTotal:     8192,
		MemAvailable: 4096,
		Load:         &api.LoadAvg{Load1: 1.25, Load5: 0.9, Load15: 0.5},
		MemPressure:  &api.MemoryPressure{SomeAvg10: 3.5, FullAvg10: 0.2},
	})
	if _, err := s.workerMux("w1")[api.WorkerMetrics](t.Context(), rawM, nil); err != nil {
		t.Fatal(err)
	}
	rawR, _ := json.Marshal(api.Report{
		Disk:         api.Disk{Total: 100 << 30, Free: 50 << 30, Used: 50 << 30, UsedPct: 50},
		MemTotal:     8192,
		MemAvailable: 3072,
		Load:         &api.LoadAvg{Load1: 2.1, Load5: 1.3, Load15: 0.7},
		MemPressure:  &api.MemoryPressure{SomeAvg10: 4.0, FullAvg10: 0.5},
	})
	if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), rawR, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := s.store.addTestEnvironment("github.com/acme/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	makeTok := func(name string, scopes []string, environment string) string {
		raw, _ := json.Marshal(api.TokenCreateParams{Name: name, Scopes: scopes, Environment: environment})
		res, err := s.tokenCreate(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.TokenCreateResult).Secret
	}
	readerTok := makeTok("reader", []string{"boxes:read", "events"}, "")
	projAdminTok := makeTok("environment-admin", []string{"admin"}, "github.com/acme/alpha")

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// GET /v1/workers returns live Load, MemPressure, Disk, and UsedMiB.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers", readerTok, nil)
	var workers []api.Worker
	if err := json.NewDecoder(resp.Body).Decode(&workers); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(workers) != 1 {
		t.Fatalf("GET /v1/workers = %d, %+v", resp.StatusCode, workers)
	}
	if workers[0].Load == nil || workers[0].Load.Load1 != 2.1 || workers[0].MemPressure == nil || workers[0].MemPressure.SomeAvg10 != 4.0 {
		t.Fatalf("worker live telemetry missing: %+v", workers[0])
	}
	if workers[0].UsedMiB != 5120 || workers[0].Disk.UsedPct != 50 {
		t.Fatalf("worker memory/disk = used:%d disk:%+v", workers[0].UsedMiB, workers[0].Disk)
	}

	// GET /v1/workers/w1/metrics succeeds for boxes:read non-environment token.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers/w1/metrics", readerTok, nil)
	var mresp api.WorkerMetricsResponse
	if err := json.NewDecoder(resp.Body).Decode(&mresp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || mresp.WorkerID != "w1" || len(mresp.Samples) != 2 {
		t.Fatalf("GET /v1/workers/w1/metrics = %d %+v", resp.StatusCode, mresp)
	}

	// Environment-scoped token (even admin) is refused with 403.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers/w1/metrics", projAdminTok, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("environment token GET /v1/workers/w1/metrics = %d, want 403", resp.StatusCode)
	}

	// Unknown worker returns 404.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers/unknown/metrics", readerTok, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown worker GET /v1/workers/unknown/metrics = %d, want 404", resp.StatusCode)
	}

	// Subscribe to /v1/events with machine token vs environment token and trigger a threshold crossing.
	openSSE := func(tok string) (*http.Response, func()) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/v1/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/events status = %d", r.StatusCode)
		}
		return r, func() { _ = r.Body.Close() }
	}
	evResp, closeEv := openSSE(readerTok)
	defer closeEv()
	projEvResp, closeProjEv := openSSE(projAdminTok)
	defer closeProjEv()

	machineEvs := make(chan string, 32)
	projEvs := make(chan string, 32)
	readSSE := func(r *http.Response, out chan<- string) {
		sc := bufio.NewScanner(r.Body)
		for sc.Scan() {
			if line, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				out <- line
			}
		}
	}
	go readSSE(evResp, machineEvs)
	go readSSE(projEvResp, projEvs)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-machineEvs:
			if ev == "synced" {
				goto synced
			}
		case <-deadline:
			t.Fatal("timed out waiting for synced")
		}
	}
synced:

	// Trigger a memory pressure threshold crossing via WorkerMetrics RPC.
	rawHigh, _ := json.Marshal(api.WorkerMetricsParams{
		At:           time.Now().UTC(),
		Disk:         api.Disk{Total: 100 << 30, Free: 50 << 30},
		MemTotal:     8192,
		MemAvailable: 2048,
		Load:         &api.LoadAvg{Load1: 3.0},
		MemPressure:  &api.MemoryPressure{SomeAvg10: 25.0, FullAvg10: 5.0},
	})
	if _, err := s.workerMux("w1")[api.WorkerMetrics](t.Context(), rawHigh, nil); err != nil {
		t.Fatal(err)
	}

	gotMachineThreshold := false
	deadline = time.After(2 * time.Second)
	for !gotMachineThreshold {
		select {
		case ev := <-machineEvs:
			if ev == string(api.EventMachineThreshold) {
				gotMachineThreshold = true
			}
		case <-deadline:
			t.Fatal("machine token did not receive machine_threshold event")
		}
	}

	select {
	case ev := <-projEvs:
		if ev == string(api.EventMachineThreshold) || ev == string(api.EventWorker) {
			t.Fatalf("environment-scoped token leaked machine event %q", ev)
		}
	case <-time.After(150 * time.Millisecond):
	}
}
