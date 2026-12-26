//go:build linux

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/rpc"
)

// makeDisk makes an ext4 disk with hutch-guest, a folder sub and a file work.
func makeDisk(t *testing.T, path, work string) { t.Helper(); makeDiskOf(t, path, work, "1024", "4M") }

func makeDiskOf(t *testing.T, path, work, block, size string) {
	t.Helper()
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "debugfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs e2fsprogs: %v", err)
		}
	}
	tree := t.TempDir()
	for name, data := range map[string]string{"work": work, "sub/other": "x", guestPath: "guest"} {
		name = filepath.Join(tree, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", "-b", block, "-d", tree, path, size).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
}

// deadBox is one whose VM is gone: snapshot gen, if any, holds "old", and its
// disk "new".
func deadBox(t *testing.T, gen int) (w *Worker, live string) {
	t.Helper()
	w = &Worker{Root: t.TempDir(), fake: &cutRuntime{}}
	return w, fillDeadBox(t, w, gen)
}

func fillDeadBox(t *testing.T, w *Worker, gen int) (live string) {
	t.Helper()
	live = filepath.Join(w.boxDir("b"), "rootfs.ext4")
	makeDisk(t, live, "new")
	if err := clone(live, filepath.Join(t.TempDir(), "probe")); err != nil {
		t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
	}
	if gen > 0 {
		makeDisk(t, filepath.Join(w.genDir("b", gen), "rootfs.ext4"), "old")
		if err := os.WriteFile(filepath.Join(w.genDir("b", gen), "mem"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.save(&Box{ID: "b", State: Running, PID: 1, BaseMem: "base.mem", Generation: gen}); err != nil {
		t.Fatal(err)
	}
	return live
}

// expect is that the box is as said, and its newest snapshot holds work.
func expect(t *testing.T, w *Worker, state State, gen int, work string) {
	t.Helper()
	b, err := w.load("b")
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	if gen > 0 {
		got, _ = exec.Command("debugfs", "-R", "cat work", filepath.Join(w.genDir("b", b.Generation), "rootfs.ext4")).Output()
	}
	if b.State != state || b.Generation != gen || string(got) != work {
		t.Fatalf("%s at snapshot %d with %q, want %s at %d with %q", b.State, b.Generation, got, state, gen, work)
	}
}

func ruin(t *testing.T, disk string) {
	t.Helper()
	if err := os.WriteFile(disk, make([]byte, 4<<20), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeFsck puts a script in e2fsck's place until the test ends.
func fakeFsck(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "e2fsck"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

// A box whose VM died keeps its files as they were, saved or not, and goes back to
// its snapshot only when its disk is past repair (HUTCH-415).
func TestDeadBoxKeepsItsDisk(t *testing.T) {
	for _, c := range []struct {
		name           string
		saved          int
		harm           func(t *testing.T, disk string)
		state          State
		gen            int
		work           string
		kept, repaired bool
	}{
		{name: "saved before", saved: 1, state: Archived, gen: 2, work: "new", kept: true},
		{name: "never saved", state: Archived, gen: 1, work: "new", kept: true},
		{name: "ruined", saved: 1, harm: ruin, state: Asleep, gen: 1, work: "old"},
		{name: "ruined, never saved", harm: ruin, state: Failed},
		{name: "a folder lost", saved: 1, state: Archived, gen: 2, work: "new", kept: true, repaired: true, harm: func(t *testing.T, disk string) {
			overwrite(t, disk, "sub")
		}},
		// -p can't open it, and -y makes an empty one of it.
		{name: "its start lost", saved: 1, state: Asleep, gen: 1, work: "old", harm: func(t *testing.T, disk string) {
			makeDiskOf(t, disk, "new", "4096", "512M")
			f, err := os.OpenFile(disk, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteAt(make([]byte, 1<<20), 0); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "its system lost", saved: 1, state: Asleep, gen: 1, work: "old", harm: func(t *testing.T, disk string) {
			overwrite(t, disk, "usr")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, live := deadBox(t, c.saved)
			if c.harm != nil {
				c.harm(t, live)
			}
			_, d, err := w.RecordDeath("b")
			if err != nil || d.Kept != c.kept || d.Repaired != c.repaired {
				t.Fatalf("%+v, %v", d, err)
			}
			expect(t, w, c.state, c.gen, c.work)
			if crashes := w.Crashes(); len(crashes) != 1 || crashes[0].State != c.state || crashes[0].Kept != c.kept {
				t.Fatalf("reported %+v", crashes)
			}
			// Nothing older is dropped before the new one is on disk.
			if have := generations(w.snapshots("b")); c.kept && c.saved > 0 && (len(have) != 2 || !w.unsynced("b", c.gen)) {
				t.Fatalf("snapshots %v, unsynced %v", have, w.unsynced("b", c.gen))
			}
		})
	}
}

// overwrite puts noise where folder's entries are.
func overwrite(t *testing.T, disk, folder string) {
	t.Helper()
	out, err := exec.Command("debugfs", "-R", "blocks "+folder, disk).Output()
	var block int64
	if _, serr := fmt.Sscan(string(out), &block); err != nil || serr != nil {
		t.Fatal(err, serr)
	}
	f, err := os.OpenFile(disk, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(strings.Repeat("\xa5", 1024)), block*1024); err != nil {
		t.Fatal(err)
	}
}

// A check that fails says nothing of the disk: the box waits as it is, and has its
// files once the trouble has passed.
func TestCheckThatFails(t *testing.T) {
	for name, script := range map[string]string{
		"out of memory": "echo 'Memory allocation failed'; exit 8\n",
		"killed":        "kill -KILL $$\n",
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := deadBox(t, 1)
			path := os.Getenv("PATH")
			fakeFsck(t, script)
			for range 3 {
				if _, d, err := w.RecordDeath("b"); err == nil || d.Kept {
					t.Fatalf("%+v, %v", d, err)
				}
				expect(t, w, Running, 1, "old")
			}
			t.Setenv("PATH", path)
			if _, d, err := w.RecordDeath("b"); err != nil || !d.Kept {
				t.Fatalf("%+v, %v", d, err)
			}
			expect(t, w, Archived, 2, "new")
		})
	}
	t.Run("for good", func(t *testing.T) {
		w, _ := deadBox(t, 1)
		fakeFsck(t, "exit 8\n")
		// The tries of a box deleted since aren't this one's.
		w.repairs.Store("b", repairTries-1)
		if err := w.Remove("b"); err != nil {
			t.Fatal(err)
		}
		fillDeadBox(t, w, 1)
		for try := 1; ; try++ {
			if _, _, err := w.RecordDeath("b"); err == nil && try == repairTries {
				break
			} else if err == nil || try == repairTries {
				t.Fatalf("try %d: %v", try, err)
			}
		}
		expect(t, w, Asleep, 1, "old")
	})
}

// Going back to the snapshot is recorded before the disk is replaced, so that a
// second try can't take the old files for the box's own.
func TestRollBackThatFails(t *testing.T) {
	w, live := deadBox(t, 1)
	ruin(t, live)
	block := filepath.Join(w.boxDir("b"), "box.json.tmp")
	if err := os.Mkdir(block, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.RecordDeath("b"); err == nil {
		t.Fatal("the record was written")
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if _, d, err := w.RecordDeath("b"); err != nil || d.Kept {
		t.Fatalf("%+v, %v", d, err)
	}
	expect(t, w, Asleep, 1, "old")
}

// A box can be deleted while its disk is checked, however long that takes.
func TestDeleteEndsACheck(t *testing.T) {
	w, _ := deadBox(t, 1)
	begun := filepath.Join(w.Root, "begun")
	fakeFsck(t, "touch "+begun+"; exec sleep 60\n")
	recorded := make(chan error, 1)
	go func() { _, _, err := w.RecordDeath("b"); recorded <- err }()
	for _, err := os.Stat(begun); err != nil; _, err = os.Stat(begun) {
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	if err := w.Remove("b"); err != nil || time.Since(start) > 10*time.Second {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	if err := <-recorded; err == nil {
		t.Fatal("the death was recorded")
	}
}

// The lead sets a returning machine's copy aside, asleep and under another name,
// also of a box that died with the machine.
func TestDeadBoxCanBeSetAside(t *testing.T) {
	w, _ := deadBox(t, 1)
	if _, err := w.Sleep(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	expect(t, w, Archived, 2, "new")
	if crashes := w.Crashes(); len(crashes) != 1 || !crashes[0].Slept {
		t.Fatalf("reported %+v", crashes)
	}
	// Nothing could be made from it as a template version.
	if _, err := w.Rename("b", "env-v1", nil, false, nil); rpc.KindOf(err) != rpc.Conflict {
		t.Fatal(err)
	}
	if b, err := w.Rename("b", "b-returned", nil, true, nil); err != nil || b.State != Archived {
		t.Fatal(b, err)
	}
}

// savedRuntime saves a box whole, and leaves no room for its record.
type savedRuntime struct {
	cutRuntime
	w *Worker
}

func (r *savedRuntime) paused(context.Context, *Box) bool { return false }
func (r *savedRuntime) stop(*Box)                         { r.alive = false }
func (r *savedRuntime) snapshot(_ context.Context, b *Box, _ bool) error {
	b.Generation++
	return os.Mkdir(filepath.Join(r.w.boxDir(b.ID), "box.json.tmp"), 0o755)
}

// A sleep that can't be recorded leaves the box running, with its programs.
func TestSleepThatIsNotRecorded(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	r := &savedRuntime{cutRuntime{alive: true}, w}
	w.fake = r
	if err := os.MkdirAll(w.boxDir("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.save(&Box{ID: "b", State: Running, PID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Sleep(t.Context(), "b"); err == nil {
		t.Fatal("the record was written")
	}
	if b, err := w.load("b"); err != nil || !w.Alive(b) || r.resumed != 1 {
		t.Fatalf("%+v, %v, resumed %d times", b, err, r.resumed)
	}
}
