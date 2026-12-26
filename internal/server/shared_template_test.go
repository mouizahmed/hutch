package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The default template is what boxes with keys of their own have in common, so
// it gets none of your logins or files before it's given its place in the
// bucket, and nothing changes it after.
func TestSharedDefaultTemplate(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	s.vault.Store(&vault{bucket: bucket.NewMem()})
	const secret = "operator-only-config"
	putLayer(t, s.store, api.UserLayer{
		UserSetup: "true",
		Files:     map[string][]guestproto.File{"claude": {{Path: "~/.claude/settings.json", Data: []byte(secret)}}},
	})
	var (
		mu     sync.Mutex
		files  = map[string]string{} // what was written into each box
		stored *api.Store
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		}),
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxFiles: rpc.Typed(func(_ context.Context, p api.FilesParams, _ *rpc.Out) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			for _, f := range p.Files.Files {
				files[p.ID] += string(f.Data)
			}
			return nil, nil
		}),
		api.BoxSetStore: rpc.Typed(func(_ context.Context, p api.SetStoreParams, _ *rpc.Out) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			stored = &p.Store
			return s.store.box(p.ID)
		}),
	}, nil)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	id, err := s.ensureDefaultTemplate(ctx, w, &out)
	if err != nil {
		t.Fatal(err, out.String())
	}

	b, err := s.store.box(id)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	written, told := files[id], stored
	mu.Unlock()
	if strings.Contains(written, secret) {
		t.Fatal("your agent files were written into the default template")
	}
	if creds, err := s.store.boxCredentials(id); err != nil || creds == nil || len(creds) != 0 {
		t.Fatalf("the default template's logins are %v (%v), want none", creds, err)
	}
	ns := durable.SharedPrefix + b.UID
	if told == nil || told.Environment != ns || *told != *s.templateStore(b.UID) {
		t.Fatalf("the template is stored at %+v, want namespace %s", told, ns)
	}
	if want, err := s.storeOf(b); err != nil || *want != *told {
		t.Fatalf("storeOf = %+v, %v", want, err)
	}
	if _, err := s.awake(ctx, id); err == nil {
		t.Fatal("the default template can be woken, and so changed")
	}

	// A box made from it, and a copy of that box, are told to share it.
	for _, c := range [][2]string{{"one", id}, {"two", "one"}} {
		name, source := c[0], c[1]
		if shared, err := s.sharedBy(source); err != nil || shared != ns {
			t.Fatalf("%s from %s shares %q (%v), want %s", name, source, shared, err, ns)
		}
		if err := s.store.putBox(api.Box{ID: name, Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(name, boxMeta{uid: "b-" + name, shared: ns}); err != nil {
			t.Fatal(err)
		}
	}

	// Removing it drops its record from the bucket, and no settings sent later
	// write it again, though machines keep its key for the boxes that share it.
	record := s.environmentPrefix(ns) + "/id"
	v := s.vault.Load()
	if _, err := v.bucket.Head(ctx, record); err != nil {
		t.Fatal("no record of the template:", err)
	}
	if err := s.removeBox(ctx, id); err != nil {
		t.Fatal(err)
	}
	s.sendWorkerSettings(ctx, w)
	if _, err := v.bucket.Head(ctx, record); err == nil {
		t.Fatal("the removed template's record is back")
	}
	s.mu.Lock()
	hosted := w.environments[ns]
	s.mu.Unlock()
	if !hosted {
		t.Fatal("the machine lost the key boxes that share the template restore with")
	}
}

// Which template a box shares is the lead's record: a machine can't have it
// write a manifest naming another.
func TestBucketPutRefusesAnotherTemplate(t *testing.T) {
	s, _ := bucketServer(t)
	ctx := t.Context()
	web := s.boxStore("p", "b-web", "1.2")
	k := s.master.EnvironmentKey("p")
	name := durable.ManifestName(web.Prefix, "1.2", 1)
	mem := bucket.NewMem()
	mine := durable.SharedPrefix + "b-mine"
	if err := (&durable.Store{Bucket: mem}).PutManifest(ctx, k, name, &durable.Manifest{Shared: mine}); err != nil {
		t.Fatal(err)
	}
	data, _ := mem.Get(ctx, name)
	put := api.BucketPutParams{Box: "web", Store: *web, Key: name, Data: data}
	if err := s.bucketPut(ctx, "w-a", put); err == nil || !strings.Contains(err.Error(), "doesn't share") {
		t.Fatalf("a manifest naming a template the box doesn't share: %v", err)
	}
	if err := s.store.putMeta("web", boxMeta{environment: "p", shared: mine}); err != nil {
		t.Fatal(err)
	}
	if err := s.bucketPut(ctx, "w-a", put); err != nil {
		t.Fatal(err)
	}
}

// A default template that was lost with its machine, or rebuilt without that
// getting to the bucket (a lead killed meanwhile, or restored from before), is
// never used again: its manifests go, and the chunks boxes share stay theirs.
func TestUnusedDefaultTemplatesAreCollected(t *testing.T) {
	s, fake := bucketServer(t)
	ctx := t.Context()
	for id, gone := range map[string]bool{"w-gone": true, "w-here": false} {
		if err := s.store.ensureWorker(id, id); err != nil {
			t.Fatal(err)
		}
		if gone {
			if err := s.store.setWorkerGone(id); err != nil {
				t.Fatal(err)
			}
		}
		box := "hutch-default-" + strings.TrimPrefix(id, "w-")
		if err := s.store.putBox(api.Box{ID: box, Worker: id, State: api.BoxAsleep, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(box, boxMeta{kind: api.BoxDefault, uid: "b-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	for uid, kept := range map[string]bool{"b-w-gone": false, "b-w-here": true, "b-rebuilt": false} {
		store := s.templateStore(uid)
		s.environmentRecord(ctx, store.Environment)
		name := durable.ManifestName(store.Prefix, "", 1)
		if err := (&durable.Store{Bucket: fake}).PutManifest(ctx, s.master.EnvironmentKey(store.Environment), name, &durable.Manifest{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.collectGarbage(ctx, true, io.Discard); err != nil {
			t.Fatal(err)
		}
		if _, err := fake.Head(ctx, name); err != nil {
			t.Fatalf("a dry run deleted %s: %v", uid, err)
		}
		if _, err := s.gc(ctx); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{name, s.environmentPrefix(store.Environment) + "/id"} {
			if _, err := fake.Head(ctx, key); (err == nil) != kept {
				t.Errorf("%s of %s: %v, want kept %v", key, uid, err, kept)
			}
		}
	}
}

// listHook runs after once the whole bucket was listed, as the sweep does.
type listHook struct {
	bucket.Bucket
	after func()
}

func (l *listHook) List(ctx context.Context, prefix string) ([]bucket.Object, error) {
	objs, err := l.Bucket.List(ctx, prefix)
	if prefix == "" && l.after != nil {
		l.after()
	}
	return objs, err
}

// A box's first upload that ends during a sweep, which hasn't listed its
// manifest, keeps the chunks it shares with a template the sweep drops: it looks
// whether the template is there before and after storing its manifest.
func TestTemplateIsDroppedBeforeTheSweep(t *testing.T) {
	s, fake := bucketServer(t)
	ctx := t.Context()
	fake.Now = func() time.Time { return time.Now().Add(-100 * 24 * time.Hour) }
	hook := &listHook{Bucket: s.vault.Load().bucket}
	s.vault.Store(&vault{bucket: hook, cfg: fake.Config})
	st := &durable.Store{Bucket: fake}
	store := s.templateStore("b-rebuilt")
	s.environmentRecord(ctx, store.Environment)
	key := s.master.EnvironmentKey(store.Environment)
	f, _, err := st.PutFile(ctx, key, bytes.NewReader([]byte("disk")), 4, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	template := durable.ManifestName(store.Prefix, "", 1)
	if err := st.PutManifest(ctx, key, template, &durable.Manifest{Files: map[string]*durable.File{"rootfs.ext4": f}}); err != nil {
		t.Fatal(err)
	}
	listed, stored := false, false
	hook.after = func() {
		listed = true
		_, err := fake.Head(ctx, template)
		stored = err == nil // the upload's last look, once its own manifest is there
	}
	if _, err := s.gc(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = fake.Head(ctx, durable.ChunkKey(f.Chunks[0]))
	if !listed || stored && err != nil {
		t.Fatalf("listed %v; the box's backup kept %v, but its chunk: %v", listed, stored, err)
	}
}

// Each machine has its own default template: one that says it has another's
// neither takes it over nor gets its key.
func TestAnotherMachinesDefaultTemplate(t *testing.T) {
	s, _ := bucketServer(t)
	if err := s.store.putBox(api.Box{ID: "hutch-default-a", Worker: "w-a", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("hutch-default-a", boxMeta{kind: api.BoxDefault, uid: "b-tmpl"}); err != nil {
		t.Fatal(err)
	}
	said := []api.Box{{ID: "hutch-default-a", State: api.BoxAsleep, UID: "b-tmpl", Environment: durable.SharedPrefix + "b-tmpl"}}
	for id, want := range map[string]int{"w-a": 1, "w-b": 0} {
		s.mu.Lock()
		delete(s.workers, id)
		s.mu.Unlock()
		m := &fakeMachine{id: id}
		m.connect(t, s, said, nil)
		if b, err := s.store.box("hutch-default-a"); err != nil || b.Worker != "w-a" || len(m.removed()) != 1-want {
			t.Errorf("%s: %+v, %v; removed %v", id, b, err, m.removed())
		}
	}
}
