//go:build linux

package worker_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/agent"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/server"
	"github.com/mouizahmed/hutch/internal/worker"
)

const (
	passphrase = "recovery passphrase"
	version    = "v1.17.0"
)

// s3 is a fake bucket that can hold every chunk write until it's let go, and
// counts what boxes and templates write.
type s3 struct {
	*bucket.FakeS3
	mu      sync.Mutex
	hold    chan struct{}
	held    int
	backups int
}

func newS3(t *testing.T) *s3 {
	f := &s3{FakeS3: bucket.NewFakeS3()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		hold := f.hold
		if r.Method == http.MethodPut && (strings.Contains(r.URL.Path, "/boxes/") || strings.Contains(r.URL.Path, "/templates/")) {
			f.backups++
		}
		if hold != nil && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunks/") {
			f.held++
		} else {
			hold = nil
		}
		f.mu.Unlock()
		if hold != nil {
			// The body is read first: a client that gives up is only seen then.
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.Config.Endpoint = srv.URL
	return f
}

func (f *s3) count() (held, backups int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held, f.backups
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func machine(t *testing.T) *worker.Worker {
	t.Helper()
	w := &worker.Worker{Root: t.TempDir(), FCVersion: version}
	w.FakeRuntime()
	bin := filepath.Join(w.Root, "firecracker", version, "firecracker")
	must(t, os.MkdirAll(filepath.Dir(bin), 0o755))
	must(t, os.WriteFile(bin, nil, 0o755))
	must(t, os.MkdirAll(filepath.Join(w.Root, "boxes"), 0o755))
	return w
}

// proxy carries the linked machine's connections, so that stopping the lead can
// cut them, as a process ending does.
type proxy struct {
	mu    sync.Mutex
	conns []net.Conn
}

func (p *proxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

func (p *proxy) listen(t *testing.T, host, to string) string {
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	must(t, err)
	t.Cleanup(func() { ln.Close(); p.cut() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, in, out)
			p.mu.Unlock()
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
	return ln.Addr().String()
}

// cluster is a lead with its own machine and a linked one, on real connections.
type cluster struct {
	t           *testing.T
	dir, socket string
	nearID      string
	near, far   *worker.Worker
	farDir      link.Dir
	lead        *server.Server
	stopLead    func()
	master      durable.Key
	disks       map[string][]byte
	stores      map[string]*worker.Store
	link        proxy
}

func (c *cluster) startLead() {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := server.New(server.Config{Dir: c.dir, Local: c.nearID, Socket: c.socket, HTTPListen: "127.0.0.1:0"})
	must(c.t, err)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	near := agent.Start(ctx, c.near, "lead", "")
	a, b := net.Pipe()
	go near.Serve(ctx, a)
	go s.AttachWorker(ctx, c.nearID, "lead", b)
	c.lead = s
	c.stopLead = sync.OnceFunc(func() {
		cancel()
		// Or the linked machine reads the lead record, and dials past the proxy.
		os.Remove(filepath.Join(string(c.farDir), "bucket-urls.json"))
		c.link.cut()
		a.Close()
		b.Close()
		<-done
	})
	c.t.Cleanup(c.stopLead)
	eventually(c.t, "the lead's socket", func() bool {
		conn, err := net.Dial("unix", c.socket)
		if err == nil {
			conn.Close()
		}
		return err == nil
	})
}

func (c *cluster) call(method string, params, result any) {
	c.t.Helper()
	conn, err := net.Dial("unix", c.socket)
	must(c.t, err)
	sess, err := yamux.Client(conn, nil)
	must(c.t, err)
	defer sess.Close()
	must(c.t, rpc.Call(c.t.Context(), sess, method, params, result))
}

// console makes a signed-in request to the HTTP API.
func (c *cluster) console() func(method, path string, body, out any) {
	var cookie []*http.Cookie
	do := func(method, path string, body, out any) {
		c.t.Helper()
		data, err := json.Marshal(body)
		must(c.t, err)
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		for _, k := range cookie {
			r.AddCookie(k)
		}
		w := httptest.NewRecorder()
		c.lead.HTTPHandler().ServeHTTP(w, r)
		if w.Code >= 300 {
			c.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		cookie = append(cookie, w.Result().Cookies()...)
		if out != nil {
			must(c.t, json.Unmarshal(w.Body.Bytes(), out))
		}
	}
	var login api.WebLoginResult
	eventually(c.t, "the HTTP API", func() bool {
		var info api.APIInfoResult
		c.call(api.APIInfo, struct{}{}, &info)
		return info.Active
	})
	c.call(api.WebLogin, struct{}{}, &login)
	do("POST", "/v1/session", map[string]string{"code": login.Code}, nil)
	return do
}

// box puts a sleeping box with a disk of its own on w.
func (c *cluster) box(w *worker.Worker, id, namespace, place, shared string) {
	c.t.Helper()
	store := &worker.Store{Environment: namespace, Prefix: c.master.EnvironmentPrefix(namespace) + place, Shared: shared}
	b := &worker.Box{ID: id, State: worker.Asleep, VCPUs: 1, MemMiB: 512, Generation: 1, FCVersion: version, Class: w.Class(), Created: time.Now().UTC(), GuestProto: guestproto.Version, Store: store}
	data := make([]byte, 2*durable.ChunkSize)
	rand.Read(data)
	c.save(w, b, data)
	c.stores[id] = store
}

// save makes data the box's disk, at the generation b says.
func (c *cluster) save(w *worker.Worker, b *worker.Box, data []byte) {
	c.t.Helper()
	dir := filepath.Join(w.Root, "boxes", b.ID)
	gen := filepath.Join(dir, "snapshots", fmt.Sprint(b.Generation))
	must(c.t, os.MkdirAll(gen, 0o755))
	must(c.t, os.WriteFile(filepath.Join(gen, "rootfs.ext4"), data, 0o600))
	must(c.t, os.WriteFile(filepath.Join(dir, "rootfs.ext4"), data, 0o600))
	record, err := json.Marshal(b)
	must(c.t, err)
	must(c.t, os.WriteFile(filepath.Join(dir, "box.json"), record, 0o600))
	c.disks[b.ID] = data
}

// change writes a little to a box that is saved again.
func (c *cluster) change(w *worker.Worker, id string) {
	c.t.Helper()
	b, err := w.Get(id)
	must(c.t, err)
	data := bytes.Clone(c.disks[id])
	rand.Read(data[:100])
	b.Generation++
	c.save(w, b, data)
}

func (c *cluster) record(id, workerID string, kind api.BoxKind, environment, uid, shared string) {
	c.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(c.dir, "hutch.db")+"?_pragma=busy_timeout(5000)")
	must(c.t, err)
	defer db.Close()
	now := time.Now().UTC()
	_, err = db.Exec(`INSERT OR IGNORE INTO workers (id, name, created, last_seen) VALUES (?, ?, ?, ?)`, workerID, workerID, now, now)
	must(c.t, err)
	_, err = db.Exec(`INSERT INTO boxes (id, worker_id, state, image, vcpus, mem_mib, generation, class, created, updated) VALUES (?, ?, 'asleep', 'base', 1, 512, 1, ?, ?, ?)`, id, workerID, c.near.Class(), now, now)
	must(c.t, err)
	_, err = db.Exec(`INSERT INTO box_meta (box_id, environment_id, kind, uid, shared) VALUES (?, ?, ?, ?, ?)`, id, environment, kind, uid, shared)
	must(c.t, err)
}

// fork copies a box on the lead's machine, which is told the bucket in use.
func (c *cluster) fork(src, id, shared, bucketID string) {
	c.t.Helper()
	c.near.SetBucket(bucketID, nil)
	ns := "box:u-" + id
	store := &worker.Store{Environment: ns, Prefix: c.master.EnvironmentPrefix(ns) + "/boxes/u-" + id, Shared: shared}
	_, err := c.near.Fork(c.t.Context(), src, id, worker.Idle{}, nil, store, false, false)
	must(c.t, err)
	c.stores[id], c.disks[id] = store, c.disks[src]
	c.change(c.near, id) // its first save
	c.record(id, "w-lead", api.BoxWork, "", "u-"+id, shared)
}

// backedUp waits until both machines have nothing left to upload to the bucket.
func (c *cluster) backedUp(bucketID string) {
	c.t.Helper()
	eventually(c.t, "every box to be uploaded to "+bucketID, func() bool {
		for _, w := range []*worker.Worker{c.near, c.far} {
			boxes, err := w.List()
			must(c.t, err)
			for _, b := range boxes {
				held := w == c.far && b.ID == "ver" && b.Bucket != bucketID && !c.far.Pending(b)
				if !held && (b.Bucket != bucketID || b.Uploaded != b.Generation) {
					return false
				}
			}
		}
		return true
	})
}

func (c *cluster) writeBucket(cfg bucket.Config) {
	c.t.Helper()
	data, err := json.Marshal(cfg)
	must(c.t, err)
	must(c.t, os.WriteFile(filepath.Join(c.dir, "bucket.json"), data, 0o600))
}

func (c *cluster) bucketID() string {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join(c.dir, "bucket.json"))
	must(c.t, err)
	var cfg bucket.Config
	must(c.t, json.Unmarshal(data, &cfg))
	return cfg.ID
}

// wantRestorable restores every box from f alone and compares its disk.
func (c *cluster) wantRestorable(f *s3, ids ...string) {
	c.t.Helper()
	client, err := bucket.New(f.Config)
	must(c.t, err)
	keyOf := func(ns string) (durable.Key, bool) { return c.master.EnvironmentKey(ns), true }
	st := &durable.Store{Bucket: client, KeyOf: keyOf}
	fresh := machine(c.t)
	for _, id := range ids {
		store := c.stores[id]
		k := c.master.EnvironmentKey(store.Environment)
		stored, err := f.List(c.t.Context(), store.Prefix+"/")
		must(c.t, err)
		if len(stored) == 0 {
			c.t.Fatalf("%s: the bucket has no backup of it", id)
		}
		newest := 0
		for _, o := range stored {
			_, gen, ok := durable.ParseManifestName(strings.TrimPrefix(o.Key, store.Prefix+"/"))
			if !ok {
				continue
			}
			newest = max(newest, gen)
			m, err := st.GetManifest(c.t.Context(), k, o.Key)
			must(c.t, err)
			for _, chunk := range m.Chunks() {
				if _, err := f.Head(c.t.Context(), durable.ChunkKey(chunk)); err != nil {
					c.t.Errorf("%s: manifest %s names chunk %s, which isn't there", id, o.Key, chunk)
				}
			}
		}
		if _, err := fresh.Restore(c.t.Context(), id, store, newest, st, k); err != nil {
			c.t.Errorf("restore %s: %v", id, err)
			continue
		}
		got, err := os.ReadFile(filepath.Join(fresh.Root, "boxes", id, "rootfs.ext4"))
		must(c.t, err)
		if !bytes.Equal(got, c.disks[id]) {
			c.t.Errorf("%s restored with other contents", id)
		}
	}
}

func lanAddress(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	must(t, err)
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			return ip.IP.String()
		}
	}
	t.Fatal("a linked machine needs an address other than loopback")
	return ""
}

// Changing the bucket over a restart, as writing bucket.json and starting again
// does: every backup in the new one can be restored.
func TestBucketSwapOverRestart(t *testing.T) {
	// A lead and the passphrase's key are heavy under -race.
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	sock, err := os.MkdirTemp("", "h")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(sock) })
	c := &cluster{t: t, dir: t.TempDir(), socket: filepath.Join(sock, "s"), near: machine(t), far: machine(t), nearID: "w-lead",
		disks: map[string][]byte{}, stores: map[string]*worker.Store{}}
	probe := filepath.Join(c.near.Root, "probe")
	must(t, os.WriteFile(probe, []byte("x"), 0o600))
	if err := worker.Clone(probe, probe+"2"); err != nil {
		t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
	}

	a := newS3(t)
	c.startLead()
	c.call(api.ServerInit, api.ServerInitParams{Bucket: a.Config, Passphrase: passphrase}, nil)
	debug.FreeOSMemory() // the passphrase's key takes 256 MiB, many times that under -race
	idA := c.bucketID()
	key, err := os.ReadFile(filepath.Join(c.dir, "master.key"))
	must(t, err)
	c.master, err = durable.ParseKey(key)
	must(t, err)

	// The linked machine joins.
	free, err := net.Listen("tcp", ":0")
	must(t, err)
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	api1 := c.console()
	for k, v := range map[string]string{"machine.link_port": strconv.Itoa(port), "machines.lead_check": "5s", "backup.interval": "10s", "machines.reconnect_max": "1s"} {
		api1("PUT", "/v1/config/machine/"+k, map[string]string{"value": v}, nil)
	}
	var join struct{ Lead, Token string }
	api1("POST", "/v1/workers/enroll", map[string]string{"name": "far", "address": lanAddress(t)}, &join)
	c.farDir = link.Dir(filepath.Join(t.TempDir(), "link"))
	var farID string
	eventually(t, "the link port", func() bool {
		farID, err = link.Enroll(t.Context(), c.farDir, join.Lead, join.Token, "far")
		return err == nil
	})
	_, joined, err := net.SplitHostPort(join.Lead)
	must(t, err)
	must(t, c.farDir.SetLead(c.link.listen(t, lanAddress(t), net.JoinHostPort("127.0.0.1", joined))))
	c.stopLead()

	// A default template, a box sharing its chunks, one nobody touches, and a
	// template version, which the linked machine has a copy of.
	tmpl := durable.SharedPrefix + "u-tmpl"
	c.box(c.near, "tmpl", tmpl, "/boxes/u-tmpl", "")
	c.record("tmpl", "w-lead", api.BoxDefault, "", "u-tmpl", "")
	c.near.SetBucket(idA, nil)
	c.fork("tmpl", "a", tmpl, idA)
	c.box(c.near, "idle", "box:u-idle", "/boxes/u-idle", "")
	c.record("idle", "w-lead", api.BoxWork, "", "u-idle", "")
	c.box(c.near, "ver", "env_x", "/templates/u-ver", "")
	// A version has its memory, which a copy must have to take its place.
	must(t, os.WriteFile(filepath.Join(c.near.Root, "boxes", "ver", "snapshots", "1", "mem"), []byte("memory"), 0o600))
	c.record("ver", "w-lead", api.BoxVersion, "env_x", "u-ver", "")
	c.box(c.far, "far", "box:u-far", "/boxes/u-far", "")
	c.record("far", farID, api.BoxWork, "", "u-far", "")

	farCtx, stopFar := context.WithCancel(context.Background())
	t.Cleanup(stopFar)
	far := agent.Start(farCtx, c.far, "far", c.farDir)
	c.startLead()
	go far.Link(farCtx, c.farDir)
	eventually(t, "the first uploads", func() bool {
		b, err := c.near.Get("ver")
		must(t, err)
		f, err := c.far.Get("far")
		must(t, err)
		return b.Uploaded == 1 && f.Uploaded == 1
	})
	must(t, os.CopyFS(filepath.Join(c.far.Root, "boxes", "ver"), os.DirFS(filepath.Join(c.near.Root, "boxes", "ver"))))
	c.backedUp(idA)

	// Forks of the box, and uploads under way on both machines at the swap.
	c.stopLead()
	c.fork("a", "early", tmpl, idA)
	c.change(c.near, "a")
	c.change(c.far, "far")
	release := make(chan struct{})
	a.mu.Lock()
	a.hold = release
	a.mu.Unlock()
	c.startLead()
	eventually(t, "both uploads to be under way", func() bool {
		held, _ := a.count()
		return held >= 2
	})
	c.stopLead()

	// The new bucket, prepared as a change of bucket will.
	b := newS3(t)
	client, err := bucket.New(b.Config)
	must(t, err)
	must(t, (&durable.Store{Bucket: client}).Init(t.Context()))
	wrapped, err := a.Get(t.Context(), "server/master")
	must(t, err)
	must(t, client.Put(t.Context(), "server/master", wrapped, true))
	cfg := b.Config
	cfg.ID = "second-bucket"
	c.writeBucket(cfg)
	c.fork("a", "between", tmpl, cfg.ID)
	c.startLead()
	close(release)
	c.backedUp(cfg.ID)

	// A fork of a box already uploaded to the new one shares what it has there.
	c.stopLead()
	c.fork("a", "late", tmpl, cfg.ID)
	c.startLead()
	c.backedUp(cfg.ID)
	c.wantRestorable(b, "tmpl", "a", "early", "between", "late", "idle", "far", "ver")

	// The linked machine holds a copy of the version, and leaves it to the lead.
	copied, err := c.far.Get("ver")
	must(t, err)
	if c.far.Pending(copied) || copied.Bucket != idA {
		t.Errorf("the copy of the version: pending %v, bucket %q", c.far.Pending(copied), copied.Bucket)
	}

	// A new machine restored from the new bucket leads the linked one.
	before := time.Now()
	eventually(t, "a state backup of all this", func() bool {
		stored, err := b.List(t.Context(), "server/backups/")
		must(t, err)
		return slices.ContainsFunc(stored, func(o bucket.Object) bool { return o.Modified.After(before) })
	})
	c.stopLead()
	_, written := b.count()
	c.dir, c.near, c.nearID = filepath.Join(t.TempDir(), "state"), machine(t), "w-new"
	// What another computer saved says nothing of the ID.
	_, err = server.Restore(t.Context(), c.dir, b.Config, passphrase, lanAddress(t))
	must(t, err)
	debug.FreeOSMemory()
	if got := c.bucketID(); got != cfg.ID {
		t.Fatalf("the restored lead's bucket is %q, want %q", got, cfg.ID)
	}
	c.startLead()
	// The version's machine is gone with the old lead: the copy takes its place.
	eventually(t, "the linked machine to have the version", func() bool {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(c.dir, "hutch.db")+"?_pragma=busy_timeout(5000)")
		must(t, err)
		defer db.Close()
		var has string
		must(t, db.QueryRow(`SELECT worker_id FROM boxes WHERE id = 'ver'`).Scan(&has))
		return has == farID
	})
	eventually(t, "the linked machine to hear of it", func() bool {
		v, err := c.far.Get("ver")
		must(t, err)
		f, err := c.far.Get("far")
		must(t, err)
		return v.Bucket == idA && c.far.Pending(v) && !c.far.Pending(f) || v.Bucket == cfg.ID
	})
	c.backedUp(cfg.ID)
	for _, id := range []string{"far", "ver"} {
		box, err := c.far.Get(id)
		must(t, err)
		if c.far.Pending(box) {
			t.Errorf("%s uploads again after the restore", id)
		}
	}
	c.wantRestorable(b, "far", "ver")
	if _, after := b.count(); after != written+1 {
		t.Errorf("%d backups were written after the restore, want the version's alone", after-written)
	}
}
