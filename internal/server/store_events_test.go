package server

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/keys"
)

func TestStoreIndexesExist(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	for _, idx := range []string{
		"events_box_id",
		"boxes_worker_id",
		"box_meta_environment_id",
		"template_builds_box_id",
	} {
		var name string
		if err := st.readDB.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Fatalf("missing index %q: %v", idx, err)
		}
	}
}

func TestStoreSyncWorkerBoxesSingleNotifyAndStateSince(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := st.ensureWorker("w1", "worker-1"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	boxes := []api.Box{
		{ID: "b1", State: "running", Image: "base", VCPUs: 2, MemMiB: 1024, Generation: 1, Class: "fc", Created: now},
		{ID: "b2", State: "asleep", Image: "base", VCPUs: 2, MemMiB: 1024, Generation: 1, Class: "fc", Created: now},
	}
	for _, b := range boxes {
		b.Worker = "w1"
		if err := st.putBox(b); err != nil {
			t.Fatal(err)
		}
	}
	var changes atomic.Int64
	st.onChange = func() { changes.Add(1) }
	if err := st.syncWorkerBoxes("w1", boxes, []string{"v1"}); err != nil {
		t.Fatal(err)
	}
	if got := changes.Load(); got != 1 {
		t.Fatalf("syncWorkerBoxes called onChange %d times; want 1", got)
	}
	// Seed state_since to a known past time to verify unchanged state preserves it.
	past := now.Add(-time.Hour)
	if _, err := st.writeDB.Exec(`UPDATE boxes SET state_since = ? WHERE id = 'b1'`, past); err != nil {
		t.Fatal(err)
	}
	boxes[1].State = "running" // state changed for b2; b1 unchanged
	if err := st.syncWorkerBoxes("w1", boxes, nil); err != nil {
		t.Fatal(err)
	}
	if got := changes.Load(); got != 2 {
		t.Fatalf("second syncWorkerBoxes called onChange total %d times; want 2", got)
	}
	since, err := st.statesSince()
	if err != nil {
		t.Fatal(err)
	}
	if !since["b1"].Equal(past) {
		t.Fatalf("b1 state_since changed: got %v, want %v", since["b1"], past)
	}
	if !since["b2"].After(past) {
		t.Fatalf("b2 state_since not updated: got %v", since["b2"])
	}
}

func TestStoreDeleteBoxSingleNotify(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := st.ensureWorker("w1", "worker-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Image: "base", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	copying := intent{id: "c", kind: intentCopy, target: "b1", worker: "w2"}
	if err := errors.Join(st.putIntent(copying), st.copied(copying)); err != nil {
		t.Fatal(err)
	}
	var changes atomic.Int64
	st.onChange = func() { changes.Add(1) }

	if err := st.deleteBox("b1", "removed"); err != nil {
		t.Fatal(err)
	}
	if got := changes.Load(); got != 1 {
		t.Fatalf("deleteBox called onChange %d times; want 1", got)
	}
	if !st.removed(api.Box{ID: "b1"}) {
		t.Fatal("the lead forgot that it had b1")
	}
	ws, err := st.versionWorkers("b1")
	if err != nil || len(ws) != 0 {
		t.Fatalf("versionWorkers after deleteBox: %v, %v", ws, err)
	}
}

func TestStoreDeleteEnvironmentDeletesTemplateBuilds(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if _, err := st.addTestEnvironment("p1", "environment"); err != nil {
		t.Fatal(err)
	}
	if err := st.addTemplate(api.Template{Environment: "p1", Version: 1, Box: "tb1", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := st.addTemplateBuild("p1", 1, "fc-2", "tb2"); err != nil {
		t.Fatal(err)
	}
	if err := st.inTx(func(tx *sql.Tx) error { return deleteEnvironmentIn(tx, "p1") }); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.readDB.QueryRow(`SELECT COUNT(*) FROM template_builds WHERE environment_id = 'p1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("template_builds still has %d orphan rows", n)
	}
}

func TestStoreLayerPartsExactPrefix(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	for _, p := range []string{
		"credentials/a_b",
		"credentials/a_b/mcp",
		"credentials/axb",
		"credentials/a%b",
		"credentials/a123b",
	} {
		if _, _, err := st.putLayerPart(p, -1, []byte("val-"+p)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.layerParts("credentials/a_b")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || string(got["credentials/a_b"].content) != "val-credentials/a_b" || string(got["credentials/a_b/mcp"].content) != "val-credentials/a_b/mcp" {
		t.Fatalf("underscore prefix matched wrong parts: %v", got)
	}
	gotPct, err := st.layerParts("credentials/a%b")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotPct) != 1 || string(gotPct["credentials/a%b"].content) != "val-credentials/a%b" {
		t.Fatalf("percent prefix matched wrong parts: %v", gotPct)
	}
}

func TestStoreMetaReadsUIDAndVersion(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := st.ensureWorker("w1", "worker-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Image: "base", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	want := boxMeta{
		environment: "p1",
		kind:        api.BoxTemplate,
		commits:     map[string]string{api.RootPath: "abc123"},
		uid:         "uid-999",
		verified:    true,
		secrets:     secretRecord{".env": {"sec-digest"}},
		version:     7,
	}
	if err := st.putMeta("b1", want); err != nil {
		t.Fatal(err)
	}
	got, err := st.meta("b1")
	if err != nil {
		t.Fatal(err)
	}
	if got.uid != want.uid || got.version != want.version || got.environment != want.environment {
		t.Fatalf("meta() = %+v; want uid=%q version=%d", got, want.uid, want.version)
	}
}

func TestHubTypedEqualityAndEventStreamCancel(t *testing.T) {
	h := newHub()
	now := time.Now().UTC()
	b := api.Box{
		ID: "b1", Worker: "w1", State: "running", Image: "base", Created: now,
		Threads: []api.Thread{{Box: "b1", N: 1, Title: "t1", Created: now, State: api.ThreadWorking}},
	}
	w := api.Worker{ID: "w1", Name: "worker-1", Online: true, LastSeen: now, Classes: []string{"fc"}}
	h.update([]api.Box{b}, []api.Worker{w})

	ch, start := h.subscribe()
	defer h.unsubscribe(ch)
	if len(start) != 4 { // worker, box, thread, synced
		t.Fatalf("start events = %d; want 4", len(start))
	}

	// Updating with identical data emits nothing.
	h.update([]api.Box{b}, []api.Worker{w})
	select {
	case e := <-ch:
		t.Fatalf("unexpected event for identical update: %+v", e)
	default:
	}

	// Updating thread state emits only EventThread.
	b2 := b
	b2.Threads = []api.Thread{{Box: "b1", N: 1, Title: "t1", Created: now, State: api.ThreadWaiting}}
	h.update([]api.Box{b2}, []api.Worker{w})
	select {
	case e := <-ch:
		if e.Type != api.EventThread || e.Thread.State != api.ThreadWaiting {
			t.Fatalf("got %+v; want EventThread waiting", e)
		}
	default:
		t.Fatal("expected EventThread")
	}

	// eventStream unblocks reader goroutine promptly on ctx cancellation.
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	s := &Server{events: h, store: st, ops: newOpRegistry()}
	h.mu.Lock()
	h.dirty = false
	h.mu.Unlock()
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	// Drain initial start events on client side so eventStream enters select loop.
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := c2.Read(buf); err != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- s.eventStream(ctx, nil, c1)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("eventStream returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("eventStream did not return promptly after ctx cancel")
	}
}

func TestStorePutBoxSetsAndPreservesStateSince(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := st.ensureWorker("w1", "worker-1"); err != nil {
		t.Fatal(err)
	}

	b := api.Box{ID: "b1", Worker: "w1", State: "running", Image: "base", VCPUs: 2, MemMiB: 1024, Generation: 1, Class: "fc", Created: time.Now().UTC()}
	if err := st.putBox(b); err != nil {
		t.Fatal(err)
	}

	var rawSince sql.NullTime
	if err := st.readDB.QueryRow(`SELECT state_since FROM boxes WHERE id = ?`, b.ID).Scan(&rawSince); err != nil {
		t.Fatal(err)
	}
	if !rawSince.Valid {
		t.Fatal("putBox left state_since NULL on insert")
	}

	since1, err := st.statesSince()
	if err != nil {
		t.Fatal(err)
	}
	if !since1[b.ID].Equal(rawSince.Time) {
		t.Fatalf("statesSince()[%q] = %v; want %v", b.ID, since1[b.ID], rawSince.Time)
	}

	// Same-state heartbeat updates updated but must NOT overwrite state_since.
	time.Sleep(15 * time.Millisecond)
	if err := st.putBox(b); err != nil {
		t.Fatal(err)
	}
	since2, err := st.statesSince()
	if err != nil {
		t.Fatal(err)
	}
	if !since2[b.ID].Equal(since1[b.ID]) {
		t.Fatalf("same-state putBox changed state_since: got %v, want %v", since2[b.ID], since1[b.ID])
	}

	// State transition must advance state_since.
	time.Sleep(15 * time.Millisecond)
	b.State = "asleep"
	if err := st.putBox(b); err != nil {
		t.Fatal(err)
	}
	since3, err := st.statesSince()
	if err != nil {
		t.Fatal(err)
	}
	if !since3[b.ID].After(since1[b.ID]) {
		t.Fatalf("state-changing putBox did not advance state_since: got %v, initial %v", since3[b.ID], since1[b.ID])
	}
}

// What a box did just before its removal, recorded after it, doesn't bring the
// box back with its machine's next report.
func TestLateEventLeavesARemovedBoxRemoved(t *testing.T) {
	st := newTestServer(t).store
	b := api.Box{ID: "b", Worker: "w", State: api.BoxAsleep, Created: time.Now()}
	if err := errors.Join(st.ensureWorker("w", "w"), st.putBox(b)); err != nil {
		t.Fatal(err)
	}
	if err := st.deleteBox("b", ""); err != nil {
		t.Fatal(err)
	}
	st.event("b", api.BoxPTY, "after")
	if _, err := st.putReport("w", []api.BoxReport{{Box: b}}, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := st.box("b"); err == nil {
		t.Fatalf("a removed box is back: %+v", b)
	}
}

// A client learns of a network policy changed by someone else from the box's event.
func TestNetworkChangeIsInBoxEvents(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w1", "host1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxNetwork("b1", keys.EgressOpen, nil, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshEvents(); err != nil {
		t.Fatal(err)
	}
	ch, _ := s.events.subscribe()
	defer s.events.unsubscribe(ch)

	for _, want := range []api.Box{
		{Egress: keys.EgressOpen, Inbound: api.InboundLocked},
		{Egress: keys.EgressAllowlist, Domains: []string{"example.com"}, Inbound: api.InboundLocked},
	} {
		if err := s.store.setBoxNetwork("b1", want.Egress, want.Domains, want.Inbound); err != nil {
			t.Fatal(err)
		}
		if err := s.refreshEvents(); err != nil {
			t.Fatal(err)
		}
		select {
		case e := <-ch:
			if e.Type != api.EventBox || e.Box.Egress != want.Egress || e.Box.Inbound != want.Inbound || !slices.Equal(e.Box.Domains, want.Domains) {
				t.Fatalf("event = %+v, box %+v; want %+v", e, e.Box, want)
			}
		default:
			t.Fatalf("no event for %+v", want)
		}
	}
}

func TestSchemaCreatesStoreColumns(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"SELECT cpus, mem_mib, arch, disk_bytes, gone, draining, linked, ssh FROM workers",
		"SELECT ssh FROM link_tokens",
		"SELECT state_since, path, threads, uploaded FROM boxes",
		"SELECT config_changed FROM environments",
		"SELECT params, image, agents FROM templates",
		"SELECT secrets, version, image, agents, uid, owner, isolated, shared FROM box_meta",
		"SELECT status FROM box_git",
		"SELECT profiles, session FROM api_tokens",
		"SELECT environment_id, output FROM operations",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Error(err)
		}
	}
}
