package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (v *repoVM) write(box, file, content string) {
	v.t.Helper()
	if err := os.WriteFile(filepath.Join(v.ws(box), file), []byte(content), 0o600); err != nil {
		v.t.Fatal(err)
	}
}

// holds fails unless file in box has content, "" for no such file.
func (v *repoVM) holds(box, file, content string) {
	v.t.Helper()
	got, err := os.ReadFile(filepath.Join(v.ws(box), file))
	if string(got) != content || content != "" && err != nil {
		v.t.Errorf("%s in %s is %q (%v), want %q", file, box, got, err, content)
	}
}

func (v *repoVM) secrets(environment string, files ...string) {
	v.t.Helper()
	var put []guestproto.File
	for i := 0; i < len(files); i += 2 {
		put = append(put, guestproto.File{Path: files[i], Data: []byte(files[i+1])})
	}
	if _, err := v.s.secretsPut(v.t.Context(), mustJSON(api.Secrets{Environment: environment, Files: put}), nil); err != nil {
		v.t.Fatal(err)
	}
}

// A box from a snapshot has the files of when it was saved, after its box changed and
// after it was deleted, on a branch of its own, with the environment's secret files as
// they are now.
func TestBoxFromSnapshot(t *testing.T) {
	v := newRepoVM(t, "app")
	e := v.environment("app", map[string]string{".": "app"})
	v.secrets(e.ID, ".env", "old", "gone.key", "old")
	v.template("app", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "src", "environment": e.ID, "ttl": "9h"}, http.StatusCreated)
	v.write("src", "work", "as saved")
	v.call(http.MethodPatch, "/v1/boxes/src/network", map[string]any{"egress": "allowlist", "domains": []string{"go.dev"}, "inbound": "locked"}, http.StatusOK)

	var sn api.Snapshot
	if err := json.Unmarshal(v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": "src", "name": "before"}, http.StatusCreated), &sn); err != nil {
		t.Fatal(err)
	}
	if sn.Name != "before" || sn.Box != "src" || sn.Environment != e.ID || sn.SizeBytes != 5<<20 || sn.VCPUs != 1 || sn.MemMiB != 1024 || sn.Machine != "m1" || sn.InBucket {
		t.Errorf("snapshot = %+v", sn)
	}
	if b, err := v.s.store.box("before"); err != nil || b.State != api.BoxAsleep || b.Expires != nil {
		t.Errorf("the snapshot's box = %+v, %v", b, err)
	}
	v.write("src", "work", "changed since")
	v.secrets(e.ID, ".env", "new", "added.key", "new")

	check := func(box string) {
		t.Helper()
		v.holds(box, "work", "as saved")
		v.holds(box, ".env", "new")
		v.holds(box, "added.key", "new")
		v.holds(box, "gone.key", "")
		if branch := gitIn(t, v.ws(box), "branch", "--show-current"); branch != "hutch/"+box {
			t.Errorf("%s is on %s", box, branch)
		}
		b, err := v.s.store.box(box)
		if err != nil || b.Kind != api.BoxWork || b.Environment != e.ID || b.Expires != nil {
			t.Errorf("%s = %+v, %v", box, b, err)
		}
		if egress, domains, inbound := v.s.store.boxNetwork(box); egress != keys.EgressAllowlist || !slices.Equal(domains, []string{"go.dev"}) || inbound != api.InboundLocked {
			t.Errorf("%s reaches %s %v, inbound %s", box, egress, domains, inbound)
		}
	}
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "one", "from": "before"}, http.StatusCreated)
	check("one")
	v.call(http.MethodDelete, "/v1/boxes/src?force=true", nil, http.StatusOK)
	v.call(http.MethodPost, "/v1/boxes/before/fork", map[string]any{"name": "two"}, http.StatusCreated)
	check("two")
	v.holds("before", "work", "as saved")
	v.holds("before", ".env", "old")

	for _, id := range []string{"one", "two"} {
		v.call(http.MethodDelete, "/v1/boxes/"+id+"?force=true", nil, http.StatusOK)
	}
	if got := v.call(http.MethodDelete, "/v1/environments/app", nil, http.StatusConflict); !strings.Contains(string(got), "delete its snapshots first: before") {
		t.Errorf("deleting the environment: %s", got)
	}
	v.call(http.MethodDelete, "/v1/snapshots/before", nil, http.StatusOK)
	v.call(http.MethodGet, "/v1/snapshots/before", nil, http.StatusNotFound)
	v.call(http.MethodDelete, "/v1/environments/app", nil, http.StatusOK)
}

// A copy waits for room like any box, and a sleep or delete of what it copies,
// which would have to wait for it, calls it off.
func TestCopyWaitsForRoom(t *testing.T) {
	old := defaultWaits
	defaultWaits.room = 20 * time.Millisecond
	t.Cleanup(func() { defaultWaits = old })
	v := newRepoVM(t, "app")
	e := v.environment("app", map[string]string{".": "app"})
	v.template("app", map[string]any{})
	v.fork(e.ID, "src")
	if _, err := v.s.saveSnapshot(t.Context(), "src", "saved"); err != nil {
		t.Fatal(err)
	}
	limit := func(n int) {
		t.Helper()
		d, err := v.s.store.config("machine")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := v.s.store.putConfig("machine", d.Version, fmt.Sprintf("version = 1\nlimits.awake_boxes = %d\n", n)); err != nil {
			t.Fatal(err)
		}
	}
	queued := func(id, source string) <-chan error {
		t.Helper()
		limit(1)
		copying := background(func() error {
			_, err := v.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: id, Source: source}), nil)
			return err
		})
		waits(t, copying)
		eventually(t, id+" is not waiting for room", func() bool { return v.s.queued.Load() == 1 })
		return copying
	}
	calledOff := func(id, source string, why error, call func() error) {
		t.Helper()
		copying := queued(id, source)
		if err := ends(t, background(call)); err != nil {
			t.Fatal(err)
		}
		if err := ends(t, copying); !errors.Is(err, why) {
			t.Fatalf("copy of %s: %v, want %v", source, err, why)
		}
		if _, err := v.s.store.box(id); rpc.KindOf(err) != rpc.NotFound {
			t.Fatalf("%s is there: %v", id, err)
		}
	}

	copying := queued("copy", "src")
	limit(2)
	if err := ends(t, copying); err != nil {
		t.Fatal(err)
	}
	calledOff("copy-of-running", "src", errSlept, func() error {
		_, err := v.s.boxSleep(t.Context(), mustJSON(api.IDParams{ID: "src"}), nil)
		return err
	})
	calledOff("copy-of-snapshot", "saved", errRemoved, func() error {
		_, err := v.s.removeSnapshot(t.Context(), "saved")
		return err
	})
}

// A secret file changed in the box before it was saved isn't the environment's.
func TestBoxFromSnapshotOfEditedSecrets(t *testing.T) {
	v := newRepoVM(t)
	e := v.environment("app", nil)
	v.secrets(e.ID, ".env", "current")
	v.template("app", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "src", "environment": e.ID}, http.StatusCreated)
	v.write("src", ".env", "edited in the box")
	v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": "src", "name": "before"}, http.StatusCreated)
	restarts := len(v.services)
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "one", "from": "before"}, http.StatusCreated)
	v.holds("one", ".env", "current")
	if len(v.services) != restarts {
		t.Error("its services were restarted, though the environment's secrets are those they started with")
	}
}

// Saving a box keeps what is known of its secret files, whether or not its disk is
// sure to have them, and a box from the snapshot has the environment's alone.
func TestSnapshotKeepsTheSecretRecord(t *testing.T) {
	for name, certain := range map[string]bool{"certain": true, "uncertain": false} {
		t.Run(name, func(t *testing.T) {
			v := newRepoVM(t)
			e := v.environment("app", nil)
			v.secrets(e.ID, ".env", "current", "gone.key", "old")
			v.template("app", map[string]any{})
			v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "src", "environment": e.ID}, http.StatusCreated)
			b, err := v.s.store.box("src")
			if err != nil {
				t.Fatal(err)
			}
			m, err := v.s.store.meta("src")
			if err != nil {
				t.Fatal(err)
			}
			// Written since save 4, as applying config leaves it, and then slept: at a
			// newer save, or back at that one.
			m.secretState.Generation = 4
			if err := v.s.store.setBoxSecrets("src", m.secretState, false); err != nil {
				t.Fatal(err)
			}
			b.State, b.Generation = api.BoxAsleep, 5
			if !certain {
				b.Generation = 4
			}
			if err := v.s.store.putBox(b); err != nil {
				t.Fatal(err)
			}
			src, err := v.s.store.meta("src")
			if err != nil || (src.secretState.Files != nil) != certain {
				t.Fatalf("the source's record = %+v, %v", src.secretState, err)
			}
			v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": "src", "name": "before"}, http.StatusCreated)
			if now, err := v.s.store.meta("src"); err != nil || !reflect.DeepEqual(now.secretState, src.secretState) {
				t.Errorf("saving it made the source's record %+v, %v from %+v", now.secretState, err, src.secretState)
			}
			want := src.secretState
			want.Generation = 0 // the source's save, which says nothing of the snapshot's
			if saved, err := v.s.store.meta("before"); err != nil || !reflect.DeepEqual(saved.secretState, want) {
				t.Errorf("the snapshot's record = %+v, %v, want %+v", saved.secretState, err, want)
			}
			v.secrets(e.ID, ".env", "current")
			v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "one", "from": "before"}, http.StatusCreated)
			v.holds("one", ".env", "current")
			v.holds("one", "gone.key", "")
		})
	}
}

// Only a box someone works in is saved, under a name nothing has.
func TestSaveSnapshotRefused(t *testing.T) {
	v := newRepoVM(t)
	e := v.environment("app", nil)
	v.template("app", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "src", "environment": e.ID}, http.StatusCreated)
	v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": "src", "name": "before"}, http.StatusCreated)
	for _, c := range []struct {
		box, name, says string
		want            int
	}{
		{"src", "before", "already exists", http.StatusConflict},
		{"src", "src", "already exists", http.StatusConflict},
		{"src", "app-v7", "reserved", http.StatusConflict},
		{"src", "Not a name", "invalid snapshot name", http.StatusBadRequest},
		{"app-v1", "x", "isn't a box you work in", http.StatusBadRequest},
		{"before", "x", "isn't a box you work in", http.StatusBadRequest},
		{"nope", "x", "no box", http.StatusNotFound},
	} {
		if got := v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": c.box, "name": c.name}, c.want); !strings.Contains(string(got), c.says) {
			t.Errorf("save %s as %s: %s, want %q", c.box, c.name, got, c.says)
		}
	}
	// Its name is a box's too.
	if got := v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "before", "environment": e.ID}, http.StatusConflict); !strings.Contains(string(got), "a snapshot called") {
		t.Errorf("a box of its name: %s", got)
	}
	in := intent{id: "create n", kind: intentCreate, target: "half", worker: "w1", intentData: intentData{UID: "b-half"}}
	if err := v.s.store.putCreate(in, true); err != nil {
		t.Fatal(err)
	}
	if err := v.s.store.putBox(api.Box{ID: "half", Worker: "w1", State: api.BoxRunning, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if got := v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": "half", "name": "x"}, http.StatusConflict); !strings.Contains(string(got), "still being created") {
		t.Errorf("save a box being created: %s", got)
	}
}

// A retry with the same key gets the first snapshot.
func TestSaveSnapshotIdempotent(t *testing.T) {
	v := newRepoVM(t)
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "src", "image": "base"}, http.StatusCreated)
	save := func(name string) (string, error) {
		return mcpTool(t, v.s, &api.APIToken{Scopes: []string{"admin"}}, "hutch_save_snapshot", map[string]any{"box": "src", "name": name, "idempotency_key": "k"})
	}
	for range 2 {
		if sn, err := save("before"); err != nil || !strings.Contains(sn, `"name":"before"`) {
			t.Fatalf("save = %s, %v", sn, err)
		}
	}
	if _, err := save("other"); err == nil || err.Error() != errIdempotencyMismatch.Error() {
		t.Fatalf("the key for another: %v", err)
	}
}

// A snapshot is in no list of boxes, and every route of a box but fork refuses it,
// saying what it is.
func TestSnapshotIsNoBox(t *testing.T) {
	v := newRepoVM(t)
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "src", "image": "base"}, http.StatusCreated)
	v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": "src", "name": "before"}, http.StatusCreated)
	if got := v.call(http.MethodGet, "/v1/boxes", nil, http.StatusOK); strings.Contains(string(got), "before") {
		t.Errorf("GET /v1/boxes = %s", got)
	}
	if err := v.s.refreshEvents(); err != nil {
		t.Fatal(err)
	}
	ch, start := v.s.events.subscribe()
	v.s.events.unsubscribe(ch)
	if data, _ := json.Marshal(start); strings.Contains(string(data), "before") {
		t.Errorf("events start with %s", data)
	}
	tried := 0
	fill := strings.NewReplacer("{id}", "before", "{n}", "1", "{cid}", "c", "{port}", "80", "{share}", "s", "{sha}", "abc", "{op}", "commit", "{rest...}", "x", "{rest}", "x")
	for path, methods := range apiOps {
		if !strings.HasPrefix(path, "/v1/boxes/{id}") || path == "/v1/boxes/{id}/fork" {
			continue
		}
		for method := range methods {
			tried++
			if got := v.call(strings.ToUpper(method), fill.Replace(path), map[string]any{}, http.StatusConflict); !strings.Contains(string(got), "start a box from it, or delete it") {
				t.Errorf("%s %s: %s", method, path, got)
			}
		}
	}
	if tried < 40 {
		t.Errorf("only %d routes of boxes were tried", tried)
	}
	// What the CLI calls that is no route.
	for name, h := range map[string]rpc.Handler{
		"sleep": v.s.boxSleep, "wake": v.s.boxWake, "exec": v.s.boxExec,
	} {
		if _, err := h(t.Context(), mustJSON(map[string]any{"id": "before", "argv": []string{"true"}}), nil); err == nil || !strings.Contains(err.Error(), "start a box from it, or delete it") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := v.s.createShare(api.ShareCreateParams{Box: "before", Port: 80}, nil); err == nil || !strings.Contains(err.Error(), "is a snapshot") {
		t.Errorf("share: %v", err)
	}
	v.call(http.MethodDelete, "/v1/snapshots/src", nil, http.StatusNotFound)
	if _, err := v.s.store.box("src"); err != nil {
		t.Errorf("deleting the snapshot src: %v", err)
	}
}

// What a token can reach by way of a snapshot is what it can reach without.
func TestSnapshotTokens(t *testing.T) {
	e := newCopyEnv(t)
	app, other := e.environment(t, "app", "", false), e.environment(t, "other", "", false)
	secluded := e.environment(t, "secluded", "", true)
	e.source(t, "plain", app, keys.EgressDeny)
	e.source(t, "held", app, keys.EgressDeny)
	e.source(t, "theirs", other, keys.EgressDeny)
	e.source(t, "alone", "", keys.EgressDeny)
	e.source(t, "apart", secluded, keys.EgressOpen)
	if err := e.s.store.setBoxCredentials("held", []string{"default:gh"}); err != nil {
		t.Fatal(err)
	}
	token := func(p api.TokenCreateParams) string {
		t.Helper()
		if p.Name = "t"; p.Scopes == nil {
			p.Scopes = []string{"boxes:read", "boxes:write"}
		}
		tok, err := e.s.createToken(p)
		if err != nil {
			t.Fatal(err)
		}
		return tok.Secret
	}
	do := func(method, path, secret string, body any, want int) string {
		t.Helper()
		return string(wantStatus(t, doHTTPJSON(t, method, e.url+path, secret, body), want, method+" "+path))
	}
	save := func(secret, box, name string, want int) {
		t.Helper()
		do(http.MethodPost, "/v1/snapshots", secret, map[string]any{"box": box, "name": name}, want)
	}
	for _, box := range []string{"plain", "held", "theirs", "alone", "apart"} {
		save(e.admin.Secret, box, box+"-s", http.StatusCreated)
	}
	list := func(secret, query string) string {
		t.Helper()
		var names []string
		for _, sn := range func() (out []api.Snapshot) {
			if err := json.Unmarshal([]byte(do(http.MethodGet, "/v1/snapshots"+query, secret, nil, http.StatusOK)), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}() {
			names = append(names, sn.Name)
		}
		slices.Sort(names)
		return strings.Join(names, " ")
	}

	reads, writes := token(api.TokenCreateParams{Scopes: []string{"boxes:read"}}), token(api.TokenCreateParams{})
	inApp := token(api.TokenCreateParams{Environment: app, Scopes: []string{"boxes:read", "boxes:write", "logins"}})
	named := token(api.TokenCreateParams{Boxes: []string{"plain", "plain-s", "alone-s", "new"}})
	noProfile := token(api.TokenCreateParams{Scopes: []string{"boxes:read", "boxes:write", "logins"}, Profiles: []string{}})

	for _, c := range []struct{ secret, query, want string }{
		{reads, "", "alone-s apart-s held-s plain-s theirs-s"},
		{reads, "?environment=app", "held-s plain-s"},
		{reads, "?box=alone", "alone-s"},
		{inApp, "", "held-s plain-s"},
		{inApp, "?environment=other", ""},
		{named, "", "alone-s plain-s"},
	} {
		if got := list(c.secret, c.query); got != c.want {
			t.Errorf("list%s = %q, want %q", c.query, got, c.want)
		}
	}

	save(reads, "plain", "x", http.StatusForbidden)
	save(writes, "held", "x", http.StatusForbidden) // a fork of it needs the logins scope
	save(noProfile, "held", "x", http.StatusForbidden)
	save(inApp, "theirs", "x", http.StatusForbidden)
	save(inApp, "nope", "x", http.StatusForbidden)
	save(named, "alone", "new", http.StatusForbidden)
	save(named, "plain", "x", http.StatusForbidden)
	save(named, "plain", "new", http.StatusCreated)
	save(inApp, "held", "mine", http.StatusCreated)

	for _, c := range []struct{ secret, name string }{{inApp, "theirs-s"}, {inApp, "alone-s"}, {named, "held-s"}} {
		do(http.MethodGet, "/v1/snapshots/"+c.name, c.secret, nil, http.StatusForbidden)
		do(http.MethodDelete, "/v1/snapshots/"+c.name, c.secret, nil, http.StatusForbidden)
		do(http.MethodPost, "/v1/boxes/"+c.name+"/fork", c.secret, map[string]any{"name": "new"}, http.StatusForbidden)
		do(http.MethodPost, "/v1/boxes", c.secret, map[string]any{"id": "new2", "from": c.name}, http.StatusForbidden)
	}
	do(http.MethodDelete, "/v1/snapshots/plain-s", reads, nil, http.StatusForbidden)

	from := func(secret, name string, more map[string]any, want int) string {
		t.Helper()
		body := map[string]any{"from": name}
		for k, v := range more {
			body[k] = v
		}
		code, got := e.post(t, secret, "/v1/boxes", body)
		if code != want {
			t.Errorf("a box from %s with %v: %d %s, want %d", name, more, code, got, want)
		}
		return got
	}
	// Its secret files are the environment's now, which this token may not have.
	do(http.MethodDelete, "/v1/snapshots/new", named, nil, http.StatusOK)
	from(named, "plain-s", map[string]any{"id": "new"}, http.StatusForbidden)
	from(named, "alone-s", map[string]any{"id": "new"}, http.StatusCreated)
	from(writes, "held-s", nil, http.StatusForbidden)
	from(writes, "plain-s", map[string]any{"credentials": []string{"gh"}}, http.StatusForbidden)
	from(inApp, "plain-s", map[string]any{"credentials": []string{"gh"}}, http.StatusBadRequest)
	from(writes, "plain-s", map[string]any{"egress": "open"}, http.StatusForbidden)

	// One of an isolated environment has none of its box's looser network, and no logins.
	from(e.admin.Secret, "apart-s", map[string]any{"credentials": []string{"gh"}}, http.StatusBadRequest)
	made := from(e.admin.Secret, "apart-s", nil, http.StatusCreated)
	b, err := e.s.store.box(made)
	creds, _ := e.s.store.boxCredentials(made)
	if egress, _, _ := e.s.store.boxNetwork(made); err != nil || b.Environment != secluded || egress != keys.EgressDeny || len(creds) != 0 {
		t.Errorf("a box of an isolated environment's snapshot: %+v, %v, egress %s, logins %v", b, err, egress, creds)
	}
	// Saved before its environment was isolated, it may hold logins.
	was, err := e.s.store.environment(app)
	if err != nil {
		t.Fatal(err)
	}
	was.Isolated = true
	if err := e.s.store.updateEnvironment(was); err != nil {
		t.Fatal(err)
	}
	from(e.admin.Secret, "plain-s", nil, http.StatusConflict)
}

// savedOn is x saved as the snapshot s on w1, and in the bucket.
func savedOn(t *testing.T) (d *deleting, w1, w2 *keeper) {
	t.Helper()
	d, w1, w2 = two(t)
	d.must(d.s.store.recordBoxNetwork("x", keys.EgressDeny, nil, nil, api.InboundProxy), d.s.store.setBoxCredentials("x", []string{}))
	_, err := d.s.saveSnapshot(t.Context(), "x", "s")
	d.must(err)
	// As its machine reports it once it's uploaded.
	b, err := d.s.store.box("s")
	b.Uploaded = 1
	d.must(err, d.s.store.putBox(b))
	return d, w1, w2
}

// A snapshot is used after its machine is lost, from the bucket. If that machine
// returns, its copy goes: it can't be newer.
func TestSnapshotOutlivesItsMachine(t *testing.T) {
	d, w1, w2 := savedOn(t)
	if sn, err := d.s.snapshot("s"); err != nil || !sn.InBucket {
		t.Fatalf("snapshot = %+v, %v", sn, err)
	}
	w1.close()
	eventually(t, "w1 is connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
	if _, err := d.s.boxFork(t.Context(), mustJSON(api.ForkParams{Source: "s", ID: "early"}), nil); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("a copy while its machine is away: %v", err)
	}
	d.must(d.s.lose(t.Context(), api.Worker{ID: "w1", Name: "w1"}, rpc.NewOutWriters(io.Discard, io.Discard)))
	if sn, err := d.s.snapshot("s"); err != nil || sn.Machine != "w1 (lost)" {
		t.Fatalf("snapshot = %+v, %v", sn, err)
	}
	// Two at once restore it once.
	restores := 0
	w2.onRestore = func(p api.RestoreParams) {
		if p.ID == "s" {
			restores++
		}
	}
	made := make([]<-chan error, 2)
	for i := range made {
		made[i] = background(func() error {
			_, err := d.s.boxFork(t.Context(), mustJSON(api.ForkParams{Source: "s", ID: fmt.Sprint("n", i)}), nil)
			return err
		})
	}
	for _, m := range made {
		d.must(ends(t, m))
	}
	if b, err := d.s.store.box("s"); err != nil || b.Worker != "w2" || b.Kind != api.BoxSnapshot || b.State != api.BoxAsleep || restores != 1 {
		t.Fatalf("s = %+v, %v after %d restores", b, err, restores)
	}
	again := &keeper{fakeMachine: fakeMachine{id: "w9"}}
	d.must(d.s.store.ensureWorker("w9", "w9"))
	again.has = w1.list()
	again.join(t, d.s)
	eventually(t, "its old copy is left", func() bool { _, there := again.named("s"); return !there })
	if _, err := d.s.store.box("s-returned"); err == nil {
		t.Error("the old copy was kept under another name")
	}
}

// A machine being removed hands its snapshots to another first.
func TestSnapshotMovesOffItsMachine(t *testing.T) {
	d, _, w2 := savedOn(t)
	d.must(d.s.moveOff(t.Context(), api.Worker{ID: "w1", Name: "w1"}, io.Discard, io.Discard))
	if b, err := d.s.store.box("s"); err != nil || b.Worker != "w2" || b.Kind != api.BoxSnapshot || b.State != api.BoxAsleep {
		t.Fatalf("s = %+v, %v", b, err)
	}
	if b, ok := w2.named("s"); !ok || b.State != api.BoxAsleep {
		t.Fatalf("w2 has %+v", b)
	}
}

// A lead restored from before the snapshot was saved takes it back as one.
func TestSnapshotTakenBackByARestoredLead(t *testing.T) {
	d, w1, _ := two(t)
	d.must(d.s.store.recordBoxNetwork("x", keys.EgressDeny, nil, nil, api.InboundProxy), d.s.store.setBoxCredentials("x", []string{}))
	older := filepath.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), older))
	_, err := d.s.saveSnapshot(t.Context(), "x", "s")
	d.must(err)
	d.backTo(older)
	w1.join(t, d.s)
	eventually(t, "it isn't back", func() bool { _, err := d.s.snapshot("s"); return err == nil })
	if _, err := d.s.awake(t.Context(), "s"); err == nil {
		t.Error("it was woken")
	}
}

// Nothing Hutch does by itself removes or changes a snapshot, and deleting it leaves
// nothing of it, on its machine or in the bucket, and its box as it was.
func TestSnapshotStaysUntilDeleted(t *testing.T) {
	d, w1, _ := savedOn(t)
	_, _, err := d.s.store.putConfig("machine", 0, "version = 1\nretention.box_checkpoints = 1\n")
	d.must(err)
	_, err = d.s.store.exec(`UPDATE boxes SET state_since = ?, updated = ?`, time.Now().AddDate(-1, 0, 0), time.Now().AddDate(-1, 0, 0))
	d.must(err)
	d.s.archiveIdle(t.Context())
	d.s.removeExpired(t.Context())
	_, err = d.s.gc(t.Context())
	d.must(err)
	if x, err := d.s.store.box("x"); err != nil || x.State != api.BoxArchived {
		t.Fatalf("its box = %+v, %v: want what a year asleep does to one", x, err)
	}
	b, err := d.s.store.box("s")
	if err != nil || b.State != api.BoxAsleep || b.Generation != 1 || backupsOf(d, b.UID) != 1 {
		t.Fatalf("s = %+v, %v, with %d backups", b, err, backupsOf(d, b.UID))
	}
	pending, err := d.s.removeSnapshot(t.Context(), "s")
	if err != nil || pending != "" {
		t.Fatalf("delete: %q, %v", pending, err)
	}
	if _, there := w1.named("s"); there || backupsOf(d, b.UID) != 0 || backupsOf(d, "b-x") != 1 {
		t.Fatalf("left on w1: %v, %d of its backups, %d of its box's", there, backupsOf(d, b.UID), backupsOf(d, "b-x"))
	}
}

// A box deleted as it's being saved goes once it's saved, and the snapshot has what
// was the box's.
func TestBoxDeletedWhileItIsSaved(t *testing.T) {
	for i := range 12 {
		d, _, _ := two(t)
		d.must(d.s.store.recordBoxNetwork("x", keys.EgressDeny, nil, nil, api.InboundProxy), d.s.store.setBoxCredentials("x", []string{"gh"}))
		saved := background(func() error { _, err := d.s.saveSnapshot(t.Context(), "x", "s"); return err })
		time.Sleep(time.Duration(i) * time.Millisecond)
		_, rmErr := d.s.boxRm(t.Context(), api.RmParams{ID: "x", Force: true})
		err := ends(t, saved)
		if rpc.KindOf(err) == rpc.NotFound && rmErr == nil {
			continue // it was gone before
		}
		d.must(err, rmErr)
		if creds, err := d.s.store.boxCredentials("s"); err != nil || !slices.Equal(creds, []string{"gh"}) {
			t.Fatalf("the snapshot's logins = %v, %v", creds, err)
		}
		if sn, err := d.s.snapshot("s"); err != nil || sn.Box != "x" {
			t.Fatalf("snapshot = %+v, %v", sn, err)
		}
	}
}

// A lead restored from when a name was a snapshot's keeps the box that has it now, and
// the other way round, under a name of its own.
func TestNameReusedSinceTheLeadsBackup(t *testing.T) {
	for _, was := range []api.BoxKind{api.BoxSnapshot, api.BoxWork} {
		t.Run("was "+cmp.Or(string(was), "a box"), func(t *testing.T) {
			d, w1, _ := savedOn(t)
			older := filepath.Join(d.s.cfg.Dir, "older.db")
			d.must(d.s.store.copyTo(t.Context(), older))
			w1.mu.Lock()
			for i, b := range w1.has {
				if b.ID == "s" {
					w1.has[i].UID, w1.has[i].Kind = "b-another", was
				}
			}
			w1.mu.Unlock()
			if was == api.BoxWork { // the lead knows a snapshot, and the machine has a box
				d.backTo(older)
			} else {
				d.must(d.s.store.putMeta("s", boxMeta{}))
				_, err := d.s.store.exec(`UPDATE box_meta SET kind = '' WHERE box_id = 's'`)
				d.must(err, d.s.store.copyTo(t.Context(), older+"2"))
				d.backTo(older + "2")
			}
			w1.join(t, d.s)
			eventually(t, "the one on the machine isn't listed", func() bool { _, err := d.s.store.box("s-returned"); return err == nil })
			b, err := d.s.store.box("s-returned")
			if err != nil || b.Kind != was {
				t.Fatalf("s-returned = %+v, %v, want kind %q", b, err, was)
			}
		})
	}
}

// A version whose machine is lost isn't restored for a copy that's refused.
func TestCopyOfALostVersionRestoresNothing(t *testing.T) {
	d, m, _ := newPublishing(t, "")
	m.close()
	eventually(t, "w1 is connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
	_, err := d.s.boxFork(t.Context(), mustJSON(api.ForkParams{Source: "app-v1", ID: "y"}), nil)
	if err == nil || !strings.Contains(err.Error(), "is a template") {
		t.Fatalf("copying a version: %v", err)
	}
}

// moment is all there is at one: the lead's database, what w1 has, and the bucket.
type moment struct {
	name, db string
	has      []api.Box
	objects  map[string][]byte
}

// Whatever a killed hutchd had done of saving or deleting a snapshot, what's left is
// the whole of it or nothing, and its name is free then.
func TestSnapshotCutOffAtEachStep(t *testing.T) {
	for _, what := range []string{"save", "delete"} {
		t.Run(what, func(t *testing.T) {
			d, w1, _ := two(t)
			d.must(d.s.store.recordBoxNetwork("x", keys.EgressDeny, nil, nil, api.InboundLocked), d.s.store.setBoxCredentials("x", []string{"default:gh"}), d.s.store.setBoxGit("x", "topic", "main"))
			if what == "delete" {
				_, err := d.s.saveSnapshot(t.Context(), "x", "s")
				d.must(err)
			}
			var moments []moment
			var mu sync.Mutex
			look := func() {
				mu.Lock()
				defer mu.Unlock()
				m := moment{name: fmt.Sprint(len(moments)), db: filepath.Join(t.TempDir(), "hutch.db"), has: w1.list(), objects: map[string][]byte{}}
				d.must(d.s.store.copyTo(context.Background(), m.db))
				objs, err := d.down.List(context.Background(), "")
				d.must(err)
				for _, o := range objs {
					if m.objects[o.Key], err = d.down.Get(context.Background(), o.Key); err != nil {
						delete(m.objects, o.Key)
					}
				}
				moments = append(moments, m)
			}
			look()
			on := d.s.store.onChange
			d.s.store.onChange = func() { on(); look() }
			w1.onPut, w1.onRm = look, func(string, string, string) { look() }
			var err error
			if what == "save" {
				_, err = d.s.saveSnapshot(t.Context(), "x", "s")
			} else {
				_, err = d.s.removeSnapshot(t.Context(), "s")
			}
			d.s.store.onChange, w1.onPut, w1.onRm = on, nil, nil
			d.must(err)
			ends := map[bool]int{}
			for _, m := range moments {
				r := &deleting{t: t, down: &noDelete{Mem: bucket.NewMem()}}
				for k, data := range m.objects {
					d.must(r.down.Put(t.Context(), k, data, false))
				}
				dir := t.TempDir()
				key, err := os.ReadFile(filepath.Join(d.s.cfg.Dir, "master.key"))
				d.must(err, os.WriteFile(filepath.Join(dir, "master.key"), key, 0o600), os.Rename(m.db, filepath.Join(dir, "hutch.db")))
				s, err := New(Config{Dir: dir})
				d.must(err)
				t.Cleanup(func() { s.keyProxy.Shutdown(); s.store.close() })
				s.vault.Store(&vault{bucket: r.down})
				r.s = s
				k := &keeper{fakeMachine: fakeMachine{id: "w1"}}
				k.has = m.has
				k.join(t, s)
				eventually(t, "something is left to do at "+m.name, func() bool { s.settleLost(t.Context()); return len(intentsLeft(t, s)) == 0 })
				sn, err := s.snapshot("s")
				there, ok := k.named("s")
				if ends[err == nil]++; err != nil {
					if ok || rpc.KindOf(err) != rpc.NotFound || s.checkNewName("s") != nil {
						t.Errorf("%s: gone, but w1 has %+v, %v", m.name, there, err)
					}
					objs, err := r.down.List(t.Context(), durable.EnvironmentsPrefix)
					d.must(err)
					for _, o := range objs {
						if !strings.HasPrefix(o.Key, s.environmentPrefix(storageNS("", "b-x"))) {
							t.Errorf("%s: gone, but the bucket has %s", m.name, o.Key)
						}
					}
					continue
				}
				creds, _ := s.store.boxCredentials("s")
				egress, _, inbound := s.store.boxNetwork("s")
				b, _ := s.store.box("s")
				if sn.Box != "x" || sn.SizeBytes == 0 || !slices.Equal(creds, []string{"default:gh"}) || egress != keys.EgressDeny || inbound != api.InboundLocked || b.Base != "main" || !ok {
					t.Errorf("%s: %+v, logins %v, %s %s, compared with %q, on w1: %v", m.name, sn, creds, egress, inbound, b.Base, ok)
				}
			}
			if ends[true] == 0 || ends[false] == 0 {
				t.Errorf("of %d moments, %d end with the snapshot and %d without: want both", len(moments), ends[true], ends[false])
			}
		})
	}
}
