//go:build linux

package worker

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/keys"
)

// cutRuntime is the runtime of a box whose hutchd was killed: alive says whether
// its VM outlived it.
type cutRuntime struct {
	boxRuntime
	alive   bool
	resumed int
}

func (r *cutRuntime) owns(*Box) bool               { return r.alive }
func (r *cutRuntime) resume(context.Context, *Box) { r.resumed++ }
func (r *cutRuntime) stop(*Box)                    {}
func (r *cutRuntime) kill(*Box)                    {}

// closedKeys records the networks whose proxy was closed: those torn down.
type closedKeys struct{ closed []string }

func (*closedKeys) Open(string, string, []string, ...keys.EgressPolicy) error { return nil }
func (k *closedKeys) Close(ns string)                                         { k.closed = append(k.closed, filepath.Base(ns)) }

// Slots no real box has, should these tests ever run as root beside some.
const boxSlot, straySlot = 32001, 32002

// tree is every file and folder under dir, lock files aside, with each
// record's state.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || path == dir || strings.HasSuffix(path, ".lock") {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if e.IsDir() {
			rel += "/"
		} else if e.Name() == "box.json" {
			if b, err := readRecord(path); err == nil {
				data, _ := json.Marshal([]any{b.ID, b.State, b.Generation})
				rel += string(data)
			}
		} else if e.Name() == "rootfs.ext4" {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel += "=" + string(data)
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// Each step with a box, cut at each point: what is on disk then, and what the
// next start leaves of it (HUTCH-375). A committed snapshot is used, a staged
// one never, and no folder, lock or stray network stays.
func TestRecoverCutSteps(t *testing.T) {
	running := func(gen int) *Box { return &Box{ID: "b", State: Running, PID: 1, Slot: boxSlot, Generation: gen} }
	asleep := func(gen int) *Box { return &Box{ID: "b", State: Asleep, Generation: gen} }
	gen := func(n, disk string) map[string]string {
		return map[string]string{"b/snapshots/" + n + "/rootfs.ext4": disk, "b/snapshots/" + n + "/mem": "m"}
	}
	mark := func(n, mount string) map[string]string {
		return map[string]string{"b/snapshots/" + n + "/" + unsyncedMark: mount}
	}
	const ran = "b/rootfs.ext4=live\nb/snapshots/\n"
	for _, c := range []struct {
		name    string
		record  *Box   // boxes/<its id>/box.json, unless at names another folder
		at      string // the folder the record is in
		note    *Box   // the record a cut rename left beside it
		files   []map[string]string
		alive   bool
		want    string
		resumed int
	}{
		{name: "save: memory half written, VM paused", record: running(1), alive: true, resumed: 1,
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/snapshots/.2.tmp/mem": "half"}, gen("1", "one")},
			want:  `b/` + "\n" + `b/box.json["b","running",1]` + "\n" + ran + "b/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "sleep: memory half written, VM gone", record: running(1),
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/snapshots/.2.tmp/mem": "half"}, gen("1", "one")},
			// Left for the monitor, which rolls it back and says its VM died.
			want: `b/` + "\n" + `b/box.json["b","running",1]` + "\n" + ran + "b/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "checkpoint: committed, not recorded", record: running(1), alive: true, resumed: 1,
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), gen("2", "two")},
			want:  `b/` + "\n" + `b/box.json["b","running",2]` + "\n" + ran + "b/snapshots/2/\nb/snapshots/2/mem\nb/snapshots/2/rootfs.ext4=two"},
		{name: "sleep: VM stopped, not recorded", record: running(1),
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/base.mem": "m"}, gen("1", "one"), gen("2", "two")},
			want:  `b/` + "\n" + `b/box.json["b","asleep",2]` + "\nb/rootfs.ext4=two\nb/saved\nb/snapshots/\nb/snapshots/2/\nb/snapshots/2/mem\nb/snapshots/2/rootfs.ext4=two\nb/stopped"},
		{name: "first sleep: VM stopped, not recorded", record: running(0),
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one")},
			want:  `b/` + "\n" + `b/box.json["b","asleep",1]` + "\nb/rootfs.ext4=one\nb/saved\nb/snapshots/\nb/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one\nb/stopped"},
		{name: "sleep: recorded, old snapshot and fork base left", record: asleep(2),
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/base.mem": "m", "b/base.vmstate": "v", "b/base/pages.img": "p"}, gen("1", "one"), gen("2", "two")},
			want:  `b/` + "\n" + `b/box.json["b","asleep",2]` + "\n" + ran + "b/snapshots/2/\nb/snapshots/2/mem\nb/snapshots/2/rootfs.ext4=two"},
		{name: "archive or resize: staged", record: asleep(1),
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/snapshots/.2.tmp/rootfs.ext4": "half"}, gen("1", "one")},
			want:  `b/` + "\n" + `b/box.json["b","asleep",1]` + "\n" + ran + "b/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "archive or resize: committed, not recorded", record: asleep(1),
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/snapshots/2/rootfs.ext4": "two"}, gen("1", "one")},
			want:  `b/` + "\n" + `b/box.json["b","asleep",1]` + "\n" + ran + "b/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "archive or resize: recorded, old snapshot left", record: &Box{ID: "b", State: Archived, Generation: 2},
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/snapshots/2/rootfs.ext4": "two"}, gen("1", "one")},
			want:  `b/` + "\n" + `b/box.json["b","archived",2]` + "\n" + ran + "b/snapshots/2/\nb/snapshots/2/rootfs.ext4=two"},
		{name: "upload and wake: copies left", record: asleep(0),
			files: []map[string]string{{"b/rootfs.ext4": "live", "b/upload/mem": "m", "b/rootfs.ext4.reset": "r", "b/box.json.tmp": "{"}},
			want:  `b/` + "\n" + `b/box.json["b","asleep",0]` + "\nb/rootfs.ext4=live"},
		{name: "boot or fork: folder only", files: []map[string]string{{"b/rootfs.ext4": "half"}}},
		{name: "boot or fork: record staged", files: []map[string]string{{"b/rootfs.ext4": "disk", "b/box.json.tmp": "{}", "b/base.mem": "m"}}},
		{name: "restore: staged", files: []map[string]string{{".restore-b/box.json": `{"id":"b"}`, ".restore-b/rootfs.ext4": "half"}}},
		{name: "delete: renamed away", record: running(1), at: ".trash-7-b", files: []map[string]string{{".trash-7-b/rootfs.ext4": "live"}}},
		{name: "delete: half removed", files: []map[string]string{{".trash-7-b/snapshots/1/mem": "m"}}},
		{name: "rename: record staged", record: asleep(1), note: &Box{ID: "v", State: Asleep, Generation: 1}, files: []map[string]string{gen("1", "one")},
			want: "b/\n" + `b/box.json["b","asleep",1]` + "\nb/snapshots/\nb/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "rename: folder renamed", record: asleep(1), at: "v", note: &Box{ID: "v", State: Asleep, Generation: 1},
			files: []map[string]string{{"v/snapshots/1/rootfs.ext4": "one", "v/snapshots/1/mem": "m"}},
			want:  "v/\n" + `v/box.json["v","asleep",1]` + "\nv/snapshots/\nv/snapshots/1/\nv/snapshots/1/mem\nv/snapshots/1/rootfs.ext4=one"},
		{name: "a box whose record can't be read keeps its files", files: []map[string]string{{"b/box.json": "", "b/rootfs.ext4": "work"}, gen("2", "two")},
			want: "b/\n" + `b/box.json["b","failed",0]` + "\nb/rootfs.ext4=work\nb/snapshots/\nb/snapshots/2/\nb/snapshots/2/mem\nb/snapshots/2/rootfs.ext4=two"},
		{name: "power cut: sleeping, last snapshot not on disk", record: asleep(2),
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), gen("2", "two"), mark("2", "another")},
			want:  "b/\n" + `b/box.json["b","asleep",1]` + "\nb/rootfs.ext4=one\nb/snapshots/\nb/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "power cut: the last two not on disk, the mark empty", record: asleep(3),
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), gen("2", "two"), mark("2", ""), gen("3", "three"), mark("3", "")},
			want:  "b/\n" + `b/box.json["b","asleep",1]` + "\nb/rootfs.ext4=one\nb/snapshots/\nb/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "power cut: the lost snapshot was uploaded", record: &Box{ID: "b", State: Asleep, Generation: 2, Uploaded: 2},
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), gen("2", "two"), mark("2", "another")},
			want:  "b/\n" + `b/box.json["b","asleep",3]` + "\nb/rootfs.ext4=one\nb/snapshots/\nb/snapshots/3/\nb/snapshots/3/mem\nb/snapshots/3/rootfs.ext4=one"},
		{name: "power cut: no snapshot on disk but the disk's", record: asleep(1),
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), mark("1", "another")},
			want:  "b/\n" + `b/box.json["b","archived",1]` + "\nb/rootfs.ext4=one\nb/snapshots/\nb/snapshots/1/\nb/snapshots/1/rootfs.ext4=one"},
		// Left for the monitor, as above.
		{name: "power cut: running, last snapshot not on disk", record: running(2),
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), gen("2", "two"), mark("2", "another")},
			want:  "b/\n" + `b/box.json["b","running",1]` + "\n" + ran + "b/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "power cut: committed, not recorded, not on disk", record: running(1),
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), gen("2", "two"), mark("2", "another")},
			want:  "b/\n" + `b/box.json["b","running",1]` + "\n" + ran + "b/snapshots/1/\nb/snapshots/1/mem\nb/snapshots/1/rootfs.ext4=one"},
		{name: "hutchd stopped while a snapshot was on its way to disk", record: asleep(2),
			files: []map[string]string{{"b/rootfs.ext4": "live"}, gen("1", "one"), gen("2", "two"), mark("2", "this")},
			want:  "b/\n" + `b/box.json["b","asleep",2]` + "\n" + ran + "b/snapshots/2/\nb/snapshots/2/mem\nb/snapshots/2/rootfs.ext4=two"},
		{name: "a failed box keeps every snapshot", record: &Box{ID: "b", State: Failed, Generation: 1},
			files: []map[string]string{gen("2", "two")},
			want:  "b/\n" + `b/box.json["b","failed",1]` + "\nb/snapshots/\nb/snapshots/2/\nb/snapshots/2/mem\nb/snapshots/2/rootfs.ext4=two"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt := &cutRuntime{alive: c.alive}
			w := &Worker{Root: t.TempDir(), fake: rt, Keys: &closedKeys{}}
			boxes := filepath.Join(w.Root, "boxes")
			put := func(name, data string) {
				path := filepath.Join(boxes, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mount, err := w.mount()
			if err != nil {
				t.Fatal(err)
			}
			for _, files := range c.files {
				for name, data := range files {
					if data == "this" {
						data = mount
					}
					put(name, data)
				}
			}
			at := c.at
			if at == "" && c.record != nil {
				at = c.record.ID
			}
			for name, b := range map[string]*Box{"box.json": c.record, renamedRecord: c.note} {
				if b != nil {
					data, err := json.Marshal(b)
					if err != nil {
						t.Fatal(err)
					}
					put(filepath.Join(at, name), string(data))
				}
			}
			put("probe", "x")
			if err := clone(filepath.Join(boxes, "probe"), filepath.Join(w.Root, "probe")); err != nil {
				t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
			}
			if err := os.Remove(filepath.Join(boxes, "probe")); err != nil {
				t.Fatal(err)
			}
			w.Recover(t.Context())
			// Again, as after being killed while recovering.
			w.Recover(t.Context())
			w.WaitSettled()
			if got := tree(t, boxes); got != c.want {
				t.Fatalf("left:\n%s\n\nwant:\n%s", got, c.want)
			}
			if rt.resumed != 2*c.resumed {
				t.Fatalf("resumed %d times over two starts, want %d", rt.resumed, 2*c.resumed)
			}
		})
	}
}

// stuckRuntime is of VMs one of which doesn't answer.
type stuckRuntime struct {
	cutRuntime
	stuck string
}

func (r *stuckRuntime) resume(ctx context.Context, b *Box) {
	if b.ID == r.stuck {
		<-ctx.Done()
	}
}

// A VM that doesn't answer holds up neither the start, nor the other boxes, nor
// its own removal; until then its box stays locked.
func TestRecoverStuckVM(t *testing.T) {
	wait := recoverWait
	recoverWait = 100 * time.Millisecond
	t.Cleanup(func() { recoverWait = wait })
	w := &Worker{Root: t.TempDir(), fake: &stuckRuntime{cutRuntime{alive: true}, "a-stuck"}}
	for _, id := range []string{"a-stuck", "b"} {
		if err := os.MkdirAll(filepath.Join(w.boxDir(id), "upload"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := w.save(&Box{ID: id, State: Running, PID: 1}); err != nil {
			t.Fatal(err)
		}
	}
	w.Recover(t.Context())
	if _, err := os.Stat(filepath.Join(w.boxDir("b"), "upload")); err == nil {
		t.Fatal("the other box wasn't recovered")
	}
	if _, err := w.lockBox("a-stuck", unix.LOCK_EX|unix.LOCK_NB); err == nil {
		t.Fatal("the stuck box isn't locked")
	}
	removed := make(chan error, 1)
	go func() { removed <- w.Remove("a-stuck") }()
	select {
	case err := <-removed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("removing the stuck box waits for its VM")
	}
}

// A mount or umount that outlives its hutchd is waited for before the box's disk
// is mounted again.
func TestMountWaitsForACutOne(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(w.boxDir("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, name := range []string{"mount", "umount"} {
		script := "#!/bin/sh\nreadlink /proc/$$/fd/3 >" + bin + "/" + name + ".held\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cut, err := lockMount(w.boxDir("b"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- w.mountDisk("b") }()
	select {
	case err := <-done:
		t.Fatalf("mounted under a mount still going: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	cut.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	lock, err := lockMount(w.boxDir("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := runLocked(lock, "umount", "x"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mount", "umount"} {
		if held, _ := os.ReadFile(filepath.Join(bin, name+".held")); strings.TrimSpace(string(held)) != w.boxDir("b") {
			t.Fatalf("%s holds %q, not the box's folder", name, held)
		}
	}
}

// Only a network no box's record holds is torn down, and none while a box that
// has no record yet may be setting one up.
func TestRecoverNetworks(t *testing.T) {
	k := &closedKeys{}
	w := &Worker{Root: t.TempDir(), fake: &cutRuntime{alive: true}, Keys: k, netns: t.TempDir()}
	for _, name := range []string{"hutch32001", "hutch32002", "hutch32002b", "other"} {
		if err := os.WriteFile(filepath.Join(w.netns, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"b", "starting"} {
		if err := os.MkdirAll(w.boxDir(id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.save(&Box{ID: "b", State: Running, Slot: boxSlot}); err != nil {
		t.Fatal(err)
	}
	unlock, err := w.lockBox("starting", unix.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	w.Recover(t.Context())
	if len(k.closed) != 0 {
		t.Fatalf("torn down while a box was starting: %v", k.closed)
	}
	unlock()
	// A box being deleted has its network until it's torn down: neither cleared
	// under it nor given to another.
	going := filepath.Join(w.Root, "boxes", trashPrefix+"1-gone")
	if err := os.MkdirAll(going, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeRecord(filepath.Join(going, "box.json"), &Box{ID: "gone", State: Running, Slot: straySlot}); err != nil {
		t.Fatal(err)
	}
	w.sweepSlots("starting")
	if held, err := w.heldSlots(); err != nil || len(k.closed) != 0 || !held[straySlot] || !held[boxSlot] {
		t.Fatalf("while a box is being deleted: torn down %v, held %v, %v", k.closed, held, err)
	}
	// Nor while a record can't be read: the box may hold it.
	unread := filepath.Join(w.boxDir("starting"), "box.json")
	if err := os.WriteFile(unread, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.sweepSlots("")
	if len(k.closed) != 0 {
		t.Fatalf("torn down with an unreadable record: %v", k.closed)
	}
	w.Recover(t.Context())
	if want := []string{slot(straySlot).netns()}; !slices.Equal(k.closed, want) {
		t.Fatalf("torn down %v, want %v", k.closed, want)
	}
}

// A box's process is told from another that was given its number.
func TestProcessIdentity(t *testing.T) {
	start := func(args ...string) int {
		cmd := exec.Command("sh", append([]string{"-c", "sleep 30; :", "sh"}, args...)...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		// Until it runs its own program, a new process shows its parent's arguments.
		for !slices.Contains(cmdline(cmd.Process.Pid), args[len(args)-1]) {
			time.Sleep(time.Millisecond)
		}
		return cmd.Process.Pid
	}
	own, other := start("--id", "b"), start("--id", "bb")
	w := &Worker{Root: t.TempDir()}
	for _, c := range []struct {
		pid     int
		gvisor  string
		alive   bool
		comment string
	}{
		{pid: own, alive: true, comment: "its VM"},
		{pid: other, comment: "another box's VM"},
		{pid: os.Getpid(), comment: "an unrelated process"},
		{pid: start("boot", sandboxID("b")), gvisor: "v", alive: true, comment: "its sandbox"},
		{pid: other, gvisor: "v", comment: "not its sandbox"},
	} {
		if got := w.Alive(&Box{ID: "b", State: Running, PID: c.pid, GVisor: c.gvisor}); got != c.alive {
			t.Errorf("%s: alive = %v", c.comment, got)
		}
	}
	// Ending a box whose number was reused spares the process that has it.
	w.killFirecracker(&Box{ID: "b", PID: other})
	if !processAlive(other) || len(cmdline(other)) < 2 {
		t.Fatal("killed a process that isn't the box's")
	}
}

// A delete frees the name at once, whatever it can't clear yet.
func TestRemoveRenamesAway(t *testing.T) {
	w := &Worker{Root: t.TempDir(), fake: &cutRuntime{}}
	if err := os.MkdirAll(w.genDir("b", 1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.save(&Box{ID: "b", State: Asleep, Generation: 1}); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, filepath.Join(w.Root, "boxes")); got != "" {
		t.Fatalf("left %s", got)
	}
}
