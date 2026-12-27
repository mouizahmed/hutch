package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *store) addTemplate(t api.Template) error { return addTemplate(s.writeDB, t) }

func (s *store) setTemplateParams(environment string, version int, params string) error {
	return setTemplateParams(s.writeDB, environment, version, params)
}

func (s *store) addTemplateBuild(environment string, version int, class, box string) error {
	return addTemplateBuild(s.writeDB, environment, version, class, box)
}

// publisher is a machine whose boxes are what the calls it got made of them.
type publisher struct {
	fakeMachine
	op    sync.Mutex // a machine does one thing at a time with a box
	at    func(call, box, when string)
	boots int
	bad   bool // what's forked from a build doesn't start
}

// idle waits until the machine has ended the call it's in.
func (m *publisher) idle() {
	m.op.Lock()
	defer m.op.Unlock()
}

func (m *publisher) boxes() []api.Box {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.has)
}

func (m *publisher) named(id string) (api.Box, bool) {
	boxes := m.boxes()
	i := slices.IndexFunc(boxes, func(b api.Box) bool { return b.ID == id })
	if i < 0 {
		return api.Box{}, false
	}
	return boxes[i], true
}

func (m *publisher) set(old string, b api.Box) api.Box {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.has = append(slices.DeleteFunc(m.has, func(o api.Box) bool { return o.ID == old }), b)
	return b
}

func (m *publisher) join(t *testing.T, s *Server) {
	t.Helper()
	call := func(name string, do func(raw json.RawMessage) (string, func() (any, error))) rpc.Handler {
		return func(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			m.op.Lock()
			defer m.op.Unlock()
			// Nothing is made for a caller that gave up, however soon it did.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Millisecond):
			}
			box, run := do(raw)
			m.at(name, box, "before")
			r, err := run()
			m.at(name, box, "after")
			return r, err
		}
	}
	mux := rpc.Mux{
		api.ImageBuild: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			m.at("image", "", "before")
			return api.Image{Name: "img"}, nil
		},
		api.BoxBoot: call("boot", func(raw json.RawMessage) (string, func() (any, error)) {
			var p api.BootParams
			json.Unmarshal(raw, &p)
			return p.ID, func() (any, error) {
				m.boots++
				return m.set(p.ID, api.Box{ID: p.ID, State: api.BoxRunning, Class: "intel", VCPUs: 1, MemMiB: 1024, Created: time.Now(), Creating: api.CreatingSetup}), nil
			}
		}),
		api.BoxSleep: call("sleep", func(raw json.RawMessage) (string, func() (any, error)) {
			var p api.IDParams
			json.Unmarshal(raw, &p)
			return p.ID, func() (any, error) {
				b, ok := m.named(p.ID)
				if !ok {
					return nil, rpc.Errorf(rpc.NotFound, "no box %q", p.ID)
				}
				if b.State == api.BoxAsleep {
					return b, nil
				}
				b.State, b.Generation = api.BoxAsleep, b.Generation+1
				return m.set(p.ID, b), nil
			}
		}),
		api.BoxFork: call("fork", func(raw json.RawMessage) (string, func() (any, error)) {
			var p api.ForkParams
			json.Unmarshal(raw, &p)
			return p.ID, func() (any, error) {
				if m.bad {
					return nil, errors.New("the guest doesn't answer")
				}
				b := api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now(), Creating: api.CreatingSetup}
				if p.Store != nil {
					b.UID, b.Environment = path.Base(p.Store.Prefix), p.Store.Environment
				}
				return m.set(p.ID, b), nil
			}
		}),
		api.BoxRename: call("rename", func(raw json.RawMessage) (string, func() (any, error)) {
			var p api.RenameParams
			json.Unmarshal(raw, &p)
			return p.ID, func() (any, error) {
				if b, ok := m.named(p.NewID); ok {
					if b.UID == path.Base(p.Store.Prefix) {
						return b, nil
					}
					return nil, rpc.Errorf(rpc.Conflict, "box %q already exists", p.NewID)
				}
				b, ok := m.named(p.ID)
				if !ok || b.State != api.BoxAsleep {
					return nil, rpc.Errorf(rpc.NotFound, "no box %q asleep", p.ID)
				}
				if !p.Means(b.Created, b.Generation) {
					return nil, rpc.Errorf(rpc.Conflict, "box %q was made or saved again since", p.ID)
				}
				b.ID, b.Creating, b.Environment, b.UID = p.NewID, "", p.Store.Environment, path.Base(p.Store.Prefix)
				return m.set(p.ID, b), nil
			}
		}),
		api.BoxWake: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return nil, errors.New("it doesn't wake")
		},
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			if strings.Contains(p.ID, "-try-") {
				m.at("exec", p.ID, "before")
			} else {
				m.at("run", p.ID, "before")
			}
			if slices.Contains(p.Argv, guestproto.InitStatusPath) {
				return rpc.ExitCode(0), out.Stdout([]byte("[]"))
			}
			return rpc.ExitCode(0), nil
		}),
	}
	if m.at == nil {
		m.at = func(string, string, string) {}
	}
	m.connect(t, s, m.boxes(), mux)
}

// publishes are the three ways to a version, each from a build on w1.
var publishes = map[string]struct {
	build, version string
	run            func(d *deleting, w *workerConn, e api.Environment) error
}{
	"a new version": {"app-template", "app-v2", func(d *deleting, w *workerConn, e api.Environment) error {
		_, err := d.s.publishVersion(context.Background(), w, e, "app-template", api.TemplateParams{QuietTimeout: time.Second}, publishing{}, 0, io.Discard)
		return err
	}},
	"a refresh": {"app-v1-refresh", "app-v2", func(d *deleting, w *workerConn, e api.Environment) error {
		_, err := d.s.tryRefreshVersion(context.Background(), e.ID, 1)
		return err
	}},
	"a build for a class": {classBox + "-build", classBox, func(d *deleting, w *workerConn, e api.Environment) error {
		v, err := d.s.store.templateInUse(e.ID)
		if err != nil {
			return err
		}
		return d.s.buildForClass(context.Background(), v, w, io.Discard)
	}},
}

var classBox = fmt.Sprintf("app-v1-%.3x", sha256.Sum256([]byte("intel")))

// newPublishing is an environment with v1, and build on w1 ready to be published.
func newPublishing(t *testing.T, build string) (*deleting, *publisher, api.Environment) {
	t.Helper()
	d := newDeleting(t)
	d.rm("x")
	env := d.environment(map[string]api.BoxKind{"app-v1": api.BoxVersion})
	m := &publisher{fakeMachine: fakeMachine{id: "w1"}}
	d.m = &m.fakeMachine
	m.has = []api.Box{onMachine("app-v1", env, "b-v1", "")}
	if build == "app-template" {
		b := api.Box{ID: build, Worker: "w1", State: api.BoxRunning, Class: "intel", VCPUs: 1, MemMiB: 1024, Created: time.Now()}
		m.has = append(m.has, b)
		d.must(d.s.store.putBox(b), d.s.store.putMeta(build, boxMeta{environment: env, kind: api.BoxTemplate, commits: map[string]string{".": "c2"}, secrets: secretRecord{".env": {"d1"}}, verified: true}),
			d.s.store.setBoxCredentials(build, []string{"default:claude"}), d.s.store.addWarning(build, "no gh"),
			d.s.store.recordBoxNetwork(build, keys.EgressOpen, nil, nil, api.InboundProxy))
	}
	params, _ := json.Marshal(api.TemplateParams{VCPUs: 1, MemMiB: 1024, QuietTimeout: time.Second, BuildTimeout: time.Minute})
	agents, err := d.s.agentSetKey(nil)
	d.must(err, d.s.store.setTemplateParams(env, 1, string(params)))
	_, err = d.s.store.exec(`UPDATE templates SET agents = ?, vcpus = 1, mem_mib = 1024`, agents)
	d.must(err)
	if build == classBox+"-build" {
		_, err = d.s.store.exec(`UPDATE boxes SET class = 'amd'`)
		m.has[0].Class = "amd"
		d.must(err)
	}
	e, err := d.s.store.environment(env)
	d.must(err)
	m.join(t, d.s)
	return d, m, e
}

// whole fails unless the lead and w1 have the same boxes: v1, and build or version.
func (d *deleting) whole(m *publisher, build, version string) (published bool) {
	d.t.Helper()
	eventually(d.t, "something is left to do", func() bool { return len(intentsLeft(d.t, d.s)) == 0 })
	boxes, err := d.s.store.boxes()
	d.must(err)
	var lead, there []string
	for _, b := range boxes {
		lead = append(lead, b.ID+" "+b.UID)
		published = published || b.ID == version
	}
	for _, b := range m.boxes() {
		there = append(there, b.ID+" "+b.UID)
	}
	slices.Sort(lead)
	slices.Sort(there)
	if !slices.Equal(lead, there) {
		d.t.Fatalf("the lead has %q, its machine %q", lead, there)
	}
	for _, b := range boxes {
		if b.ID != "app-v1" && b.ID != version && (published || b.ID != build) {
			d.t.Fatalf("%s is left (published: %v)", b.ID, published)
		}
	}
	builds, err := d.s.store.templateBuilds("env_a", 1)
	d.must(err)
	versions, err := d.s.store.templates("env_a")
	d.must(err)
	recorded := slices.ContainsFunc(builds, func(b templateBuild) bool { return b.box == version }) ||
		slices.ContainsFunc(versions, func(v api.Template) bool { return v.Box == version })
	if recorded != published {
		d.t.Fatalf("version recorded: %v, its box: %v", recorded, published)
	}
	if n := d.objects(); n > 1 { // the environment's key
		d.t.Fatalf("%d objects are in the bucket", n)
	}
	return published
}

// A lead killed at any step of a publish has the finished version when it's back, or
// none and the build still there, and a second try publishes.
func TestPublishKilledAtEachStep(t *testing.T) {
	for kind, p := range publishes {
		for _, step := range []string{"boot before", "boot after", "sleep before", "sleep after", "fork before", "fork after", "exec before", "rm before", "rm after", "rename before", "rename after"} {
			if strings.HasPrefix(step, "boot") && p.build != classBox+"-build" {
				continue
			}
			t.Run(kind+", "+step, func(t *testing.T) {
				d, m, e := newPublishing(t, p.build)
				killed, goOn := make(chan struct{}), make(chan struct{})
				var once sync.Once
				m.at = func(call, box, when string) {
					if call+" "+when != step || call == "fork" && box == p.build {
						return
					}
					once.Do(func() { close(killed); <-goOn })
				}
				if strings.HasPrefix(step, "rm") {
					m.onRm = m.at
				}
				w, err := d.s.worker("w1")
				d.must(err)
				done := background(func() error { return p.run(d, w, e) })
				select {
				case <-killed:
				case err := <-done:
					t.Fatalf("it ended without %s: %v", step, err)
				}
				d.s.store.close()
				d.restart()
				close(goOn)
				if err := ends(t, done); err == nil {
					t.Fatal("a killed lead published")
				}
				m.join(t, d.s)
				published := d.whole(m, p.build, p.version)
				if want := strings.HasPrefix(step, "rename"); published != want {
					t.Fatalf("published: %v, want %v", published, want)
				}
				if published {
					meta, err := d.s.store.meta(p.version)
					d.must(err)
					logins, err := d.s.store.boxCredentials(p.version)
					d.must(err)
					b, err := d.s.store.box(p.version)
					d.must(err)
					if p.build == "app-template" && (!meta.secrets.equal(secretRecord{".env": {"d1"}}) || !slices.Equal(logins, []string{"default:claude"}) || len(b.Warnings) != 1) {
						t.Fatalf("it lost what the build had: %+v, %v, %v", meta, logins, b.Warnings)
					}
					return
				}
				if w, err = d.s.worker("w1"); err != nil {
					t.Fatal(err)
				}
				if _, ok := m.named(p.build); ok != (p.build == "app-template") {
					t.Fatalf("the build is there: %v", ok)
				}
				if p.build == "app-template" {
					b, _ := m.named(p.build)
					b.State = api.BoxRunning
					m.set(p.build, b)
				}
				if err := p.run(d, w, e); err != nil {
					t.Fatalf("again: %v", err)
				}
				if !d.whole(m, p.build, p.version) {
					t.Fatal("publishing again published nothing")
				}
			})
		}
	}
}

// The box that tries a build takes room as any does, and is in no list, reports of
// its machine included.
func TestTrialIsInNoList(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	w, err := d.s.worker("w1")
	d.must(err)
	tried := false
	m.at = func(call, box, _ string) {
		if call != "exec" {
			return
		}
		tried = true
		b, _ := m.named(box)
		_, err := d.s.store.putReport("w1", []api.BoxReport{{Box: b}}, nil)
		boxes, berr := d.s.store.boxes()
		if err := errors.Join(err, berr); err != nil || slices.ContainsFunc(boxes, func(b api.Box) bool { return b.ID == box }) {
			t.Errorf("%s is listed: %v", box, err)
		}
		d.s.mu.Lock()
		defer d.s.mu.Unlock()
		if d.s.pending["w1"] != 1024 {
			t.Errorf("%d MiB is held for it", d.s.pending["w1"])
		}
	}
	d.must(publishes["a new version"].run(d, w, e))
	if !tried || !d.whole(m, "", "app-v2") {
		t.Fatal("it wasn't tried")
	}
}

// The lead loses its machine as the rename runs, and has it back before that ends.
func TestPublishWhoseRenameOutlivesTheConnection(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	renaming, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	m.at = func(call, _, when string) {
		if call == "rename" && when == "before" {
			once.Do(func() { close(renaming); <-goOn })
		}
	}
	w, err := d.s.worker("w1")
	d.must(err)
	done := background(func() error { return publishes["a new version"].run(d, w, e) })
	<-renaming
	m.close()
	time.AfterFunc(200*time.Millisecond, func() { close(goOn) })
	m.join(t, d.s)
	if err := ends(t, done); err != nil && !strings.Contains(err.Error(), "v2 is finished once w1 can be reached") {
		t.Fatal(err)
	}
	if !d.whole(m, "app-template", "app-v2") {
		t.Fatal("nothing was published")
	}
}

// A machine that refuses the rename ends the publish, and the build stays.
func TestPublishThatCannotBeRenamed(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	m.at = func(call, _, when string) {
		if b, _ := m.named("app-template"); call == "rename" && when == "before" {
			b.State = api.BoxArchived
			m.set("app-template", b)
		}
	}
	w, err := d.s.worker("w1")
	d.must(err)
	if err := publishes["a new version"].run(d, w, e); err == nil {
		t.Fatal("published")
	}
	if d.whole(m, "app-template", "app-v2") {
		t.Fatal("there's a v2")
	}
	if _, ok := m.named("app-template"); !ok {
		t.Fatal("the build is gone")
	}
}

// A version no box can start from isn't published, whichever way it's made.
func TestVersionThatDoesNotStart(t *testing.T) {
	for kind, p := range publishes {
		if kind == "a refresh" {
			continue // its box is forked by the same call; it publishes by the same code
		}
		t.Run(kind, func(t *testing.T) {
			d, m, e := newPublishing(t, p.build)
			m.bad = true
			w, err := d.s.worker("w1")
			d.must(err)
			if err := p.run(d, w, e); err == nil || !strings.Contains(err.Error(), "doesn't start: the guest doesn't answer") {
				t.Fatalf("published: %v", err)
			}
			if d.whole(m, p.build, p.version) {
				t.Fatal("it was published")
			}
			if b, ok := m.named(p.build); !ok || b.State != api.BoxAsleep {
				t.Fatalf("the build is %+v", b)
			}
			if p.build != "app-template" {
				return
			}
			// It can't be woken either, and is no obstacle to the next build.
			e.Repos = []api.EnvironmentRepo{{Repo: "github.com/a/b", Path: api.RootPath}}
			again := func() error {
				_, err := d.s.templateBuildParams(t.Context(), e, environmentTemplateHTTPRequest{}, rpc.NewOutWriters(io.Discard, io.Discard))
				return err
			}
			d.must(again())
			_, err = d.s.store.exec(`UPDATE box_meta SET verified = 1`)
			d.must(err)
			if err := again(); err == nil {
				t.Fatal("a verified build would be thrown away")
			}
		})
	}
}

// Deleted while its machine is away in the middle of its publish, a build leaves
// nothing under either name.
func TestBuildDeletedWhileItsPublishWaits(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	m.at = func(call, _, when string) {
		if call == "rename" && when == "after" {
			m.close()
		}
	}
	w, err := d.s.worker("w1")
	d.must(err)
	if err := publishes["a new version"].run(d, w, e); err == nil {
		t.Fatal("published")
	}
	eventually(t, "w1 is still connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
	d.rm("app-template")
	m.join(t, d.s)
	d.s.finishRemovals(t.Context())
	if d.whole(m, "", "app-v2") || len(m.boxes()) != 1 {
		t.Fatalf("left: %+v", m.boxes())
	}
}

// Two publishes at once end as one after the other, and two builds for one class
// are one build.
func TestPublishesAtOnce(t *testing.T) {
	both := func(run func() error) {
		t.Helper()
		first, second := background(run), background(run)
		if err := errors.Join(ends(t, first), ends(t, second)); err != nil {
			t.Fatal(err)
		}
	}
	d, m, e := newPublishing(t, "")
	raw := mustJSON(api.TemplateParams{Environment: e.ID, VCPUs: 1, MemMiB: 1024, QuietTimeout: time.Second, BuildTimeout: time.Minute})
	both(func() error {
		_, err := d.s.templatePublish(t.Context(), raw, rpc.NewOutWriters(io.Discard, io.Discard))
		return err
	})
	if versions, err := d.s.store.templates(e.ID); err != nil || len(versions) < 2 || versions[0].Version != 3 || versions[1].Version != 2 || m.boots != 2 {
		t.Fatalf("%+v, %v, %d boots", versions, err, m.boots)
	}

	v, err := d.s.store.templateInUse(e.ID)
	d.must(err)
	_, err = d.s.store.exec(`UPDATE boxes SET class = 'amd' WHERE id = ?`, v.Box)
	d.must(err)
	w, err := d.s.worker("w1")
	d.must(err)
	both(func() error { return d.s.buildForClass(t.Context(), v, w, io.Discard) })
	builds, err := d.s.store.templateBuilds(e.ID, v.Version)
	if err != nil || len(builds) != 2 || m.boots != 3 {
		t.Fatalf("%+v, %v, %d boots", builds, err, m.boots)
	}

	// A publish beside a build for another class.
	d.must(d.s.removeBox(t.Context(), builds[1].box))
	_, err = d.s.store.exec(`DELETE FROM template_builds`)
	d.must(err)
	build := background(func() error { return d.s.buildForClass(t.Context(), v, w, io.Discard) })
	_, err = d.s.templatePublish(t.Context(), raw, rpc.NewOutWriters(io.Discard, io.Discard))
	if err := errors.Join(err, ends(t, build)); err != nil {
		t.Fatal(err)
	}
	if latest, err := d.s.store.templateInUse(e.ID); err != nil || latest.Version != 4 {
		t.Fatalf("%+v, %v", latest, err)
	}
}

// HUTCH-389: a number used again, after the lead was restored from a backup older
// than its first use, doesn't lead to the first one's files.
func TestVersionNumberUsedAgain(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	backup := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), backup))
	w, err := d.s.worker("w1")
	d.must(err)
	d.must(publishes["a new version"].run(d, w, e))
	first, _ := m.named("app-v2")
	old := d.backup(d.s.versionStore(e.ID, first.UID))

	d.s.store.close()
	db := d.s.store.path
	d.must(putBack(backup, db))
	d.restart()
	m.join(t, d.s)
	d.rm("app-v2")
	if _, ok := m.named("app-v2"); ok {
		t.Fatal("the first v2 wasn't removed")
	}
	build := api.Box{ID: "app-template", Worker: "w1", State: api.BoxRunning, Class: "intel", VCPUs: 1, MemMiB: 1024, Created: time.Now()}
	m.set("app-template", build)
	d.must(d.s.store.putBox(build), d.s.store.putMeta("app-template", boxMeta{environment: e.ID, kind: api.BoxTemplate}))
	w, err = d.s.worker("w1")
	d.must(err)
	d.must(publishes["a new version"].run(d, w, e))
	second, err := d.s.store.box("app-v2")
	d.must(err)
	at, err := d.s.storeOf(second)
	d.must(err)
	if second.UID == first.UID || strings.HasPrefix(old, at.Prefix+"/") {
		t.Fatalf("the second v2 is stored at %s, with the first's %s", at.Prefix, old)
	}
	d.backup(at)

	// A machine with a copy of the first, which was away, doesn't pass for one with the second's.
	var restored []api.RestoreParams
	old = d.backup(d.s.versionStore(e.ID, first.UID))
	m2 := &fakeMachine{id: "w2"}
	m2.connect(t, d.s, []api.Box{first}, rpc.Mux{api.BoxRename: renames, api.BoxRestore: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
		var p api.RestoreParams
		json.Unmarshal(raw, &p)
		restored = append(restored, p)
		return nil, nil
	}})
	if _, err := d.s.store.box("app-v2-returned"); err != nil {
		t.Fatalf("the first v2 isn't kept: %v", err)
	}
	d.s.finishRemovals(t.Context())
	if d.stored(old) || !d.stored(durable.ManifestName(at.Prefix, "", 1)) {
		t.Fatal("the bucket has the first v2 still, or not the second")
	}
	v, err := d.s.store.templateInUse(e.ID)
	d.must(err)
	w2, err := d.s.worker("w2")
	d.must(err, d.s.copyVersion(t.Context(), w2, v, "app-v2", io.Discard))
	if len(restored) != 1 || restored[0].Store.Prefix != at.Prefix {
		t.Fatalf("w2 was given %+v", restored)
	}
	if b, err := d.s.store.box("app-v2"); err != nil || b.Worker != "w1" || b.UID != second.UID {
		t.Fatalf("%+v, %v", b, err)
	}
}

// A later version the lead was restored without is a box until someone removes it,
// and its name isn't used.
func TestPublishSkipsATakenName(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	b := api.Box{ID: "app-v2", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}
	m.set("app-v2", b)
	d.must(d.s.store.putBox(b))
	w, err := d.s.worker("w1")
	d.must(err)
	d.must(publishes["a new version"].run(d, w, e))
	if v, err := d.s.store.templateInUse(e.ID); err != nil || v.Box != "app-v3" {
		t.Fatalf("%+v, %v", v, err)
	}
	if slugTaking("app-try-0a1b2c") != "app" {
		t.Fatal("a user's box can have the name of a trial")
	}
}

// The connection is lost again as a cut-off publish is settled: the build's record
// is still there for the time after.
func TestPublishSettledAtTheSecondTry(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	var renames atomic.Int32
	m.at = func(call, _, when string) {
		if call == "rename" && when == "after" && renames.Add(1) <= 2 {
			m.close()
		}
	}
	w, err := d.s.worker("w1")
	d.must(err)
	if err := publishes["a new version"].run(d, w, e); err == nil || !strings.Contains(err.Error(), "v2 is finished once") {
		t.Fatal(err)
	}
	eventually(t, "w1 is still connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
	m.lost = true
	m.join(t, d.s)
	eventually(t, "it wasn't settled", func() bool { return renames.Load() == 2 })
	time.Sleep(200 * time.Millisecond) // for the lead to take in what it had read
	if left := intentsLeft(t, d.s); len(left) != 1 {
		t.Fatalf("%+v", left)
	}
	m.lost = false
	m.join(t, d.s)
	if !d.whole(m, "app-template", "app-v2") {
		t.Fatal("nothing was published")
	}
}

// A publish that waits for its machine keeps its number from one on another machine.
func TestPublishWhileAnotherWaits(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	m.at = func(call, _, when string) {
		if call == "rename" && when == "before" {
			m.close()
		}
	}
	w, err := d.s.worker("w1")
	d.must(err)
	if err := publishes["a new version"].run(d, w, e); err == nil {
		t.Fatal("published")
	}
	b := api.Box{ID: classBox + "-build", Worker: "w2", State: api.BoxRunning, Class: "intel", VCPUs: 1, MemMiB: 1024, Created: time.Now()}
	m2 := &publisher{fakeMachine: fakeMachine{id: "w2", has: []api.Box{b}}}
	d.must(d.s.store.putBox(b), d.s.store.putMeta(b.ID, boxMeta{environment: e.ID, kind: api.BoxTemplate}))
	m2.join(t, d.s)
	w2, err := d.s.worker("w2")
	d.must(err)
	v, err := d.s.publishVersion(t.Context(), w2, e, b.ID, api.TemplateParams{QuietTimeout: time.Second}, publishing{}, 0, io.Discard)
	if err != nil || v.Version != 3 {
		t.Fatalf("%+v, %v", v, err)
	}
	m.at = func(string, string, string) {}
	m.join(t, d.s)
	eventually(t, "v2 isn't there", func() bool { _, err := d.s.store.box("app-v2"); return err == nil })
	if latest, err := d.s.store.templateInUse(e.ID); err != nil || latest.Version != 3 {
		t.Fatalf("%+v, %v", latest, err)
	}
	// Retention prunes v1 as w1 connects.
	eventually(t, "something is left to do", func() bool { return len(intentsLeft(t, d.s)) == 0 })
}

// A version isn't removed without a build of it that was recorded meanwhile.
func TestVersionRemovedAsItsBuildEnds(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"app-v1": api.BoxVersion, "app-v1-0a1b2c": api.BoxVersion})
	d.must(d.s.store.addTemplateBuild(env, 1, "amd", "app-v1-0a1b2c"))
	remove := func() error { return d.s.store.inTx(func(tx *sql.Tx) error { return deleteTemplateIn(tx, env, 1) }) }
	if err := remove(); rpc.KindOf(err) != rpc.Conflict {
		t.Fatal(err)
	}
	d.must(d.s.store.deleteBox("app-v1-0a1b2c", "removed"), remove())
}

// A machine that stops while it builds a version for its class has nothing of that
// build when it's back.
func TestClassBuildCutOffWithItsMachine(t *testing.T) {
	for _, step := range []string{"boot after", "sleep before", "sleep after", "fork after", "exec before"} {
		t.Run(step, func(t *testing.T) {
			p := publishes["a build for a class"]
			d, m, e := newPublishing(t, p.build)
			var once sync.Once
			m.at = func(call, _, when string) {
				if call+" "+when == step {
					once.Do(m.close)
				}
			}
			w, err := d.s.worker("w1")
			d.must(err)
			if err := p.run(d, w, e); err == nil {
				t.Fatal("built")
			}
			eventually(t, "w1 is still connected", func() bool { now, err := d.s.worker("w1"); return err != nil || now != w })
			m.join(t, d.s)
			if d.whole(m, "", p.version) {
				t.Fatal("it's a version")
			}
		})
	}
}

// An environment deleted while a version of it is published leaves nothing, and its
// name is free.
func TestEnvironmentDeletedDuringAPublish(t *testing.T) {
	for kind, p := range publishes {
		for _, step := range []string{"exec before", "rename before", "rename after"} {
			t.Run(kind+", "+step, func(t *testing.T) {
				d, m, e := newPublishing(t, p.build)
				remove := func() error {
					_, err := d.rmEnvironment(context.Background(), e.ID, true)
					return err
				}
				var once sync.Once
				deleted := make(chan error, 1)
				m.at = func(call, _, when string) {
					if call+" "+when == step {
						once.Do(func() {
							var ended atomic.Bool
							go func() { err := remove(); ended.Store(true); deleted <- err }()
							eventually(t, "nothing is stopped", func() bool {
								d.s.live.mu.Lock()
								defer d.s.live.mu.Unlock()
								return d.s.live.deleting[e.ID] || ended.Load()
							})
						})
					}
				}
				w, err := d.s.worker("w1")
				d.must(err)
				if err := p.run(d, w, e); (err != nil) != (step == "exec before" || kind == "a refresh") {
					t.Errorf("the publish: %v", err)
				}
				d.must(ends(t, deleted))
				d.allGone(d.m)
				_, err = d.s.store.addEnvironment(api.Environment{Slug: "app"}, true)
				d.must(err)
			})
		}
	}
}

// Nor does what was cut off on a machine that is away keep a deleted environment's
// name, or come back with the machine.
func TestEnvironmentDeletedAfterACutOffPublish(t *testing.T) {
	for kind, p := range publishes {
		for _, step := range []string{"exec before", "rename before", "rename after"} {
			t.Run(kind+", "+step, func(t *testing.T) {
				d, m, e := newPublishing(t, p.build)
				killed, goOn := make(chan struct{}), make(chan struct{})
				var once sync.Once
				m.at = func(call, _, when string) {
					if call+" "+when == step {
						once.Do(func() { close(killed); <-goOn })
					}
				}
				w, err := d.s.worker("w1")
				d.must(err)
				done := background(func() error { return p.run(d, w, e) })
				<-killed
				d.s.store.close()
				d.restart()
				close(goOn)
				if err := ends(t, done); err == nil {
					t.Fatal("a killed lead published")
				}
				_, err = d.rmEnvironment(t.Context(), e.ID, true)
				d.must(err)
				_, err = d.s.store.addEnvironment(api.Environment{Slug: "app"}, true)
				d.must(err)
				m.join(t, d.s)
				d.s.finishRemovals(t.Context())
				d.allGone(d.m)
			})
		}
	}
}

// v1 is removed (template rm --force) while it's being built for another class.
func TestVersionRemovedDuringItsClassBuild(t *testing.T) {
	p := publishes["a build for a class"]
	d, m, e := newPublishing(t, p.build)
	d.must(d.s.store.addTemplate(api.Template{Environment: e.ID, Version: 2, Box: "app-v2", VCPUs: 1, MemMiB: 1024, Created: time.Now()}))
	v1, err := d.s.store.templates(e.ID)
	d.must(err)
	var once sync.Once
	m.at = func(call, _, when string) {
		if call == "boot" && when == "after" {
			once.Do(func() {
				if _, err := d.s.removeTemplateVersion(context.Background(), api.TemplateRmParams{Environment: e.ID, Version: 1, Force: true}); err != nil {
					t.Error(err)
				}
			})
		}
	}
	w, err := d.s.worker("w1")
	d.must(err)
	if err := d.s.buildForClass(t.Context(), v1[1], w, io.Discard); !errors.Is(err, errVersionRemoved) {
		t.Fatalf("the build: %v", err)
	}
	eventually(t, "something is left to do", func() bool { return len(intentsLeft(t, d.s)) == 0 })
	boxes, err := d.s.store.boxes()
	d.must(err)
	for _, b := range boxes {
		if _, ok := m.named(b.ID); !ok {
			t.Errorf("the lead lists %s (%s, %s), which its machine doesn't have", b.ID, b.Kind, b.State)
		}
	}
	if _, ok := m.named(p.build); ok {
		t.Error("the build of a version that's gone is left")
	}
}

// A version the restored lead doesn't know is removed, as docs/backups.md says to.
func TestUnknownVersionIsPurgedWithItsBox(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	backup := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), backup))
	w, err := d.s.worker("w1")
	d.must(err)
	d.must(publishes["a new version"].run(d, w, e))
	first, _ := m.named("app-v2")
	d.s.environmentRecord(t.Context(), e.ID)
	name := d.backup(d.s.versionStore(e.ID, first.UID))

	d.s.store.close()
	d.must(putBack(backup, d.s.store.path))
	d.restart()
	m.join(t, d.s)
	if b, err := d.s.store.box("app-v2"); err != nil || b.Kind != api.BoxWork || b.Environment != e.ID || b.UID != first.UID {
		t.Fatalf("taken back as %+v, %v", b, err)
	}
	d.rm("app-v2")
	eventually(t, "something is left to do", func() bool { return len(intentsLeft(t, d.s)) == 0 })
	if d.stored(name) {
		t.Fatalf("%s is still in the bucket, and nothing is left that would delete it", name)
	}
}

// The machine's link goes dead without closing as the trial box is removed. It dials
// again, and is taken in just as the lead gives up on that removal.
func TestPublishBegunOverAReplacedConnection(t *testing.T) {
	old := defaultWaits
	defaultWaits.remove = time.Second
	t.Cleanup(func() { defaultWaits = old })
	d, m, e := newPublishing(t, "app-template")
	w, err := d.s.worker("w1")
	d.must(err)
	var rm, rename sync.Once
	joined := make(chan struct{})
	m.onRm = func(_, box, when string) {
		if strings.Contains(box, "-try-") && when == "before" {
			rm.Do(func() {
				go func() { defer close(joined); m.join(t, d.s) }()
				<-w.sess.CloseChan() // nothing comes back over the dead link
			})
		}
	}
	m.at = func(call, _, when string) {
		if call == "rename" && when == "before" {
			rename.Do(func() { <-w.sess.CloseChan() })
		}
	}
	perr := publishes["a new version"].run(d, w, e)
	<-joined
	if now, err := d.s.worker("w1"); err != nil || now == w {
		t.Fatalf("w1 isn't on its new connection: %v", err)
	}
	for range 20 {
		d.s.finishRemovals(t.Context())
		time.Sleep(100 * time.Millisecond)
	}
	for _, in := range intentsLeft(t, d.s) {
		t.Errorf("w1 is connected, and this is left: %s of %s", in.kind, in.target)
	}
	if _, err := d.s.store.box("app-v2"); err != nil {
		t.Errorf("the publish: %v; the lead: %v; w1 has %+v", perr, err, m.boxes())
	}
}

// The lead is restored from a backup taken while a publish waited for its machine; the
// template box has been built again since.
func TestOldPublishLeavesANewerBuild(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	var cut sync.Once
	m.at = func(call, _, when string) {
		if call == "rename" && when == "before" {
			cut.Do(m.close)
		}
	}
	// The machine never gets to the rename.
	real := m.boxes()
	w, err := d.s.worker("w1")
	d.must(err)
	if err := publishes["a new version"].run(d, w, e); err == nil {
		t.Fatal("published")
	}
	eventually(t, "w1 is still connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
	m.idle()
	backup := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), backup))

	// Built again from other commits, not tried, and asleep.
	m.mu.Lock()
	m.has = []api.Box{real[0], {ID: "app-template", State: api.BoxAsleep, Class: "intel", Image: "another build", VCPUs: 1, MemMiB: 1024, Generation: 7, Created: time.Now()}}
	m.mu.Unlock()
	d.s.store.close()
	d.must(putBack(backup, d.s.store.path))
	d.restart()
	m.join(t, d.s)
	v, err := d.s.store.templateInUse(e.ID)
	d.must(err)
	b, ok := m.named(v.Box)
	if ok && b.Image == "another build" {
		t.Fatalf("v%d, recorded with commits %v, is a build made later that nobody tried", v.Version, v.Commits)
	}
}

var rawDB = regexp.MustCompile(`(?i)constraint|sqlite|sql:|SQL logic`)

// A box that picked a version just before it was removed is told so.
func TestBuildOfARemovedVersion(t *testing.T) {
	d, _, e := newPublishing(t, "")
	w, err := d.s.worker("w1")
	d.must(err)
	err = d.s.buildForClass(t.Context(), api.Template{Environment: e.ID, Version: 9}, w, io.Discard)
	if !errors.Is(err, errVersionRemoved) {
		t.Fatalf("got %v, want %v", err, errVersionRemoved)
	}
}

// Everything that makes or removes a version at once, with a machine that comes and goes.
func TestVersionsUnderStress(t *testing.T) {
	old := defaultWaits
	defaultWaits.room, defaultWaits.remove = 20*time.Millisecond, time.Second
	t.Cleanup(func() { defaultWaits = old })
	for seed := range 6 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			d, m, e := newPublishing(t, "")
			raw := mustJSON(api.TemplateParams{Environment: e.ID, VCPUs: 1, MemMiB: 1024, QuietTimeout: time.Second, BuildTimeout: time.Minute})
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			var mu sync.Mutex
			ends, bad := map[string]int{}, []string{}
			note := func(op string, err error) {
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					ends[op+" ok"]++
					return
				}
				ends[op+" refused"]++
				if rawDB.MatchString(err.Error()) {
					bad = append(bad, op+": "+err.Error())
				}
			}
			stop := time.Now().Add(1500 * time.Millisecond)
			var wg sync.WaitGroup
			run := func(n uint64, op string, do func(r *rand.Rand) error) {
				wg.Go(func() {
					r := rand.New(rand.NewPCG(uint64(seed), n))
					for time.Now().Before(stop) {
						time.Sleep(time.Duration(r.IntN(30)) * time.Millisecond)
						note(op, do(r))
					}
				})
			}
			snap := func(*rand.Rand) error {
				_, err := d.s.templatePublish(ctx, raw, rpc.NewOutWriters(io.Discard, io.Discard))
				return err
			}
			run(1, "publish", snap)
			run(2, "publish", snap)
			run(3, "refresh", func(*rand.Rand) error {
				v, err := d.s.store.templateInUse(e.ID)
				if err == nil {
					_, err = d.s.tryRefreshVersion(ctx, e.ID, v.Version)
				}
				return err
			})
			class := func(*rand.Rand) error {
				v, err := d.s.store.templateInUse(e.ID)
				if err != nil {
					return err
				}
				d.s.store.exec(`UPDATE boxes SET class = 'amd' WHERE id = ?`, v.Box)
				w, err := d.s.worker("w1")
				if err != nil {
					return err
				}
				return d.s.buildForClass(ctx, v, w, io.Discard)
			}
			run(4, "class", class)
			run(5, "class", class)
			run(6, "rm version", func(r *rand.Rand) error {
				vs, err := d.s.store.templates(e.ID)
				if err != nil || len(vs) < 2 {
					return err
				}
				_, err = d.s.removeTemplateVersion(ctx, api.TemplateRmParams{Environment: e.ID, Version: vs[1+r.IntN(len(vs)-1)].Version, Force: true})
				return err
			})
			run(7, "prune", func(*rand.Rand) error { d.s.pruneVersions(ctx, e.ID); return nil })
			if seed%2 == 1 {
				run(8, "reconnect", func(r *rand.Rand) error {
					time.Sleep(time.Duration(100+r.IntN(200)) * time.Millisecond)
					m.close()
					m.idle()
					m.join(t, d.s)
					return nil
				})
			}
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(50 * time.Second):
				t.Fatal("something hangs")
			}
			m.close()
			eventually(t, "still connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
			m.join(t, d.s)
			eventually(t, "something is left", func() bool { d.s.finishRemovals(ctx); return len(intentsLeft(t, d.s)) == 0 })
			for _, b := range bad {
				t.Errorf("a database error: %s", b)
			}
			vs, err := d.s.store.templates(e.ID)
			d.must(err)
			for _, v := range vs {
				b, err := d.s.store.box(v.Box)
				there, ok := m.named(v.Box)
				if err != nil || !ok || b.UID != there.UID {
					t.Errorf("v%d: lead %q (%v), machine %v %q", v.Version, b.UID, err, ok, there.UID)
				}
			}
			boxes, err := d.s.store.boxes()
			d.must(err)
			for _, b := range m.boxes() {
				if !slices.ContainsFunc(boxes, func(o api.Box) bool { return o.ID == b.ID }) {
					t.Errorf("only the machine has %s", b.ID)
				}
			}
			for _, b := range boxes {
				if _, ok := m.named(b.ID); !ok || strings.Contains(b.ID, "-try-") {
					t.Errorf("the lead lists %s: on the machine: %v", b.ID, ok)
				}
			}
			t.Log(ends)
		})
	}
}
