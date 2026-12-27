//go:build linux

package worker

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/disk"
)

// A save answers before its snapshot is on disk, which can take minutes. Until it
// is, the snapshot holds a file, unsyncedMark, and the one before it is kept: that's
// what a box goes back to when its machine loses power (dropUnsynced).

// unsyncedMark names the mount of the disk that its snapshot was written through.
const unsyncedMark = "unsynced"

// mount tells this mount of the machine's disk from any other, before a restart too.
func (w *Worker) mount() (string, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, w.Root, 0, unix.STATX_MNT_ID|unix.STATX_MNT_ID_UNIQUE, &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s %d", strings.TrimSpace(string(boot)), st.Mnt_id), nil
}

func (w *Worker) markUnsynced(gen string) error {
	mount, err := w.mount()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(gen, unsyncedMark), []byte(mount), 0o600)
}

// settleAfter keeps a snapshot's write out of the way of what often comes right
// after a save: a wake, or a fork.
const settleAfter = 5 * time.Second

// settle puts b's recorded snapshot on disk in the background, then drops those
// before it.
func (w *Worker) settle(b *Box) {
	// Held open: the box may be renamed, or removed and its name used again.
	box, err := os.Open(w.boxDir(b.ID))
	if err != nil {
		log.Printf("%s: save %d isn't on disk yet: %v", b.ID, b.Generation, err)
		return
	}
	id, gen := b.ID, b.Generation
	time.AfterFunc(settleAfter, func() {
		defer box.Close()
		if err := settleIn(fmt.Sprintf("/proc/self/fd/%d/snapshots", box.Fd()), gen); err != nil {
			log.Printf("%s: save %d isn't on disk yet: %v", id, gen, err)
		}
	})
}

// Settle puts every box's snapshot on disk now.
func (w *Worker) Settle() {
	boxes, err := w.List()
	if err != nil {
		log.Printf("put saves on disk: %v", err)
	}
	for _, b := range boxes {
		if w.unsynced(b.ID, b.Generation) {
			if err := settleIn(w.snapshots(b.ID), b.Generation); err != nil {
				log.Printf("%s: save %d isn't on disk yet: %v", b.ID, b.Generation, err)
			}
		}
	}
}

func settleIn(snapshots string, gen int) error {
	dir := filepath.Join(snapshots, strconv.Itoa(gen))
	if err := disk.Sync(dir); errors.Is(err, os.ErrNotExist) {
		return nil // a later snapshot has replaced it
	} else if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, unsyncedMark)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := disk.SyncOne(dir); err != nil {
		return err
	}
	for _, n := range generations(snapshots) {
		if n < gen {
			if err := os.RemoveAll(filepath.Join(snapshots, strconv.Itoa(n))); err != nil {
				return err
			}
		}
	}
	return nil
}

// generations is the snapshots in a box's folder of them, oldest first.
func generations(snapshots string) []int {
	entries, _ := os.ReadDir(snapshots)
	var out []int
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func (w *Worker) snapshots(id string) string { return filepath.Join(w.boxDir(id), "snapshots") }

func (w *Worker) unsynced(id string, gen int) bool {
	_, err := os.Stat(filepath.Join(w.genDir(id, gen), unsyncedMark))
	return err == nil
}

// dropUnsynced clears the snapshots of b that weren't on disk when the machine
// lost power. The newest loses only its memory: a reflink is made only of what is
// on disk already, and newer files are worth more than an older snapshot's programs.
func (w *Worker) dropUnsynced(b *Box) error {
	mount, err := w.mount()
	if err != nil {
		return err
	}
	var lost []int
	for _, n := range generations(w.snapshots(b.ID)) {
		mark, err := os.ReadFile(filepath.Join(w.genDir(b.ID, n), unsyncedMark))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err != nil || string(mark) == mount {
			lost = nil
		} else {
			lost = append(lost, n)
		}
	}
	for i, n := range lost {
		if i < len(lost)-1 {
			if err := os.RemoveAll(w.genDir(b.ID, n)); err != nil {
				return err
			}
			continue
		}
		// The mark last, so that a cut here does this again.
		for _, f := range append(slices.DeleteFunc(slices.Clone(snapshotFiles), func(f string) bool { return f == "rootfs.ext4" }), unsyncedMark) {
			if err := os.Remove(filepath.Join(w.genDir(b.ID, n), f)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return w.fallBack(b)
}

// fallBack has b's record name its newest snapshot when the one it names is gone,
// or lost its memory.
func (w *Worker) fallBack(b *Box) error {
	was := w.genDir(b.ID, b.Generation)
	_, err := os.Stat(filepath.Join(was, "rootfs.ext4"))
	if b.Generation == 0 || b.State == Failed || err == nil && (b.State != Asleep || hasMemory(was)) {
		return nil
	}
	gen, saved := w.newest(b.ID), b.Checkpointed
	renumbered := gen > 0 && b.Uploaded > gen
	// The bucket may have the lost one: the next is numbered after it, so that it's
	// uploaded, and compared with what the bucket has.
	if renumbered {
		if err := os.Rename(w.genDir(b.ID, gen), w.genDir(b.ID, b.Uploaded+1)); err != nil {
			return err
		}
		gen = b.Uploaded + 1
	}
	b.Generation, b.Checkpointed = gen, w.savedAt(b.ID, gen)
	if b.State == Running {
		if err := w.save(b); err != nil || !renumbered {
			return err
		}
	} else if err := w.rollBackStopped(b); err != nil {
		return err
	}
	how := fmt.Sprintf("the machine lost power before its save of %s was on disk", saved.UTC().Format(time.RFC3339))
	log.Printf("%s: %s; %s at save %d", b.ID, how, b.State, gen)
	w.reportMu.Lock()
	defer w.reportMu.Unlock()
	w.crashes = append(w.crashes, api.Crash{Box: b.ID, State: b.State, Since: b.Checkpointed, How: how, Slept: true})
	return nil
}

// savedAt is when snapshot gen of box id was taken.
func (w *Worker) savedAt(id string, gen int) time.Time {
	fi, err := os.Stat(filepath.Join(w.genDir(id, gen), "rootfs.ext4"))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime().UTC()
}

// Crashes is the boxes whose VM died, and the sleeping ones a power cut took the
// last snapshot of, until CrashesTold says that a report took the first n.
func (w *Worker) Crashes() []api.Crash {
	w.reportMu.Lock()
	defer w.reportMu.Unlock()
	return slices.Clone(w.crashes)
}

func (w *Worker) CrashesTold(n int) {
	w.reportMu.Lock()
	defer w.reportMu.Unlock()
	w.crashes = w.crashes[n:]
}
