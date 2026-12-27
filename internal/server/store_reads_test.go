package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Nothing that only reads waits for a change being made, however long its flush
// takes (HUTCH-384). The open transaction holds what a flush holds.
func TestReadsDontWaitForAWrite(t *testing.T) {
	s := newTestServer(t)
	if err := s.store.ensureWorker("a", "a"); err != nil {
		t.Fatal(err)
	}
	box := said("x", api.BoxAsleep, 1, 1)
	box.Worker = "a"
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.writeDB.Exec(`UPDATE workers SET ssh = 'host'`); err != nil {
		t.Fatal(err)
	}
	get := adminAPI(t, s)
	// A token used within the last minute isn't written again.
	get("GET", "/v1/boxes", "", http.StatusOK)
	hello, _ := json.Marshal(api.Handshake{Protocol: api.Protocol, SSH: "host"})
	if _, err := s.hello(t.Context(), hello, nil); err != nil {
		t.Fatal(err)
	}

	tx, err := s.store.writeDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE workers SET cpus = 1`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		get("GET", "/v1/boxes", "", http.StatusOK)
		get("GET", "/v1/boxes/x", "", http.StatusOK)
		get("GET", "/v1/environments", "", http.StatusOK)
		get("GET", "/v1/operations", "", http.StatusOK)
		get("GET", "/v1/boxes/x/shares", "", http.StatusOK)
		// What every command does first: hello, then the config.
		if _, err := s.hello(t.Context(), hello, nil); err != nil {
			t.Error(err)
		}
		if _, err := s.configGet(t.Context(), nil, nil); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("a read waited for a write")
	}
	tx.Rollback()
	<-done
}

// A terminal opens while a change is being made: what's kept of it can follow.
func TestAttachDoesntWaitForAWrite(t *testing.T) {
	l := newOrderLead(t)
	box := said("x", api.BoxRunning, 1, 1)
	l.answer("a", box)
	near, far := net.Pipe()
	lead, err := yamux.Client(near, nil)
	if err != nil {
		t.Fatal(err)
	}
	machine, err := yamux.Server(far, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lead.Close()
	defer machine.Close()
	go func() {
		for {
			conn, err := machine.Accept()
			if err != nil {
				return
			}
			go func() {
				conn.Read(make([]byte, 4096))
				conn.Write([]byte("screen"))
			}()
		}
	}()
	l.s.mu.Lock()
	l.s.workers = map[string]*workerConn{"a": {id: "a", sess: lead}}
	l.s.mu.Unlock()
	tx, err := l.s.store.writeDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	client, server := net.Pipe()
	defer client.Close()
	go l.s.relayBoxStream(t.Context(), "x", api.BoxAttach, api.AttachParams{ID: "x", N: 1}, server, true, api.BoxAttach, "1")
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 6)); err != nil {
		t.Errorf("the terminal waited for a write: %v", err)
	}
}

// A machine that connects while one of its boxes is being removed doesn't bring
// the box back.
func TestReconcileWaitsForARemoval(t *testing.T) {
	l := newOrderLead(t)
	box := said("x", api.BoxAsleep, 1, 1)
	l.answer("a", box)
	tx, err := l.s.store.writeDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := deleteBoxIn(tx, "x", "removed"); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, func() { tx.Commit() })
	near, far := net.Pipe()
	lead, err := yamux.Client(near, nil)
	if err != nil {
		t.Fatal(err)
	}
	machine, err := yamux.Server(far, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lead.Close()
	defer machine.Close()
	go rpc.Serve(context.Background(), machine, rpc.Mux{api.BoxRename: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
		return said("x-returned", api.BoxAsleep, 1, 2), nil
	}}, nil)
	keep, _ := l.s.reconcile(t.Context(), &workerConn{id: "a", sess: lead}, []api.Box{box})
	if len(keep) != 1 || keep[0].ID != "x-returned" {
		t.Errorf("kept %+v, want the old copy under a name of its own", keep)
	}
}

// What was written is read back at once, by the writer and by whoever it tells.
func TestWritesAreReadBack(t *testing.T) {
	s := newTestServer(t)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			told := make(chan int64)
			var readers sync.WaitGroup
			name := fmt.Sprintf("doc%d", i)
			// Never an older one; the writer may have written a newer one since.
			read := func(want int64) {
				if d, err := s.store.config(name); err != nil || d.Version < want {
					t.Errorf("%s: read version %d, wrote %d: %v", name, d.Version, want, err)
				}
			}
			readers.Go(func() {
				for v := range told {
					read(v)
				}
			})
			for v := range int64(20) {
				if _, conflict, err := s.store.putConfig(name, v, "x"); err != nil || conflict {
					t.Errorf("%s: %v, conflict %v", name, err, conflict)
					break
				}
				read(v + 1)
				told <- v + 1
			}
			close(told)
			readers.Wait()
		})
	}
	wg.Wait()
}

func TestReadPoolRefusesWrites(t *testing.T) {
	s := newTestServer(t)
	var n int
	err := s.store.readDB.QueryRow(`INSERT INTO owners (term, n) VALUES (1, 1) RETURNING n`).Scan(&n)
	if err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("readDB wrote: %v", err)
	}
}

func syncMode(t *testing.T, db *sql.DB) (mode string, sync int) {
	t.Helper()
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`PRAGMA synchronous`).Scan(&sync); err != nil {
		t.Fatal(err)
	}
	return mode, sync
}

// The lead's database doesn't flush each commit (1 is NORMAL), and is in WAL
// mode, without which that could damage it: new, opened again as after a kill,
// and as a handover or a restore leaves it.
func TestCommitsWaitForNoFlush(t *testing.T) {
	s := newTestServer(t)
	check := func(when string, st *store) {
		t.Helper()
		if mode, sync := syncMode(t, st.writeDB); mode != "wal" || sync != 1 {
			t.Errorf("%s: journal_mode %s, synchronous %d", when, mode, sync)
		}
	}
	check("new", s.store)
	path := filepath.Join(s.cfg.Dir, "hutch.db")
	again, err := openStore(path, s.store.userKey)
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	check("opened again", again)
	// A handover's and a backup's copies aren't in WAL mode until opened.
	copied := filepath.Join(t.TempDir(), "hutch.db")
	if err := s.store.copyTo(t.Context(), copied); err != nil {
		t.Fatal(err)
	}
	if err := prepareHandover(copied, "a", "addr", 2); err != nil {
		t.Fatal(err)
	}
	taken, err := openStore(copied, s.store.userKey)
	if err != nil {
		t.Fatal(err)
	}
	defer taken.close()
	check("a copy", taken)
}

// A write by onDisk leaves the connection as it found it, however it ends.
func TestOnDiskRestoresTheConnection(t *testing.T) {
	s := newTestServer(t)
	for name, write := range map[string]func(*sql.Tx) error{
		"success": func(*sql.Tx) error { return nil },
		"error":   func(*sql.Tx) error { return errors.New("no") },
		"panic":   func(*sql.Tx) error { panic("no") },
	} {
		func() {
			defer func() { recover() }()
			_ = s.store.onDisk(write)
		}()
		if _, sync := syncMode(t, s.store.writeDB); sync != 1 {
			t.Errorf("after %s: synchronous %d", name, sync)
		}
	}
}

// A secret, and a change that takes access away, is on disk before its write
// returns; other writes aren't flushed.
// strace says which: the test runs itself under it.
func TestSecretWritesSync(t *testing.T) {
	if dir := os.Getenv("HUTCH_SYNC_DIR"); dir != "" {
		st, err := openStore(filepath.Join(dir, "hutch.db"), durable.NewKey())
		if err != nil {
			t.Fatal(err)
		}
		mark := func(s string) { os.Open(filepath.Join(dir, "mark-"+s)) }
		// The WAL's first sync is its own.
		st.event("", "first", "")
		if err := errors.Join(st.ensureWorker("w", "w"), st.putBox(api.Box{ID: "b", Worker: "w", Created: time.Now()})); err != nil {
			t.Fatal(err)
		}
		write := func(name string, f func() error) {
			mark(name)
			if err := f(); err != nil {
				t.Fatal(err)
			}
		}
		write("plain", func() error { st.event("", "plain", ""); return nil })
		write("layer-plain", func() error {
			return st.putLayerParts(map[string][]byte{selectionPart("default", "codex"): []byte("{}")})
		})
		write("layer-secret", func() error {
			return st.putLayerParts(map[string][]byte{loginFilesPart("default", "codex"): []byte("{}")})
		})
		write("environment-secret", func() error {
			_, err := st.addEnvironment(api.Environment{ID: "env_a", Slug: "a"}, false)
			if err == nil {
				err = st.putEnvironmentSecrets("env_a", "d", []byte("x"))
			}
			return err
		})
		write("token", func() error { return st.createAPIToken(api.APIToken{ID: "t"}, "h") })
		write("session", func() error { return st.createAPIToken(api.APIToken{ID: "s", Session: true}, "s") })
		write("environment-removed", func() error {
			_, err := st.decide(func(tx *sql.Tx) ([]intent, error) { return nil, deleteEnvironmentIn(tx, "env_a") })
			return err
		})
		write("box-network", func() error { return st.setBoxNetwork("b", keys.EgressDeny, nil, "") })
		write("box-logins", func() error { return st.switchBoxCredentials("b", nil) })
		write("environment-profile", func() error {
			_, err := st.addEnvironment(api.Environment{ID: "env_b", Slug: "b"}, false)
			return errors.Join(err, st.setEnvironmentProfile("env_b", "p"))
		})
		write("profile-removed", func() error { return st.removeProfile("p", []byte("{}"), nil) })
		write("create-intent", func() error {
			return st.putCreate(intent{id: "c", kind: intentCreate, target: "new", worker: "w"}, true)
		})
		write("create-set-up", func() error { return st.updateIntent(intent{id: "c", kind: intentOnCreate, worker: "w"}) })
		// A lost move leaves a copy in the bucket above the box's own, and a
		// lost record of one leaves a restart to remove the only copy left.
		move := intent{id: "m", kind: intentMove, target: "b", worker: "w"}
		write("build-started", func() error { return st.dropIntentOnDisk("c") })
		write("move-intent", func() error { return st.putIntent(move) })
		write("move-recorded", func() error { return st.recordMove(move, api.Box{ID: "b", Worker: "w", Created: time.Now()}) })
		write("box-removed", func() error { return st.deleteBox("b", "") })
		write("machine-removed", func() error { return st.setWorkerGone("w") })
		write("config", func() error {
			_, conflict, err := st.putConfig("machine", 0, "")
			if conflict {
				t.Fatal("a conflict in an empty database")
			}
			return err
		})
		write("plain-after", func() error { st.event("", "plain", ""); return nil })
		mark("end")
		return
	}
	skip := t.Skipf
	if os.Getenv("CI") != "" {
		skip = t.Fatalf
	}
	if _, err := exec.LookPath("strace"); err != nil {
		skip("needs strace")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "strace")
	cmd := exec.Command("strace", "-f", "-qq", "-e", "trace=fsync,fdatasync,openat", "-o", log, os.Args[0], "-test.run=^TestSecretWritesSync$")
	cmd.Env = append(os.Environ(), "HUTCH_SYNC_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "ptrace") || strings.Contains(string(out), "PTRACE") {
			skip("strace isn't allowed: %s", out)
		}
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	synced := map[string]bool{}
	at := ""
	for line := range strings.Lines(string(data)) {
		if _, rest, ok := strings.Cut(line, dir+"/mark-"); ok {
			at, _, _ = strings.Cut(rest, `"`)
		} else if at != "" && strings.Contains(line, "sync(") {
			synced[at] = true
		}
	}
	for name, want := range map[string]bool{"plain": false, "layer-plain": false, "layer-secret": true, "environment-secret": true, "token": true, "session": false, "environment-removed": true,
		"box-network": true, "box-logins": true, "environment-profile": true, "profile-removed": true, "box-removed": true, "create-intent": true, "create-set-up": true, "build-started": true, "move-intent": true, "move-recorded": true, "machine-removed": true, "config": true, "plain-after": false} {
		if synced[name] != want {
			t.Errorf("%s: synced %v, want %v", name, synced[name], want)
		}
	}
}

// Requests that always overlap keep SQLite from starting the WAL over.
func TestWALIsTrimmedUnderConstantReads(t *testing.T) {
	st := newTestServer(t).store
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 * readConns {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					var n sql.NullInt64
					if err := st.readDB.QueryRow(`SELECT sum(length(message)) FROM events`).Scan(&n); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	defer wg.Wait()
	defer close(stop)
	size := func() int64 {
		fi, err := os.Stat(st.path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	for size() < 1<<20 {
		st.event("", "load", strings.Repeat("x", 4000))
	}
	// One try gives up after a second of reads; hutchd tries again every minute.
	eventually(t, "the WAL isn't trimmed", func() bool {
		st.trimWAL(1 << 20)
		return size() == 0
	})
}
