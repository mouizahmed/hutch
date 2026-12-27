//go:build linux

package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// forkOnly starts a fork without a VM: it is left asleep.
type forkOnly struct{ guestRuntime }

func (r *forkOnly) startFork(_ context.Context, b *Box) error { b.State = Asleep; return r.w.save(b) }
func (r *forkOnly) coldStart(ctx context.Context, b *Box) error {
	return r.startFork(ctx, b) // these snapshots hold no memory
}
func (r *forkOnly) stop(*Box)      {}
func (r *forkOnly) owns(*Box) bool { return false }

// copies is a worker with a sleeping box "a", uploaded, and a bucket that counts
// the chunks written to it.
type copies struct {
	t      *testing.T
	w      *Worker
	bk     *countingBucket
	st     *durable.Store
	master durable.Key
	disks  map[string][]byte
	// shared is the default template that boxes under keys of their own share.
	shared string
}

type countingBucket struct {
	*bucket.Mem
	chunks atomic.Int64
	onPut  func(key string)
	// linked: a linked machine's, which only creates objects.
	linked bool
	// fail is how many more reads and writes of a key fail.
	fail map[string]int
	// refused is a key the lead refuses this machine.
	refused string
}

func (c *countingBucket) Head(ctx context.Context, key string) (bucket.Object, error) {
	if c.fail[key] > 0 {
		c.fail[key]--
		return bucket.Object{}, errors.New("503 from the bucket")
	}
	if key == c.refused {
		return bucket.Object{}, rpc.Errorf(rpc.Forbidden, "%s isn't readable from this machine", key)
	}
	return c.Mem.Head(ctx, key)
}

func (c *countingBucket) Delete(ctx context.Context, key string) error {
	if c.linked {
		return fmt.Errorf("%s: %w", key, errors.ErrUnsupported)
	}
	return c.Mem.Delete(ctx, key)
}

func (c *countingBucket) Put(ctx context.Context, key string, data []byte, ifAbsent bool) error {
	if c.fail[key] > 0 {
		c.fail[key]--
		return errors.New("503 from the bucket")
	}
	// The lead replaces what a linked machine stored and didn't record.
	err := c.Mem.Put(ctx, key, data, ifAbsent && !(c.linked && !strings.HasPrefix(key, "chunks/")))
	if err == nil && strings.HasPrefix(key, "chunks/") {
		c.chunks.Add(1)
	}
	if c.onPut != nil {
		c.onPut(key)
	}
	return err
}

func newCopies(t *testing.T, environment string) *copies {
	w := &Worker{Root: t.TempDir(), FCVersion: "v1.17.0", vendor: "amd"}
	w.fake = &forkOnly{guestRuntime{w: w}}
	bin := w.fcBin("", "firecracker")
	gen := w.genDir("a", 1)
	for _, dir := range []string{filepath.Dir(bin), gen} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	data := make([]byte, 3*durable.ChunkSize)
	rand.Read(data)
	for path, content := range map[string][]byte{bin: nil, filepath.Join(gen, "rootfs.ext4"): data} {
		if err := os.WriteFile(path, content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := clone(filepath.Join(gen, "rootfs.ext4"), filepath.Join(w.Root, "probe")); err != nil {
		t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
	}
	bk := &countingBucket{Mem: bucket.NewMem()}
	c := &copies{t: t, w: w, bk: bk, st: &durable.Store{Bucket: bk}, master: durable.NewKey(), disks: map[string][]byte{"a": data}}
	if err := w.save(&Box{ID: "a", State: Asleep, Generation: 1, Class: w.Class(), GuestProto: guestproto.Version, Store: c.place("a", environment)}); err != nil {
		t.Fatal(err)
	}
	c.upload("a")
	return c
}

// place is box id's: under environment's key, or one of its own.
func (c *copies) place(id, environment string) *Store {
	shared := ""
	if environment == "" {
		environment, shared = "box:"+id, c.shared
	}
	return &Store{Environment: environment, Prefix: "projects/" + environment + "/boxes/" + id, Shared: shared}
}

func (c *copies) key(id string) durable.Key {
	b, err := c.w.load(id)
	if err != nil {
		c.t.Fatal(err)
	}
	return c.master.EnvironmentKey(b.Store.Environment)
}

// upload stores id and returns the chunks it wrote.
func (c *copies) upload(id string) int64 {
	c.t.Helper()
	before := c.bk.chunks.Load()
	if _, err := c.w.Upload(c.t.Context(), id, c.st, c.key(id)); err != nil {
		c.t.Fatalf("upload %s: %v", id, err)
	}
	return c.bk.chunks.Load() - before
}

// fork copies src to id, then changes one chunk of the copy and puts it to sleep.
func (c *copies) fork(src, id, environment string) {
	c.t.Helper()
	if _, err := c.w.Fork(c.t.Context(), src, id, Idle{}, nil, c.place(id, environment), false, false); err != nil {
		c.t.Fatal(err)
	}
	disk := filepath.Join(c.w.boxDir(id), "rootfs.ext4")
	f, err := os.OpenFile(disk, os.O_WRONLY, 0)
	if err != nil {
		c.t.Fatal(err)
	}
	change := "changed by " + id
	_, err = f.WriteAt([]byte(change), durable.ChunkSize)
	if cerr := f.Close(); err != nil || cerr != nil {
		c.t.Fatal(err, cerr)
	}
	want := bytes.Clone(c.disks[src])
	copy(want[durable.ChunkSize:], change)
	c.disks[id] = want
	b, err := c.w.load(id)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := os.MkdirAll(c.w.genDir(id, 1), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := clone(disk, filepath.Join(c.w.genDir(id, 1), "rootfs.ext4")); err != nil {
		c.t.Fatal(err)
	}
	b.State, b.Generation = Asleep, 1
	if err := c.w.save(b); err != nil {
		c.t.Fatal(err)
	}
}

// restores restores id's backup as another machine would and compares the disk.
func (c *copies) restores(id string) {
	c.t.Helper()
	b, err := c.w.load(id)
	if err != nil {
		c.t.Fatal(err)
	}
	other := &Worker{Root: c.t.TempDir(), FCVersion: c.w.FCVersion, vendor: c.w.vendor}
	if err := os.MkdirAll(filepath.Join(other.Root, "boxes"), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if r, err := other.Restore(c.t.Context(), id, b.Store, b.Uploaded, c.st, c.key(id)); err != nil || r.Snapshot != b.Snapshot {
		c.t.Fatalf("restore %s: %+v, %v", id, r, err)
	}
	got, err := os.ReadFile(filepath.Join(other.boxDir(id), "rootfs.ext4"))
	if err != nil || !bytes.Equal(got, c.disks[id]) {
		c.t.Fatalf("%s restores with the wrong disk (%v)", id, err)
	}
}

// removeAndCollect removes a box, its manifest and the chunks nothing names.
func (c *copies) removeAndCollect(id string) {
	c.t.Helper()
	b, err := c.w.load(id)
	if err != nil {
		c.t.Fatal(err)
	}
	k := c.key(id)
	if err := c.w.Remove(id); err != nil {
		c.t.Fatal(err)
	}
	if err := c.bk.Delete(c.t.Context(), ManifestName(b.Store, b.Uploaded)); err != nil {
		c.t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	// Every other manifest left is under the same key.
	g, err := c.st.GCWith(c.t.Context(), func(context.Context, bucket.Object) (durable.Key, bool, error) {
		return k, strings.HasSuffix(b.Store.Environment, "env"), nil
	}, time.Millisecond, nil, false, nil)
	if err != nil || g.Deleted == 0 {
		c.t.Fatalf("gc = %+v, %v; want the removed box's chunks deleted", g, err)
	}
}

// A copy under another key names nothing it can't read with its own (HUTCH-323).
func TestCopyUnderItsOwnKeyRestores(t *testing.T) {
	c := newCopies(t, "")
	c.fork("a", "b", "")
	c.upload("b")
	c.restores("b")
	c.fork("b", "c", "")
	c.upload("c")
	c.restores("c")
}

// Copies in one environment write only what they changed, however old the rest
// is, and keep their backups when the source is removed and collected.
func TestCopyInOneEnvironment(t *testing.T) {
	c := newCopies(t, "env")
	c.st.Refresh = time.Nanosecond // every chunk is old enough to be written again
	c.fork("a", "b", "env")
	if n := c.upload("b"); n != 1 {
		t.Errorf("the copy wrote %d chunks, want the 1 it changed", n)
	}
	c.restores("b")
	c.fork("b", "c", "env")
	if n := c.upload("c"); n != 1 {
		t.Errorf("the copy of the copy wrote %d chunks, want 1", n)
	}
	c.restores("c")
}

// A snapshot is all its box's newest save held, is on disk at once, never starts, and
// is what a copy of it, or its backup, is made of once its box is gone.
func TestSnapshot(t *testing.T) {
	for _, memory := range []bool{true, false} {
		t.Run(fmt.Sprintf("memory %v", memory), func(t *testing.T) {
			c := newCopies(t, "env")
			gen, want := c.w.genDir("a", 1), Archived
			if memory {
				want = Asleep
				for _, f := range []string{"mem", "vmstate"} {
					if err := os.WriteFile(filepath.Join(gen, f), []byte(f+" of a"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			// As a save leaves it until it's on disk.
			if err := c.w.markUnsynced(gen); err != nil {
				t.Fatal(err)
			}
			b, err := c.w.Snapshot(t.Context(), "a", "s", []string{"10.0.0.5:5432"}, c.place("s", "env"), true, keys.EgressPolicy{Mode: keys.EgressDeny})
			if err != nil {
				t.Fatal(err)
			}
			if saved, err := c.w.load("s"); err != nil || saved.State != want || !saved.Snapshot || !saved.Creating || saved.Egress != keys.EgressDeny || len(saved.Allow) != 1 || b.Size < 3*durable.ChunkSize {
				t.Fatalf("snapshot = %+v, %v, of %d bytes", saved, err, b.Size)
			}
			if c.w.unsynced("s", 1) {
				t.Error("answered before it was on disk")
			}
			if mem, _ := os.ReadFile(filepath.Join(c.w.genDir("s", 1), "mem")); memory != (string(mem) == "mem of a") {
				t.Errorf("its memory is %q", mem)
			}
			if _, err := c.w.Wake(t.Context(), "s"); rpc.KindOf(err) != rpc.Conflict {
				t.Errorf("wake: %v", err)
			}
			c.disks["s"] = c.disks["a"]
			if n := c.upload("s"); memory != (n > 0) {
				t.Errorf("its upload wrote %d chunks: only its memory is new", n)
			}
			c.restores("s")
			if err := c.w.Remove("a"); err != nil {
				t.Fatal(err)
			}
			if b, err = c.w.Fork(t.Context(), "s", "n", Idle{}, nil, c.place("n", "env"), false, false); err != nil || b.Snapshot {
				t.Fatalf("box from it = %+v, %v", b, err)
			}
			if got, err := os.ReadFile(filepath.Join(c.w.boxDir("n"), "rootfs.ext4")); err != nil || !bytes.Equal(got, c.disks["a"]) {
				t.Errorf("the box from it has another disk (%v)", err)
			}
			if err := c.w.Remove("s"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(c.w.boxDir("s")); !os.IsNotExist(err) {
				t.Errorf("deleted, it left its folder: %v", err)
			}
		})
	}
}

func TestCopyUploadsAfterSourceIsCollected(t *testing.T) {
	c := newCopies(t, "env")
	c.fork("a", "b", "env")
	c.removeAndCollect("a")
	c.upload("b")
	c.restores("b")

	c.fork("b", "c", "env")
	c.removeAndCollect("b")
	c.upload("c")
	c.restores("c")
}

// The source going while a copy uploads leaves the copy's upload unrecorded, and
// the next one stores everything.
func TestCopyUploadWhenSourceGoesMeanwhile(t *testing.T) {
	c := newCopies(t, "env")
	c.fork("a", "b", "env")
	source := ManifestName(c.place("a", "env"), 1)
	c.bk.onPut = func(key string) {
		if strings.HasPrefix(key, "chunks/") {
			c.bk.Delete(context.Background(), source)
		}
	}
	if _, err := c.w.Upload(t.Context(), "b", c.st, c.key("b")); err == nil {
		t.Fatal("recorded an upload whose source went away under it")
	}
	b, err := c.w.load("b")
	if err != nil || b.Uploaded != 0 {
		t.Fatalf("b = %+v, %v; want nothing recorded as uploaded", b, err)
	}
	if _, err := c.bk.Head(t.Context(), ManifestName(b.Store, 1)); !errors.Is(err, bucket.ErrNotFound) {
		t.Fatalf("the manifest it gave up on: %v, want deleted", err)
	}
	c.bk.onPut = nil
	c.upload("b")
	c.restores("b")
}

// A renamed box's reference was kept by manifests at its old place.
func TestRenamedBoxUploadsAfterItsOldPlaceIsCollected(t *testing.T) {
	c := newCopies(t, "env")
	old := ManifestName(c.place("a", "env"), 1)
	if _, err := c.w.Rename("a", "v1", c.place("v1", "env"), false, nil); err != nil {
		t.Fatal(err)
	}
	c.disks["v1"] = c.disks["a"]
	k := c.key("v1")
	if err := c.bk.Delete(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := c.st.GCWith(t.Context(), func(context.Context, bucket.Object) (durable.Key, bool, error) { return k, true, nil }, time.Millisecond, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	c.upload("v1")
	c.restores("v1")
}

// A rename or a restore whose answer was lost is asked for again, and does nothing;
// one that would take another box's name is refused.
func TestRenameAndRestoreAskedForAgain(t *testing.T) {
	c := newCopies(t, "env")
	at := c.place("v1", "env")
	if _, err := c.w.Rename("a", "v1", at, false, func(b *Box) bool { return b.Generation == 7 }); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("renamed another build than the one meant: %v", err)
	}
	for range 2 {
		if b, err := c.w.Rename("a", "v1", at, false, nil); err != nil || b.ID != "v1" || b.Store.Prefix != at.Prefix {
			t.Fatalf("%+v, %v", b, err)
		}
	}
	if _, err := c.w.Rename("a", "v1", c.place("v1-other", "env"), false, nil); err == nil {
		t.Fatal("took another box for the renamed one")
	}
	c.upload("v1")
	other := &Worker{Root: t.TempDir(), FCVersion: c.w.FCVersion, vendor: c.w.vendor}
	if err := os.MkdirAll(filepath.Join(other.Root, "boxes"), 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := other.Restore(t.Context(), "v1", at, 1, c.st, c.key("v1")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.Restore(t.Context(), "v1", c.place("v1-other", "env"), 1, c.st, c.key("v1")); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("took another box for the restored one: %v", err)
	}
}

// A snapshot says whether its box's create had ended: the lead goes by that for one
// whose machine is lost.
func TestUploadSaysTheBoxIsBeingCreated(t *testing.T) {
	c := newCopies(t, "env_a")
	for _, creating := range []bool{true, false} {
		b, err := c.w.load("a")
		if err != nil {
			t.Fatal(err)
		}
		was := c.w.genDir("a", b.Generation)
		b.Generation++
		b.Creating = creating
		if err := errors.Join(os.Rename(was, c.w.genDir("a", b.Generation)), c.w.save(b)); err != nil {
			t.Fatal(err)
		}
		c.upload("a")
		m, err := c.st.GetManifest(t.Context(), c.key("a"), ManifestName(b.Store, b.Generation))
		if err != nil || m.Box.Creating != creating {
			t.Fatalf("creating %v: %+v, %v", creating, m, err)
		}
	}
}
