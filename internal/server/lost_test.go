package server

import (
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/link"
)

// rm --lost is only for a machine that's offline, and plain rm only for one
// that's connected. A lost machine's boxes in the bucket stay, to come back
// elsewhere; one never uploaded is forgotten, its only copy on that machine.
func TestRmLost(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	if err := s.store.ensureWorker("w-a", "a"); err != nil {
		t.Fatal(err)
	}
	for _, b := range []struct{ id, uid string }{{"stored", "b-stored"}, {"local", "b-local"}} {
		if err := s.store.putBox(api.Box{ID: b.id, Worker: "w-a", State: "asleep", Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(b.id, boxMeta{environment: "p", uid: b.uid}); err != nil {
			t.Fatal(err)
		}
	}
	store := s.boxStore("p", "b-stored", "")
	st := &durable.Store{Bucket: mem}
	m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
	if err := st.PutManifest(ctx, s.master.EnvironmentKey("p"), durable.ManifestName(store.Prefix, "", 3), m); err != nil {
		t.Fatal(err)
	}
	rm := func(lost bool) error {
		p, _ := json.Marshal(api.MachineRmParams{ID: "w-a", Lost: lost})
		_, err := s.workerRm(ctx, p, nil)
		return err
	}

	left, right := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, _ := yamux.Client(left, cfg)
	defer right.Close()
	s.mu.Lock()
	s.workers["w-a"] = &workerConn{id: "w-a", sess: sess, info: api.Worker{Name: "a"}}
	s.mu.Unlock()
	if err := rm(true); err == nil || !strings.Contains(err.Error(), "isn't lost") {
		t.Fatalf("rm --lost of a connected machine: %v", err)
	}
	s.mu.Lock()
	delete(s.workers, "w-a")
	s.mu.Unlock()
	if err := rm(false); err == nil || !strings.Contains(err.Error(), "rm --lost") {
		t.Fatalf("plain rm of an offline machine: %v", err)
	}
	// Said to be down, but it still writes its heartbeat: refused.
	if err := link.PutAlive(ctx, mem, "w-a", time.Minute); err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(api.MachineRmParams{ID: "w-a", Lost: true, Down: true})
	if _, err := s.workerRm(ctx, p, nil); err == nil || !strings.Contains(err.Error(), "isn't down") {
		t.Fatalf("rm --lost --down of a machine still writing to the bucket: %v", err)
	}
	if err := rm(true); err != nil {
		t.Fatal(err)
	}
	if lost, _ := s.workerLost("w-a"); !lost {
		t.Fatal("the lost machine wasn't removed")
	}
	if b, err := s.store.box("stored"); err != nil || b.Worker != "w-a" {
		t.Fatalf("a box in the bucket: %+v %v, want it kept to restore when used", b, err)
	}
	if _, err := s.store.box("local"); err == nil {
		t.Fatal("a box never uploaded is still listed")
	}
}

// Doctor tells a machine that was added but never connected (its link port
// is likely blocked) from one that went offline.
func TestDoctorNeverConnected(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.enrollWorker("w-new", "new", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.store.enrollWorker("w-old", "old", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w-old", api.Worker{Version: "v0.2.0"}); err != nil {
		t.Fatal(err)
	}
	res, err := s.doctor(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, c := range res.(api.DoctorResult).Checks {
		if c.Name == "state" {
			states[c.Area] = c.Detail
		}
	}
	if !strings.Contains(states["machine new"], "never connected") || !strings.Contains(states["machine old"], "offline since") {
		t.Fatalf("states: %v", states)
	}
}

func TestWorkerHeartbeatSurvivesLeadRestart(t *testing.T) {
	cfg := Config{Dir: t.TempDir()}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("worker", "fixture"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-6 * time.Hour)
	if _, err := s.store.writeDB.Exec(`UPDATE workers SET last_seen = ?, version = 'v0.2.4' WHERE id = 'worker'`, old); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	if _, err := s.workerMux("worker")[api.WorkerReport](t.Context(), json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := restarted.store.workers()
	if err != nil || len(ws) != 1 || ws[0].LastSeen.Before(before) {
		t.Fatalf("last seen after restart: %+v, %v", ws, err)
	}
}

func unreachableEvents(t *testing.T, s *Server) int {
	t.Helper()
	var n int
	if err := s.store.readDB.QueryRow(`SELECT count(*) FROM events WHERE kind = 'unreachable'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLostMachineNoticeAcrossRestarts(t *testing.T) {
	cfg := Config{Dir: t.TempDir()}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putConfig("machine", 0, "[machines]\nlost_notify_after = \"10s\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w-local", "local"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.enrollWorker("w-gone", "gone", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setWorkerGone("w-gone"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.enrollWorker("w-remote", "remote", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w-remote", api.Worker{Name: "remote", Version: "v0.3.0"}); err != nil {
		t.Fatal(err)
	}

	// Old last_seen on all three, but just after start the grace period holds back notices.
	old := time.Now().UTC().Add(-time.Hour)
	for _, id := range []string{"w-local", "w-gone", "w-remote"} {
		if _, err := s.store.writeDB.Exec(`UPDATE workers SET last_seen = ? WHERE id = ?`, old, id); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now().UTC()
	if wait := s.notifyLostIfDue(started, started.Add(5*time.Second)); wait > 5*time.Second {
		t.Fatalf("grace wait = %s, want <= 5s", wait)
	}
	if n := unreachableEvents(t, s); n != 0 {
		t.Fatalf("notified during start grace: %d events", n)
	}

	// After grace, connected remote is not notified; disconnected remote is notified once.
	afterGrace := started.Add(10 * time.Second)
	s.mu.Lock()
	s.workers["w-remote"] = &workerConn{id: "w-remote", info: api.Worker{Name: "remote"}}
	s.mu.Unlock()
	s.notifyLostIfDue(started, afterGrace)
	if n := unreachableEvents(t, s); n != 0 {
		t.Fatalf("notified a connected machine: %d events", n)
	}
	s.mu.Lock()
	delete(s.workers, "w-remote")
	s.mu.Unlock()

	// Fresh last_seen shrinks wait to the remaining time instead of waiting a full minute.
	recent := afterGrace.Add(-3 * time.Second)
	if _, err := s.store.writeDB.Exec(`UPDATE workers SET last_seen = ? WHERE id = 'w-remote'`, recent); err != nil {
		t.Fatal(err)
	}
	if wait := s.notifyLostIfDue(started, afterGrace); wait > 7*time.Second {
		t.Fatalf("wait = %s, want <= 7s", wait)
	}
	if n := unreachableEvents(t, s); n != 0 {
		t.Fatalf("notified before lost_notify_after: %d events", n)
	}

	// Past lost_notify_after: notifies exactly once (local and gone are skipped).
	s.notifyLostIfDue(started, recent.Add(10*time.Second))
	if n := unreachableEvents(t, s); n != 1 {
		t.Fatalf("events after first outage = %d, want 1", n)
	}

	// Simulate lead restart: notice is stored in DB, so it is not repeated.
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	restarted.notifyLostIfDue(recent.Add(20*time.Second), recent.Add(40*time.Second))
	if n := unreachableEvents(t, restarted); n != 1 {
		t.Fatalf("events after lead restart = %d, want 1", n)
	}

	// Worker reconnects (clears lost_notified) and goes away a second time: notifies again.
	if err := restarted.store.workerSeen("w-remote", api.Worker{Name: "remote"}); err != nil {
		t.Fatal(err)
	}
	second := recent.Add(time.Minute)
	if _, err := restarted.store.writeDB.Exec(`UPDATE workers SET last_seen = ? WHERE id = 'w-remote'`, second); err != nil {
		t.Fatal(err)
	}
	restarted.notifyLostIfDue(second, second.Add(10*time.Second))
	if n := unreachableEvents(t, restarted); n != 2 {
		t.Fatalf("events after second outage = %d, want 2", n)
	}
}
