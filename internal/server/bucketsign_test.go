package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// bucketServer is a server leading two linked workers, w-a and w-b, over a fake
// S3 bucket that checks presigned requests' signatures. Box web (owner 1.2) is
// on w-a and box api (owner 1.3) on w-b, both in environment p.
func bucketServer(t *testing.T) (*Server, *bucket.FakeS3) {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	fake := bucket.NewFakeS3()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	fake.Config.Endpoint = srv.URL
	b, err := bucket.New(fake.Config)
	if err != nil {
		t.Fatal(err)
	}
	s.vault.Store(&vault{bucket: b, cfg: fake.Config})
	s.local = "w-lead"
	for _, id := range []string{"w-lead", "w-a", "w-b"} {
		if err := s.store.ensureWorker(id, id); err != nil {
			t.Fatal(err)
		}
		s.workers[id] = &workerConn{id: id, environments: map[string]bool{"p": true}}
	}
	for _, box := range []struct{ id, worker, owner string }{{"web", "w-a", "1.2"}, {"api", "w-b", "1.3"}} {
		if err := s.store.putBox(api.Box{ID: box.id, Worker: box.worker, State: "running", Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(box.id, boxMeta{environment: "p", uid: "b-" + box.id}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setOwner(box.id, box.owner); err != nil {
			t.Fatal(err)
		}
	}
	return s, fake
}

// Only the lead's own worker gets the bucket's key; a linked worker gets URLs
// for its own heartbeat and the lead record, nothing it could write elsewhere
// or delete with.
func TestWorkerSettingsHaveNoBucketKey(t *testing.T) {
	s, _ := bucketServer(t)
	lead, err := s.workerSettings(t.Context(), s.workers["w-lead"])
	if err != nil {
		t.Fatal(err)
	}
	if lead.Bucket == nil || lead.Bucket.SecretKey == "" {
		t.Fatalf("the lead's worker has no bucket key: %+v", lead.Bucket)
	}
	p, err := s.workerSettings(t.Context(), s.workers["w-a"])
	if err != nil {
		t.Fatal(err)
	}
	if p.Bucket != nil {
		t.Fatalf("a linked worker got the bucket's key: %+v", p.Bucket)
	}
	u := p.BucketURLs
	if u == nil || len(u.Puts) != 1 || u.Puts["alive/w-a"] == "" || len(u.Lists) != 1 || u.Lists["lead/"] == "" {
		t.Fatalf("a linked worker's URLs: %+v", u)
	}
	for k := range u.Gets {
		if !strings.HasPrefix(k, "lead/") {
			t.Errorf("a linked worker can read %s without the lead", k)
		}
	}
	if err := u.Put(t.Context(), "alive/w-a", []byte(`{"every":30000000000}`), false); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	// The heartbeat URL writes only that object.
	resp, err := bucket.SendURL(t.Context(), http.MethodPut, strings.Replace(u.Puts["alive/w-a"], "alive/w-a", "server/master", 1), "server/master", nil, []byte("x"))
	if err == nil {
		resp.Body.Close()
		t.Fatal("the heartbeat URL wrote server/master")
	}
}

func TestBucketSign(t *testing.T) {
	s, fake := bucketServer(t)
	ctx := t.Context()
	web := s.boxStore("p", "b-web", "1.2")
	k := s.master.EnvironmentKey("p")
	plain := []byte("chunk contents")
	id := k.ChunkID(plain)
	sealed := k.Seal(id, plain) // OpenChunk needs zstd, not needed to test the PUT itself

	u, err := s.bucketSign(ctx, "w-a", api.BucketSignParams{Box: "web", Store: web, Put: []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	put := u.Puts[durable.ChunkKey(id)]
	if put == "" {
		t.Fatalf("no presigned create: %+v", u)
	}
	send := func(header http.Header) error {
		resp, err := bucket.SendURL(ctx, http.MethodPut, put, durable.ChunkKey(id), header, sealed)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := send(nil); err == nil {
		t.Fatal("the presigned create worked without its If-None-Match")
	}
	create := http.Header{"If-None-Match": {"*"}}
	if err := send(create); err != nil {
		t.Fatal(err)
	}
	if err := send(create); !errors.Is(err, bucket.ErrExists) {
		t.Fatalf("a presigned create replaced a chunk: %v", err)
	}
	if got, _ := fake.Get(ctx, durable.ChunkKey(id)); !bytes.Equal(got, sealed) {
		t.Fatal("the chunk changed")
	}

	for name, tc := range map[string]struct {
		worker string
		p      api.BucketSignParams
	}{
		"another machine's box": {"w-b", api.BucketSignParams{Box: "web", Store: web, Put: []string{id}}},
		"a lower owner":         {"w-a", api.BucketSignParams{Box: "web", Store: s.boxStore("p", "b-web", "1.1"), Put: []string{id}}},
		"another box's store":   {"w-a", api.BucketSignParams{Box: "web", Store: s.boxStore("p", "b-api", "1.3"), Put: []string{id}}},
		"no store":              {"w-a", api.BucketSignParams{Box: "web", Put: []string{id}}},
		"not a chunk":           {"w-a", api.BucketSignParams{Box: "web", Store: web, Put: []string{"../server/master"}}},
		"the server's master":   {"w-a", api.BucketSignParams{Get: []string{"server/master"}}},
		"lead records":          {"w-a", api.BucketSignParams{Get: []string{"lead/00000000000000000001"}}},
		"another environment":   {"w-a", api.BucketSignParams{Get: []string{s.environmentPrefix("q") + "/boxes/x/0000000001"}}},
	} {
		if _, err := s.bucketSign(ctx, tc.worker, tc.p); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	// Which a copy's upload tells from the bucket failing (worker.Upload).
	if _, err := s.bucketSign(ctx, "w-a", api.BucketSignParams{Get: []string{s.environmentPrefix("q") + "/boxes/x/0000000001"}}); rpc.KindOf(err) != rpc.Forbidden {
		t.Errorf("another environment's backup: %v, want forbidden", err)
	}
	if u, err := s.bucketSign(ctx, "w-b", api.BucketSignParams{Get: []string{durable.ChunkKey(id), web.Prefix + "/1.2-0000000001"}}); err != nil || len(u.Gets) != 2 || len(u.Puts) != 0 {
		t.Fatalf("reads of the environment's chunks and backups: %+v %v", u, err)
	}
}

func TestBucketPut(t *testing.T) {
	s, fake := bucketServer(t)
	ctx := t.Context()
	web := s.boxStore("p", "b-web", "1.2")
	k := s.master.EnvironmentKey("p")
	st := &durable.Store{Bucket: fake}
	f, _, err := st.PutFile(ctx, k, bytes.NewReader([]byte("disk")), 4, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest := func(k durable.Key, name string, files map[string]*durable.File) []byte {
		m := &durable.Manifest{Format: durable.Format, Created: time.Now(), Box: &durable.BoxInfo{}, Files: files}
		mem := bucket.NewMem()
		if err := (&durable.Store{Bucket: mem}).PutManifest(ctx, k, name, m); err != nil {
			t.Fatal(err)
		}
		data, _ := mem.Get(ctx, name)
		return data
	}
	name := durable.ManifestName(web.Prefix, "1.2", 1)
	apiStore := s.boxStore("p", "b-api", "1.3")
	apiName := durable.ManifestName(apiStore.Prefix, "1.3", 1)
	good := manifest(k, name, map[string]*durable.File{"rootfs.ext4": f})
	missing := &durable.File{Size: 4, Chunks: []string{strings.Repeat("ab", 32)}}
	for what, p := range map[string]api.BucketPutParams{
		"another box's name":   {Box: "web", Store: *web, Key: durable.ManifestName(s.boxStore("p", "b-api", "1.3").Prefix, "1.3", 1), Data: good},
		"a lower owner's name": {Box: "web", Store: *web, Key: durable.ManifestName(web.Prefix, "1.1", 1), Data: good},
		"a box it doesn't own": {Box: "api", Store: *apiStore, Key: apiName, Data: manifest(k, apiName, map[string]*durable.File{"rootfs.ext4": f})},
		"another environment's key": {Box: "web", Store: *web, Key: name,
			Data: manifest(s.master.EnvironmentKey("q"), name, map[string]*durable.File{"rootfs.ext4": f})},
		"a missing chunk": {Box: "web", Store: *web, Key: name, Data: manifest(k, name, map[string]*durable.File{"rootfs.ext4": missing})},
		"a forged chunk":  {Box: "web", Store: *web, Key: durable.ChunkKey(strings.Repeat("cd", 32)), Data: []byte("not sealed")},
	} {
		if err := s.bucketPut(ctx, "w-a", p); err == nil {
			t.Errorf("%s: written", what)
		}
		if p.Key != durable.ChunkKey(strings.Repeat("cd", 32)) {
			if _, err := fake.Head(ctx, p.Key); err == nil {
				t.Fatalf("%s: the manifest is in the bucket", what)
			}
		}
	}
	// Nothing is written for a box being removed (HUTCH-183).
	gone := func(on bool) {
		worker := map[bool]string{true: "w-b", false: "w-a"}[on]
		if _, err := s.store.writeDB.Exec(`UPDATE boxes SET worker_id = ? WHERE id = 'web'`, worker); err != nil {
			t.Fatal(err)
		}
	}
	gone(true)
	if err := s.bucketPut(ctx, "w-a", api.BucketPutParams{Box: "web", Store: *web, Key: name, Data: good}); err == nil || !strings.Contains(err.Error(), "isn't on this machine") {
		t.Fatalf("a manifest of a box being removed: %v", err)
	}
	if _, err := fake.Head(ctx, name); err == nil {
		t.Fatal("the manifest of a box being removed is in the bucket")
	}
	gone(false)
	if err := s.bucketPut(ctx, "w-a", api.BucketPutParams{Box: "web", Store: *web, Key: name, Data: good}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetManifest(ctx, k, name); err != nil {
		t.Fatal(err)
	}
	// The lead remembers it wrote it (S12).
	if owner, gen, ok, _ := s.store.anchor(web.Prefix); !ok || owner != web.Owner || gen == 0 {
		t.Fatalf("no record of the manifest the lead wrote: %q %d %v", owner, gen, ok)
	}

	// A try the machine didn't record is replaced by its next one, whose chunks
	// may differ; an older backup never is.
	empty := manifest(k, name, nil)
	if err := s.bucketPut(ctx, "w-a", api.BucketPutParams{Box: "web", Store: *web, Key: name, Data: empty}); err != nil {
		t.Fatal(err)
	}
	if m, err := st.GetManifest(ctx, k, name); err != nil || len(m.Files) != 0 {
		t.Fatalf("the bucket has the first try's manifest: %+v, %v", m, err)
	}
	second := durable.ManifestName(web.Prefix, "1.2", 2)
	if err := s.bucketPut(ctx, "w-a", api.BucketPutParams{Box: "web", Store: *web, Key: second, Data: manifest(k, second, nil)}); err != nil {
		t.Fatal(err)
	}
	if err := s.bucketPut(ctx, "w-a", api.BucketPutParams{Box: "web", Store: *web, Key: name, Data: good}); err == nil {
		t.Fatal("a machine replaced an older backup")
	}

	// A template version, which other machines run, never changes: sent again it's
	// as stored, and with other contents it's refused.
	if _, err := s.store.addEnvironment(api.Environment{ID: "p", Slug: "p"}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "p-v1", Worker: "w-a", State: api.BoxAsleep, Class: "c", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("p-v1", boxMeta{environment: "p", kind: api.BoxVersion, uid: "b-v1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{Environment: "p", Version: 1, Box: "p-v1", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	version := s.versionStore("p", "b-v1")
	vname := durable.ManifestName(version.Prefix, "", 1)
	put := func(files map[string]*durable.File) error {
		return s.bucketPut(ctx, "w-a", api.BucketPutParams{Box: "p-v1", Store: *version, Key: vname, Data: manifest(k, vname, files)})
	}
	for try := 1; try <= 2; try++ {
		if err := put(map[string]*durable.File{"rootfs.ext4": f}); err != nil {
			t.Fatalf("a template version, try %d: %v", try, err)
		}
	}
	if err := put(nil); err == nil {
		t.Fatal("a machine changed a template version")
	}
	if m, err := st.GetManifest(ctx, k, vname); err != nil || len(m.Files) != 1 {
		t.Fatalf("the template version is now %+v, %v", m, err)
	}

	// A chunk sent through the lead, where presigned creates aren't enforced.
	mem := bucket.NewMem()
	other := &durable.Store{Bucket: mem}
	g, _, err := other.PutFile(ctx, k, bytes.NewReader([]byte("memory")), 6, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := durable.ChunkKey(g.Chunks[0])
	data, _ := mem.Get(ctx, key)
	if err := s.bucketPut(ctx, "w-a", api.BucketPutParams{Box: "web", Store: *web, Key: key, Data: data}); err != nil {
		t.Fatal(err)
	}
	if got, _ := fake.Get(ctx, key); !bytes.Equal(got, data) {
		t.Fatal("the chunk isn't in the bucket")
	}
}

// GC never deletes a chunk a manifest the lead is writing for a worker uses,
// and the lead never writes a manifest using a chunk GC is deleting.
func TestChunkGuard(t *testing.T) {
	var g chunkGuard
	// A manifest begun before a sweep and finished during it.
	if err := g.use([]string{"x"}); err != nil {
		t.Fatal(err)
	}
	g.start()
	g.release([]string{"x"})
	if got := g.condemn([]string{"x", "y"}); len(got) != 1 || got[0] != "y" {
		t.Fatalf("condemned %v, want [y]", got)
	}
	if err := g.use([]string{"y"}); err == nil {
		t.Fatal("a manifest used a chunk being deleted")
	}
	g.stop()

	// A manifest still being written when the sweep condemns.
	if err := g.use([]string{"z"}); err != nil {
		t.Fatal(err)
	}
	g.start()
	if got := g.condemn([]string{"z"}); len(got) != 0 {
		t.Fatalf("condemned %v while a manifest uses it", got)
	}
	g.release([]string{"z"})
	g.stop()

	// Whole sweeps: an old, unused chunk is collected, unless a manifest is
	// being written with it.
	s, fake := bucketServer(t)
	ctx := t.Context()
	k := s.master.EnvironmentKey("p")
	fake.Now = func() time.Time { return time.Now().Add(-72 * time.Hour) }
	f, _, err := (&durable.Store{Bucket: fake}).PutFile(ctx, k, bytes.NewReader([]byte("old")), 3, nil, nil)
	fake.Now = nil
	if err != nil {
		t.Fatal(err)
	}
	ids := f.Chunks
	if err := s.chunks.use(ids); err != nil {
		t.Fatal(err)
	}
	if _, err := s.gc(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.Head(ctx, durable.ChunkKey(ids[0])); err != nil {
		t.Fatalf("GC deleted a chunk a manifest being written uses: %v", err)
	}
	s.chunks.release(ids)
	if _, err := s.gc(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.Head(ctx, durable.ChunkKey(ids[0])); !errors.Is(err, bucket.ErrNotFound) {
		t.Fatalf("GC kept an unused chunk: %v", err)
	}
}

// The lead takes a new key for its bucket only when it reaches the same
// bucket, and workers' URLs are signed with it from then on.
func TestBucketKey(t *testing.T) {
	s, fake := bucketServer(t)
	ctx := t.Context()
	if err := fake.Put(ctx, "server/master", []byte("wrapped"), true); err != nil {
		t.Fatal(err)
	}
	if err := s.backup(ctx); err != nil {
		t.Fatal(err)
	}
	old := fake.Config
	fake.Keys = map[string]string{"new-access": "new-secret"}

	// A key for another machine's bucket.
	another, other := bucketServer(t)
	other.Keys = map[string]string{"other-access": "other-secret"}
	other.Put(ctx, "server/master", []byte("someone else's"), true)
	if err := another.backup(ctx); err != nil {
		t.Fatal(err)
	}
	s.vault.Load().cfg.Endpoint = other.Config.Endpoint // so the new key's client points there
	if _, err := s.bucketKey(ctx, api.BucketKeyParams{AccessKey: "other-access", SecretKey: "other-secret"}, nil); err == nil {
		t.Fatal("took a key for another bucket")
	}
	s.vault.Load().cfg.Endpoint = old.Endpoint

	if _, err := s.bucketKey(ctx, api.BucketKeyParams{AccessKey: "unknown", SecretKey: "x"}, nil); err == nil {
		t.Fatal("took a key the bucket refuses")
	}
	if _, err := s.bucketKey(ctx, api.BucketKeyParams{AccessKey: "new-access", SecretKey: "new-secret"}, nil); err != nil {
		t.Fatal(err)
	}
	// The old key is revoked; the machine and its workers carry on.
	fake.Config.AccessKey, fake.Config.SecretKey = "new-access", "new-secret"
	fake.Keys = nil
	lead, _ := s.workerSettings(ctx, s.workers["w-lead"])
	if lead.Bucket.AccessKey != "new-access" {
		t.Fatalf("the lead's worker has key %s", lead.Bucket.AccessKey)
	}
	if _, err := s.vault.Load().bucket.Get(ctx, "server/master"); err != nil {
		t.Fatal(err)
	}
	w, _ := s.workerSettings(ctx, s.workers["w-a"])
	if err := w.BucketURLs.Put(ctx, "alive/w-a", []byte("{}"), false); err != nil {
		t.Fatalf("a worker's heartbeat with the new key's URL: %v", err)
	}
	oldClient, _ := bucket.New(old)
	if _, err := oldClient.Get(ctx, "server/master"); err == nil {
		t.Fatal("the revoked key still reads")
	}
}

func TestBucketChecks(t *testing.T) {
	for _, tc := range []struct {
		versioning         string
		noCreates          bool
		protected, creates string
	}{
		{"", false, "warn", "ok"},
		{"Enabled", false, "ok", "ok"},
		{"Suspended", true, "warn", "warn"},
	} {
		fake := bucket.NewFakeS3()
		fake.Versioning, fake.NoCreates = tc.versioning, tc.noCreates
		srv := httptest.NewServer(fake)
		fake.Config.Endpoint = srv.URL
		b, err := bucket.New(fake.Config)
		if err != nil {
			t.Fatal(err)
		}
		checks := bucketChecks(t.Context(), &vault{bucket: b, cfg: fake.Config})
		srv.Close()
		if len(checks) != 2 || checks[0].Status != tc.protected || checks[1].Status != tc.creates {
			t.Errorf("versioning %q, no creates %v: %+v", tc.versioning, tc.noCreates, checks)
		}
	}
}

// A manifest under a prefix with no environment record doesn't stop GC. One no
// environment or box of the lead's is stored under is deleted and its chunks
// collected; one of a namespace the lead still has is kept, and its record
// written again (HUTCH-183).
func TestGCUnrecordedManifest(t *testing.T) {
	s, fake := bucketServer(t)
	ctx := t.Context()
	st := &durable.Store{Bucket: fake}
	put := func(ns, uid, data string) (name, chunk string) {
		t.Helper()
		k := s.master.EnvironmentKey(ns)
		fake.Now = func() time.Time { return time.Now().Add(-72 * time.Hour) }
		f, _, err := st.PutFile(ctx, k, bytes.NewReader([]byte(data)), int64(len(data)), nil, nil)
		fake.Now = nil
		if err != nil {
			t.Fatal(err)
		}
		name = durable.ManifestName(s.environmentPrefix(ns)+"/boxes/"+uid, "1.1", 1)
		if err := st.PutManifest(ctx, k, name, &durable.Manifest{Files: map[string]*durable.File{"rootfs.ext4": f}}); err != nil {
			t.Fatal(err)
		}
		return name, durable.ChunkKey(f.Chunks[0])
	}
	// Left behind by a box outside an environment, removed while it uploaded.
	gone, goneChunk := put(storageNS("", "b-gone"), "b-gone", "removed box")
	// Box web's environment, whose record is missing.
	live, liveChunk := put("p", "b-web", "live box")

	r, err := s.gc(ctx)
	if err != nil {
		t.Fatalf("gc: %v", err)
	}
	if _, err := fake.Head(ctx, gone); !errors.Is(err, bucket.ErrNotFound) {
		t.Fatalf("gc kept the manifest no environment or box is stored under: %v", err)
	}
	if _, err := fake.Head(ctx, goneChunk); !errors.Is(err, bucket.ErrNotFound) {
		t.Fatalf("gc kept the removed box's chunk: %v", err)
	}
	if _, err := fake.Head(ctx, live); err != nil {
		t.Fatalf("gc deleted a live box's manifest: %v", err)
	}
	if _, err := fake.Head(ctx, liveChunk); err != nil {
		t.Fatalf("gc deleted a live box's chunk: %v", err)
	}
	if id, err := st.GetObject(ctx, s.master.ServerKey(), s.environmentPrefix("p")+"/id"); err != nil || string(id) != "p" {
		t.Fatalf("environment record not written again: %q %v", id, err)
	}
	if r.Manifests != 1 || r.Deleted != 1 {
		t.Fatalf("gc read %d manifests and deleted %d chunks, want 1 and 1", r.Manifests, r.Deleted)
	}
}

// A purge waits for the writes the lead has in flight at or under its prefix, and
// for no other (HUTCH-183).
func TestWriteGate(t *testing.T) {
	var g writeGate
	under, beside := g.enter("ns/boxes/a"), g.enter("ns2/boxes/b")
	defer beside()
	waited := background(func() error { return g.wait(t.Context(), "ns") })
	select {
	case <-waited:
		t.Fatal("it didn't wait for a write in flight")
	case <-time.After(50 * time.Millisecond):
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := g.wait(ctx, "ns"); err == nil {
		t.Fatal("a wait that gave up says the write ended")
	}
	under()
	if err := ends(t, waited); err != nil {
		t.Fatal(err)
	}
}
