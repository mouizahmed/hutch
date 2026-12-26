//go:build linux

package worker

// Each step with a box writes to a name nobody reads, and becomes real with one
// rename or one saved record:
//
//	boot, fork  the box's first record; a folder without one is no box
//	save        snapshots/.<gen>.tmp, renamed to snapshots/<gen>
//	rename      the new record beside the old one, then the folder's rename
//	restore     boxes/.restore-<id>, renamed to boxes/<id>
//	delete      boxes/<id> renamed to boxes/.trash-<n>-<id>
//
// What a hutchd killed partway leaves, or a machine that lost power, Recover
// finishes or clears. Records are on disk before their rename; a save's snapshot
// gets there later (settle.go).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/rpc"
)

const (
	restorePrefix = ".restore-"
	trashPrefix   = ".trash-"
	// renamedRecord is a box's record under its new id, until its folder has it.
	renamedRecord = "box.json.renamed"
)

// recoverWait is how long hutchd's start waits for its boxes to be recovered, and
// recoverResume how long a paused one has to run again: a VM still writing its
// memory out does so only after that.
var recoverWait, recoverResume = 10 * time.Second, 10 * time.Minute

// Recover settles what a stopped hutchd left, before anything else is asked of
// the boxes: it resumes those paused mid-snapshot, finishes what was committed
// and clears what wasn't. What it can't tell about, it keeps and logs. A box that
// takes longer than recoverWait is left to finish by itself, still locked, so
// that one stuck VM doesn't hold up the machine.
func (w *Worker) Recover(ctx context.Context) {
	entries, err := os.ReadDir(filepath.Join(w.Root, "boxes"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("recover: %v", err)
		}
		return
	}
	folders := map[string][]string{} // by box
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() {
			continue
		}
		id, restore := strings.CutPrefix(name, restorePrefix)
		rest, trash := strings.CutPrefix(name, trashPrefix)
		switch {
		case trash:
			_, id, _ = strings.Cut(rest, "-")
		case !restore:
			id = name
		}
		folders[id] = append(folders[id], name)
	}
	for _, e := range entries {
		name := e.Name()
		id, dotted := strings.CutPrefix(name, ".")
		id, lock := strings.CutSuffix(id, ".lock")
		if !dotted || !lock || !e.Type().IsRegular() || id == "slots" || id == "" || len(folders[id]) != 0 {
			continue
		}
		if unlock, err := w.lockBox(id, unix.LOCK_EX|unix.LOCK_NB); err == nil {
			w.removeBoxLockIfAbsent(id)
			unlock()
		}
	}
	var boxes sync.WaitGroup
	for id, names := range folders {
		// Held only by a `hutchd box` command running now, which has it in hand.
		unlock, err := w.lockBox(id, unix.LOCK_EX|unix.LOCK_NB)
		if err != nil {
			log.Printf("recover %s: left as it is: %v", id, err)
			continue
		}
		ctx, done, err := w.begin(ctx, id)
		if err != nil {
			unlock()
			log.Printf("recover %s: left as it is: %v", id, err)
			continue
		}
		boxes.Go(func() {
			defer unlock()
			defer done()
			for _, name := range names {
				if err := w.recoverFolder(ctx, id, name); err != nil {
					log.Printf("recover %s: %v", name, err)
				}
			}
			w.removeBoxLockIfAbsent(id)
		})
	}
	done := make(chan struct{})
	go func() {
		boxes.Wait()
		w.sweepSlots("")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(recoverWait):
		w.opsMu.Lock()
		defer w.opsMu.Unlock()
		for id := range w.ops {
			log.Printf("recover %s: not done after %v: starting without it", id, recoverWait)
		}
	}
}

// removeBoxLockIfAbsent removes an unused box lock while the caller still holds it.
func (w *Worker) removeBoxLockIfAbsent(id string) {
	if id != "slots" {
		if _, err := os.Stat(w.boxDir(id)); errors.Is(err, os.ErrNotExist) {
			os.Remove(filepath.Join(w.Root, "boxes", "."+id+".lock"))
		}
	}
}

// recoverFolder is Recover for one of box id's folders, under its lock.
func (w *Worker) recoverFolder(ctx context.Context, id, name string) error {
	dir := filepath.Join(w.Root, "boxes", name)
	switch {
	case strings.HasPrefix(name, restorePrefix):
		return os.RemoveAll(dir)
	case strings.HasPrefix(name, trashPrefix):
		// A newer box of the same name has whatever runs by that name.
		if _, err := os.Stat(w.boxDir(id)); errors.Is(err, os.ErrNotExist) {
			if err := w.discard(dir, id); err != nil {
				return err
			}
		}
		return removeDir(dir)
	}
	return w.recoverBox(ctx, id)
}

// recoverBox is Recover for the folder boxes/<id>, under its lock.
func (w *Worker) recoverBox(ctx context.Context, id string) error {
	if err := w.finishRename(id); err != nil {
		return err
	}
	b, err := w.load(id)
	if rpc.KindOf(err) == rpc.NotFound {
		log.Printf("%s: clearing what a create cut short left", id)
		if err := w.discard(w.boxDir(id), id); err != nil {
			return err
		}
		return removeDir(w.boxDir(id))
	} else if errors.Is(err, errUnreadable) {
		if err := w.discard(w.boxDir(id), id); err != nil {
			return err
		}
		return w.save(&Box{ID: id, State: Failed, Created: time.Now().UTC(), Problem: fmt.Sprintf(
			"%v, so it can't start; its files are kept in %s on its machine: copy what you need, then remove it (hutch rm %s)", err, w.boxDir(id), id)})
	} else if err != nil {
		return fmt.Errorf("kept as it is: %w", err)
	}
	if b.State == Running && b.GVisor != "" {
		lock, err := lockMount(w.boxDir(id))
		if err != nil {
			return err
		}
		lock.Close()
	}
	for _, f := range []string{"upload", "rootfs.ext4.reset", "box.json.tmp", renamedRecord + ".tmp"} {
		if err := os.RemoveAll(filepath.Join(w.boxDir(id), f)); err != nil {
			return err
		}
	}
	if err := w.dropUnsynced(b); err != nil {
		return err
	}
	switch {
	case b.State != Running:
		// A wake that was cut may have left a VM the record knows nothing of.
		if err := w.discard(w.boxDir(id), id); err != nil {
			return err
		}
	case w.Alive(b):
		ctx, cancel := context.WithTimeout(ctx, recoverResume)
		w.runtime(b).resume(ctx, b)
		if ctx.Err() != nil {
			log.Printf("%s: its VM doesn't answer; it may still be paused", id)
		}
		cancel()
		if w.adopt(b) {
			log.Printf("%s: keeping snapshot %d, written before hutchd stopped", id, b.Generation)
			if err := w.save(b); err != nil {
				return err
			}
		}
	case w.newest(id) > b.Generation && hasMemory(w.genDir(id, w.newest(id))):
		// A sleep that had saved the box and stopped it: finish it.
		w.stop(b)
		if err := w.rollBackStopped(b); err != nil {
			return err
		}
		log.Printf("%s: finished saving it: %s at snapshot %d", id, b.State, b.Generation)
	}
	// A box whose VM died with nothing newer is recorded so, and reported, by the
	// monitor like any that does.
	return w.tidy(b)
}

// tidy drops what b's record no longer needs: staged and replaced snapshots and,
// for a box that isn't running, the base of a fork and a newer generation that
// an archive or a resize didn't finish, whose disk the box still has.
func (w *Worker) tidy(b *Box) error {
	asleep := b.State == Asleep || b.State == Archived
	var drop []string
	snapshots := w.snapshots(b.ID)
	entries, err := os.ReadDir(snapshots)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	settled := !w.unsynced(b.ID, b.Generation)
	if !settled {
		w.settle(b)
	}
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err != nil || n < b.Generation && settled || n > b.Generation && asleep {
			drop = append(drop, filepath.Join(snapshots, e.Name()))
		}
	}
	if asleep {
		for _, f := range []string{"base.mem", "base.vmstate", "base"} {
			drop = append(drop, filepath.Join(w.boxDir(b.ID), f))
		}
	}
	for _, path := range drop {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

// newest is the highest generation of box id that was completely written.
func (w *Worker) newest(id string) int {
	if gens := generations(w.snapshots(id)); len(gens) > 0 {
		return gens[len(gens)-1]
	}
	return 0
}

// adopt makes a running box's record name the newest snapshot, when that was
// written completely and hutchd stopped before recording it.
func (w *Worker) adopt(b *Box) bool {
	n := w.newest(b.ID)
	if n <= b.Generation {
		return false
	}
	b.Generation, b.BaseMem, b.Fresh, b.Checkpointed = n, "", false, w.savedAt(b.ID, n)
	if b.GVisor != "" {
		if features, err := w.gvisorCPUFeatures(b.GVisor); err == nil {
			b.GVisorFeatures = union(b.GVisorFeatures, features)
		} else {
			b.GVisorFeatures = nil
		}
	}
	return true
}

// stage makes an empty directory to write generation gen of box id in. Only
// commit makes it a snapshot.
func (w *Worker) stage(id string, gen int) (dir string, commit func() error, err error) {
	dir = filepath.Join(w.snapshots(id), fmt.Sprintf(".%d.tmp", gen))
	if err := os.RemoveAll(dir); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	return dir, func() error {
		// One a failed save wrote and didn't record.
		if err := os.RemoveAll(w.genDir(id, gen)); err != nil {
			return err
		}
		return os.Rename(dir, w.genDir(id, gen))
	}, nil
}

// finishRename completes a rename that stopped after the folder had its new
// name, and forgets one that stopped before.
func (w *Worker) finishRename(id string) error {
	note := filepath.Join(w.boxDir(id), renamedRecord)
	b, err := readRecord(note)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err == nil && b.ID == id:
		return os.Rename(note, filepath.Join(w.boxDir(id), "box.json"))
	}
	return os.Remove(note)
}

// free readies id for a new box, clearing what a create cut short left of it.
// The caller holds id's lock.
func (w *Worker) free(id string) error {
	switch _, err := w.load(id); {
	case err == nil:
		return rpc.Errorf(rpc.Conflict, "box %q already exists", id)
	case rpc.KindOf(err) != rpc.NotFound:
		return err
	}
	if _, err := os.Stat(w.boxDir(id)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := w.discard(w.boxDir(id), id); err != nil {
		return err
	}
	if err := removeDir(w.boxDir(id)); err != nil {
		return err
	}
	w.sweepSlots(id)
	return nil
}

// discard ends whatever runs of the box called id, whose folder is dir, going by
// its name alone: its record says nothing runs, or there is none.
func (w *Worker) discard(dir, id string) error {
	if f, err := lockMount(dir); err == nil {
		f.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b := &Box{ID: id}
	if r, err := readRecord(filepath.Join(dir, "box.json")); err == nil {
		b.GVisor = r.GVisor
	}
	for _, path := range []string{w.fcCgroup(id), filepath.Dir(w.jailRoot(id))} {
		if _, err := os.Stat(path); err == nil {
			if err := w.stopJailer(id); err != nil {
				return err
			}
			w.killFirecracker(b)
			break
		}
	}
	// A sandbox exists only while its disk is mounted.
	if mounted(filepath.Join(dir, "root")) {
		if v := w.gvisorVersions(); b.GVisor == "" && len(v) > 0 {
			b.GVisor = v[len(v)-1]
		}
		w.killSandbox(b)
	}
	os.Remove(filepath.Join("/sys/fs/cgroup", w.cgroupPath(id)))
	return nil
}

// removeDir deletes a box's folder, never descending into its mounted disk.
func removeDir(dir string) error {
	f, err := lockMount(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer f.Close()
	if err := unmount(f, filepath.Join(dir, "root")); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

var netnsName = regexp.MustCompile(`^hutch([0-9]+)b?$`)

// sweepSlots removes the networks no box's record holds. A box starting has one
// its record doesn't name yet, so nothing is removed while one might be: own is
// the box the caller holds, which isn't starting.
func (w *Worker) sweepSlots(own string) {
	if w.netns == "" {
		return
	}
	unlock, err := w.lock("")
	if err != nil {
		log.Printf("clear unused networks: %v", err)
		return
	}
	defer unlock()
	entries, err := os.ReadDir(filepath.Join(w.Root, "boxes"))
	if err != nil {
		log.Printf("clear unused networks: %v", err)
		return
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || e.Name() == own {
			continue
		}
		b, err := w.load(e.Name())
		if err != nil && rpc.KindOf(err) != rpc.NotFound {
			return // which it holds can't be told
		}
		if err != nil || b.Slot == 0 {
			other, err := w.lockBox(e.Name(), unix.LOCK_EX|unix.LOCK_NB)
			if err != nil {
				return
			}
			other()
		}
	}
	// Read last: a box that was starting has its record by now.
	held, err := w.heldSlots()
	if err != nil {
		log.Printf("clear unused networks: %v", err)
		return
	}
	netns, err := os.ReadDir(w.netns)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("clear unused networks: %v", err)
		}
		return
	}
	for _, e := range netns {
		m := netnsName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if n, _ := strconv.Atoi(m[1]); !held[n] {
			log.Printf("clearing network slot %d, which no box holds", n)
			held[n] = true
			w.teardown(slot(n))
		}
	}
}
