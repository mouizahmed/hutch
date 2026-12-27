//go:build linux

package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/disk"
	"github.com/mouizahmed/hutch/internal/firecracker"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Boot creates a box from an image and cold boots it. The image's disk is grown to
// diskBytes when that is larger.
func (w *Worker) Boot(ctx context.Context, id, image string, vcpus, memMiB int, diskBytes int64, idle Idle, allow []string, store *Store, creating bool, egress ...keys.EgressPolicy) (*Box, error) {
	if !names.Valid(id) {
		return nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", id)
	}
	if image == "" || image == "." || strings.Contains(image, "/") || strings.Contains(image, "..") {
		return nil, rpc.Errorf(rpc.Invalid, "invalid image name %q", image)
	}
	if _, err := os.Stat(filepath.Join(w.imageDir(image), "rootfs.ext4")); errors.Is(err, os.ErrNotExist) {
		return nil, rpc.Errorf(rpc.Invalid, "no image %q on this machine; images here: %s", image, w.imageNames())
	}
	ctx, unlock, err := w.lockVM(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := w.free(id); err != nil {
		return nil, err
	}
	if err := os.Mkdir(w.boxDir(id), 0o755); err != nil {
		return nil, err
	}
	var eg keys.EgressPolicy
	if len(egress) > 0 {
		eg = egress[0]
	}
	b := &Box{ID: id, Image: image, VCPUs: vcpus, MemMiB: memMiB, FCVersion: w.FCVersion, GVisor: w.GVisor, Class: w.Class(), Created: time.Now().UTC(), Idle: idle, Allow: allow, Egress: eg.Mode, Domains: eg.Domains, Store: store, Creating: creating}
	rootfs := filepath.Join(w.boxDir(id), "rootfs.ext4")
	if err := clone(filepath.Join(w.imageDir(image), "rootfs.ext4"), rootfs); err != nil {
		os.RemoveAll(w.boxDir(id))
		return nil, err
	}
	if err := growDisk(rootfs, diskBytes); err != nil {
		os.RemoveAll(w.boxDir(id))
		return nil, err
	}
	err = w.coldStart(ctx, b)
	if err != nil {
		b.State, b.PID, b.Slot = Failed, 0, 0
		w.save(b)
		return b, fmt.Errorf("%w (box kept as failed; see its console)", err)
	}
	return b, nil
}

// imageNames lists the images on this machine, for an error that names them.
func (w *Worker) imageNames() string {
	var names []string
	ents, _ := os.ReadDir(filepath.Join(w.Root, "images"))
	for _, e := range ents {
		if _, err := os.Stat(filepath.Join(w.imageDir(e.Name()), "rootfs.ext4")); err == nil {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// growDisk extends a sparse ext4 image and its filesystem, offline.
func growDisk(path string, size int64) error {
	fi, err := os.Stat(path)
	if err != nil || size <= fi.Size() {
		return err
	}
	if err := os.Truncate(path, size); err != nil {
		return err
	}
	if code, out, err := e2fsck(context.Background(), "-p", path); err != nil {
		return err
	} else if code >= 4 {
		return fmt.Errorf("e2fsck %s: exit status %d: %s", path, code, out)
	}
	return run("resize2fs", "-f", path)
}

// Rename gives a sleeping box a new id and bucket place; template versions are
// frozen this way. archived takes a box without memory too, and meant, if any, says
// whether a box is the one to rename.
func (w *Worker) Rename(id, newID string, store *Store, archived bool, meant func(*Box) bool) (*Box, error) {
	if !names.Valid(id) {
		return nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", id)
	}
	if !names.Valid(newID) {
		return nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", newID)
	}
	if id == newID {
		return nil, fmt.Errorf("box %q already has that id", id)
	}
	for _, name := range []string{min(id, newID), max(id, newID)} {
		unlock, err := w.lock(name)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	// Asked again by a lead that didn't hear that it was done.
	if b, err := w.load(newID); err == nil && store != nil && b.Store != nil && b.Store.Prefix == store.Prefix {
		return b, disk.SyncOne(filepath.Join(w.Root, "boxes"))
	}
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	if meant != nil && !meant(b) {
		return nil, rpc.Errorf(rpc.Conflict, "box %q was made or saved again since", id)
	}
	if b.State == Archived && !archived {
		return nil, rpc.Errorf(rpc.Conflict, "box %q has no saved memory, as after its VM died: wake it, then try again", id)
	} else if b.State != Asleep && b.State != Archived {
		return nil, rpc.Errorf(rpc.Conflict, "box %q must be asleep to rename it", id)
	}
	if err := w.free(newID); err != nil {
		return nil, err
	}
	// Boxes are made from it from now on.
	if err := settleIn(w.snapshots(id), b.Generation); err != nil {
		return nil, err
	}
	// The reference's chunks are kept by manifests at the old place, which may go.
	if err := os.RemoveAll(w.refDir(id)); err != nil {
		return nil, err
	}
	b.ID, b.Store, b.Uploaded, b.RefFrom = newID, store, 0, ""
	b.Creating = false
	// The new record waits beside the old: the folder's rename is what renames
	// the box, and Recover puts the record in place if this stops before it can.
	if err := writeRecord(filepath.Join(w.boxDir(id), renamedRecord), b); err != nil {
		return nil, err
	}
	if err := os.Rename(w.boxDir(id), w.boxDir(newID)); err != nil {
		return nil, err
	}
	if err := w.finishRename(newID); err != nil {
		return nil, err
	}
	if err := disk.SyncOne(filepath.Join(w.Root, "boxes")); err != nil {
		return nil, err
	}
	return b, nil
}

// SetStore gives a sleeping box that has no place in the bucket one, so its
// newest generation is uploaded. A box that has one keeps it: moving a box's
// snapshots to another place is a rename.
func (w *Worker) SetStore(id string, store *Store) (*Box, error) {
	if store == nil {
		return nil, errors.New("no store given")
	}
	unlock, err := w.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	if b.State != Asleep && b.State != Archived {
		return nil, rpc.Errorf(rpc.Conflict, "box %q must be asleep to give it a store", id)
	}
	if b.Store != nil {
		return nil, fmt.Errorf("box %q is already stored at %s", id, b.Store.Prefix)
	}
	// A default template is ready once it has a store.
	if err := settleIn(w.snapshots(id), b.Generation); err != nil {
		return nil, err
	}
	b.Store, b.Uploaded = store, 0
	if err := w.save(b); err != nil {
		return nil, err
	}
	return b, nil
}

// Fork creates a box from a sleeping box's snapshot or a running box's newest
// checkpoint: the disk is reflinked and the memory file is shared copy-on-write
// until the new box writes to it. With freshGuest, a snapshot whose guest is
// older than this machine's is not restored: the fork cold boots its disk with
// the machine's guest, which loses nothing in a box that has never run.
func (w *Worker) Fork(ctx context.Context, srcID, id string, idle Idle, allow []string, store *Store, freshGuest, creating bool, egress ...keys.EgressPolicy) (*Box, error) {
	ctx, unlockSrc, done, err := w.startCopy(ctx, srcID, id)
	if err != nil {
		return nil, err
	}
	defer done()
	cold, stale := false, false
	b, err := w.copyFromSnapshot(srcID, id, store, func(src *Box) bool {
		stale = freshGuest && src.GuestProto < guestproto.Version
		// One resized or asleep for long, and not saved since, has only its disk saved.
		cold = stale || !hasMemory(w.genDir(srcID, src.Generation))
		return !cold
	})
	unlockSrc()
	if err == nil {
		// A copy of a box is given no idle policy: it keeps its source's.
		if idle != (Idle{}) {
			b.Idle = idle
		}
		b.Allow, b.Store, b.Creating = allow, store, creating
		if len(egress) > 0 {
			b.Egress, b.Domains = egress[0].Mode, egress[0].Domains
		}
		if cold {
			if stale {
				log.Printf("fork %s: %s's saved memory holds guest protocol %d, this machine's is %d; cold booting its disk", id, srcID, b.GuestProto, guestproto.Version)
			}
			b.StaleGuest = stale
			err = w.coldStart(ctx, b)
		} else {
			err = w.runtime(b).startFork(ctx, b)
		}
	}
	if err != nil {
		os.RemoveAll(w.boxDir(id))
		return nil, err
	}
	return b, nil
}

// startCopy readies id's folder for a copy of box srcID, and holds both until
// unlockSrc, once all of srcID is taken, and done.
func (w *Worker) startCopy(ctx context.Context, srcID, id string) (_ context.Context, unlockSrc, done func(), err error) {
	if !names.Valid(srcID) {
		return nil, nil, nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", srcID)
	}
	if !names.Valid(id) {
		return nil, nil, nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", id)
	}
	if srcID == id {
		return nil, nil, nil, fmt.Errorf("cannot fork box %q onto itself", id)
	}
	var unlockID func()
	if srcID < id {
		if unlockSrc, err = w.lock(srcID); err != nil {
			return nil, nil, nil, err
		}
		if unlockID, err = w.lock(id); err != nil {
			unlockSrc()
			return nil, nil, nil, err
		}
	} else {
		if unlockID, err = w.lock(id); err != nil {
			return nil, nil, nil, err
		}
		if unlockSrc, err = w.lock(srcID); err != nil {
			unlockID()
			return nil, nil, nil, err
		}
	}
	ctx, end, err := w.begin(ctx, id)
	if err == nil {
		if err = w.free(id); err == nil {
			err = os.Mkdir(w.boxDir(id), 0o755)
		}
		if err != nil {
			end()
		}
	}
	if err != nil {
		unlockSrc()
		unlockID()
		return nil, nil, nil, err
	}
	return ctx, unlockSrc, func() { end(); unlockID() }, nil
}

// Snapshot makes id a copy of all that the newest save of box srcID holds. It is
// never started (Box.Snapshot), and is on disk when this returns.
func (w *Worker) Snapshot(ctx context.Context, srcID, id string, allow []string, store *Store, creating bool, egress keys.EgressPolicy) (*Box, error) {
	_, unlockSrc, done, err := w.startCopy(ctx, srcID, id)
	if err != nil {
		return nil, err
	}
	defer done()
	var from string
	gen := w.genDir(id, 1)
	b, err := w.copyFromSnapshot(srcID, id, store, func(src *Box) bool {
		from = w.genDir(srcID, src.Generation)
		return false
	})
	if err == nil {
		err = cloneDir(from, gen)
	}
	unlockSrc()
	if err == nil {
		err = settleIn(w.snapshots(id), 1)
	}
	if err == nil {
		b.Snapshot, b.State, b.Generation, b.Checkpointed = true, Archived, 1, time.Now().UTC()
		if hasMemory(gen) {
			b.State = Asleep
		}
		b.Allow, b.Store, b.Creating, b.Egress, b.Domains = allow, store, creating, egress.Mode, egress.Domains
		if b.Size, err = allocated(gen); err == nil {
			err = w.save(b)
		}
	}
	if err != nil {
		os.RemoveAll(w.boxDir(id))
		return nil, err
	}
	return b, nil
}

// allocated is how much disk the files in dir take, with what they share.
func allocated(dir string) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, e := range entries {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(dir, e.Name()), &st); err != nil {
			return 0, err
		}
		n += st.Blocks * 512
	}
	return n, nil
}

// copyFromSnapshot copies (reflinks) the source box's disk and, when warm says
// so, links its memory. Caller must hold both srcID and id locks (in canonical
// order) and release srcID once this returns, so many forks of one box can
// start in parallel.
func (w *Worker) copyFromSnapshot(srcID, id string, store *Store, warm func(src *Box) bool) (*Box, error) {
	src, err := w.load(srcID)
	if err != nil {
		return nil, err
	}
	// A running box forks from its newest checkpoint, which the held lock keeps
	// from being replaced; the source runs on.
	if !src.State.Sleeping() && (src.State != Running || src.Generation == 0) {
		return nil, rpc.Errorf(rpc.Conflict, "box %q must be asleep, or saved since it started, to copy it", srcID)
	}
	gen := w.genDir(srcID, src.Generation)
	// A disk alone boots on any class.
	if hasMemory(gen) && !w.warm(src.Class) {
		return nil, fmt.Errorf("box %q has machine class %s, this worker runs %s", srcID, src.Class, strings.Join(w.Classes(), ", "))
	}
	dir := w.boxDir(id)
	if err := clone(filepath.Join(gen, "rootfs.ext4"), filepath.Join(dir, "rootfs.ext4")); err != nil {
		return nil, err
	}
	b := &Box{ID: id, Image: src.Image, VCPUs: src.VCPUs, MemMiB: src.MemMiB, FCVersion: src.FCVersion, GVisor: src.GVisor, GVisorFeatures: append([]string(nil), src.GVisorFeatures...), Class: src.Class,
		Token: src.Token, GuestProto: src.GuestProto, Idle: src.Idle, Created: time.Now().UTC()}
	if src.Store != nil && store != nil {
		w.copyReference(src, b, store)
	}
	if !warm(src) {
		return b, nil
	}
	if err := w.runtime(b).linkBase(b, gen, dir); err != nil {
		return nil, err
	}
	return b, nil
}

// copyReference gives b what its first upload compares with: the source's stored
// chunks are b's until it changes them. Only chunks under a key b has: the
// source's own when both are an environment's, else the default template's that
// store.Shared names. Without any, b uploads everything.
func (w *Worker) copyReference(src, b *Box, store *Store) {
	var from, ref string
	switch {
	case store.Shared != "" && src.Store.Environment == store.Shared:
		// The source is the template: what it saved, uploaded yet or not.
		from, ref = ManifestName(src.Store, src.Generation), w.genDir(src.ID, src.Generation)
	case store.Shared != "" && src.Store.Shared == store.Shared:
		from, ref = src.RefFrom, w.refDir(src.ID)
		if from == "" && src.Uploaded > 0 {
			from = ManifestName(src.Store, src.Uploaded)
		}
	case src.Store.Environment == store.Environment && src.Uploaded == src.Generation:
		from, ref = ManifestName(src.Store, src.Uploaded), w.refDir(src.ID)
	default:
		return
	}
	dir := w.refDir(b.ID)
	err := cloneDir(ref, dir)
	if m := w.reference(b.ID); err == nil && m != nil && src.Store.Environment != store.Environment {
		m.Reference(false)
		data, _ := json.Marshal(m)
		err = os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o600)
	}
	if err != nil {
		os.RemoveAll(dir)
		return
	}
	b.RefFrom = from
}

// Wake restores a sleeping box from its latest snapshot.
func (w *Worker) Wake(ctx context.Context, id string) (*Box, error) {
	ctx, unlock, err := w.lockVM(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	if b.Snapshot {
		return nil, rpc.Errorf(rpc.Conflict, "%s is a snapshot, which is never started", id)
	}
	if b.State == Archived {
		return w.coldWake(ctx, b)
	}
	// Awake already: whoever asked has what they wanted.
	if w.Alive(b) {
		return b, nil
	}
	if b.State != Asleep {
		return nil, rpc.Errorf(rpc.Conflict, "box %q is %s", id, b.State)
	}
	if !w.warm(b.Class) {
		return nil, fmt.Errorf("box %q has machine class %s, this worker runs %s; it needs a cold boot", id, b.Class, strings.Join(w.Classes(), ", "))
	}
	gen := w.genDir(id, b.Generation)
	// The disk taken with the snapshot, not the box's live one: a wake that failed
	// partway ran the box, and its writes no longer match the snapshot's memory.
	if err := resetDisk(filepath.Join(gen, "rootfs.ext4"), filepath.Join(w.boxDir(id), "rootfs.ext4")); err != nil {
		return nil, err
	}
	if err := w.runtime(b).wake(ctx, b, gen); err != nil {
		b.State, b.PID, b.BaseMem = Asleep, 0, ""
		if !errors.Is(err, errSnapshotRefused) {
			w.save(b)
			return nil, err
		}
		// The disk was reset to the snapshot's and the guest never ran: drop the
		// memory as Archive does and boot that disk, so the box still wakes.
		log.Printf("wake %s: %v; cold booting generation %d's disk instead", id, err, b.Generation)
		if err := w.archive(b); err != nil {
			w.save(b)
			return nil, err
		}
		cold, coldErr := w.coldWake(ctx, b)
		if coldErr == nil {
			w.reportMu.Lock()
			w.coldWakes = append(w.coldWakes, api.ColdWake{Box: id, Reason: err.Error()})
			w.reportMu.Unlock()
		}
		return cold, coldErr
	}
	return b, nil
}

// TakeColdWakes drains the refused-snapshot wakes since the previous report.
func (w *Worker) TakeColdWakes() []api.ColdWake {
	w.reportMu.Lock()
	defer w.reportMu.Unlock()
	events := w.coldWakes
	w.coldWakes = nil
	return events
}

// start sets up the network and jail, runs boot (cold boot or restore), then sends
// hutch-guest the restore message. On failure everything it created is undone.
func (w *Worker) start(ctx context.Context, b *Box, links map[string]string, boot func(*vm) error, guestTimeout time.Duration) error {
	s, err := w.newNetwork(b.ID, b.Allow, keys.EgressPolicy{Mode: b.Egress, Domains: b.Domains})
	if err != nil {
		return err
	}
	b.Slot = int(s)
	fail := func(err error) error {
		w.killFirecracker(b)
		w.teardown(s)
		b.Slot = 0
		return err
	}
	m, err := w.startJailer(ctx, b, s, links)
	if err != nil {
		return fail(err)
	}
	if err := boot(m); err != nil {
		return fail(err)
	}
	if err := w.guestRestore(ctx, b, guestTimeout); err != nil {
		return fail(fmt.Errorf("guest: %w", err))
	}
	// Running only once the guest answers, so no report sees a box whose start fails.
	b.State, b.Checkpointed = Running, time.Now().UTC()
	if err := w.save(b); err != nil {
		return fail(err)
	}
	return nil
}

func (w *Worker) guestRestore(ctx context.Context, b *Box, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	w.disconnect(b.ID)
	c := w.guest(b)
	// The record isn't saved yet, and this start has the address to itself.
	c.Check = nil
	b.Started = time.Now().UnixNano()
	for {
		attempt, cancelAttempt := context.WithTimeout(ctx, 2*time.Second)
		hello, err := c.Hello(attempt)
		cancelAttempt()
		if err == nil {
			b.GuestProto = hello.Version
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no answer from hutch-guest: %w", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	seed := make([]byte, 32)
	rand.Read(seed)
	// A gVisor box's token is fixed in its sandbox; a microVM's guest takes a new
	// one here, and the caller saves it with the box.
	if b.GVisor == "" {
		b.Token = newToken()
	}
	return c.Restore(ctx, guestproto.Restore{UnixNano: time.Now().UnixNano(), BoxID: b.ID, Hostname: b.ID, Seed: seed, PortToken: b.Token})
}

// SetCreating records whether a box is being created (Box.Creating).
func (w *Worker) SetCreating(id string, creating bool) (*Box, error) {
	unlock, err := w.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	b.Creating = creating
	return b, w.save(b)
}

// Sleep snapshots a running box and stops its VM. A box asleep already, as one
// this machine just put to sleep for being idle, is as asked.
func (w *Worker) Sleep(ctx context.Context, id string) (*Box, error) {
	ctx, unlock, err := w.lockVM(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if b, err := w.load(id); err == nil && b.State == Running && !w.Alive(b) {
		_, err := w.recordDeath(ctx, b, true)
		return b, err
	}
	b, err := w.loadSavable(ctx, id)
	if asleep(err) {
		return w.load(id)
	} else if err != nil {
		return nil, err
	}
	if err := w.runtime(b).snapshot(ctx, b, false); err != nil {
		return nil, w.saveError(b, err)
	}
	// Before its VM ends, so that a box recorded as running whose VM is gone died,
	// and its disk may be newer than any snapshot.
	b.State, b.BaseMem = Asleep, ""
	if err := w.save(b); err != nil {
		// Unless it was written after all, the box runs on.
		if r, lerr := w.load(id); lerr != nil || r.State == Running {
			w.runtime(b).resume(context.WithoutCancel(ctx), b)
			w.saved(id)
			return nil, err
		}
	}
	w.stop(b)
	w.teardown(slot(b.Slot))
	b.Slot = 0
	if err := w.save(b); err != nil {
		return nil, err
	}
	w.settle(b)
	os.Remove(filepath.Join(w.boxDir(id), "base.mem"))
	os.Remove(filepath.Join(w.boxDir(id), "base.vmstate"))
	os.RemoveAll(filepath.Join(w.boxDir(id), "base"))
	return b, nil
}

// Checkpoint snapshots a running box and lets it run on: a brief pause.
func (w *Worker) Checkpoint(ctx context.Context, id string) (*Box, error) {
	ctx, unlock, err := w.lockVM(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := w.checkpointLocked(ctx, id)
	if err != nil && errors.Is(context.Cause(ctx), errEnding) {
		err = fmt.Errorf("%w: %w", errEnding, err)
	}
	return b, err
}

// CheckpointRunning checkpoints every alive running box on this worker,
// skipping any that sleeps or is being removed by then.
func (w *Worker) CheckpointRunning(ctx context.Context) error {
	boxes, err := w.List()
	if err != nil {
		return err
	}
	for _, b := range boxes {
		if b.State == Running && w.Alive(b) {
			if _, err := w.Checkpoint(ctx, b.ID); err != nil && !errors.As(err, new(NotRunningError)) && !errors.Is(err, errEnding) {
				return fmt.Errorf("checkpoint %s: %w", b.ID, err)
			}
		}
	}
	return nil
}

// TryCheckpoint leaves a busy box alone. The background monitor will try again
// on its next pass.
func (w *Worker) TryCheckpoint(ctx context.Context, id string) (*Box, error) {
	unlock, err := w.lockBox(id, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx, done, err := w.begin(ctx, id)
	if err != nil {
		return nil, err
	}
	defer done()
	return w.checkpointLocked(ctx, id)
}

func (w *Worker) checkpointLocked(ctx context.Context, id string) (*Box, error) {
	b, err := w.loadSavable(ctx, id)
	// A sleeping box's snapshot is as new as one can be.
	if asleep(err) {
		return w.load(id)
	} else if err != nil {
		return nil, err
	}
	if err := w.runtime(b).snapshot(ctx, b, true); err != nil {
		return nil, w.saveError(b, err)
	}
	if err := w.save(b); err != nil {
		return nil, err
	}
	w.settle(b)
	return b, nil
}

// saveError adds to a failed save what it cost a box whose VM or sandbox died
// with it.
func (w *Worker) saveError(b *Box, err error) error {
	if w.Alive(b) {
		return err
	}
	return fmt.Errorf("%w; box %q died during the save: its programs ended, and it starts again from its disk", err, b.ID)
}

// SetNetwork updates a box's outbound egress policy (open | deny | allowlist),
// domain allowlist and network.allow. A running box's
// netns filter table and keys proxy handler are reloaded without restarting the
// VM. The policy a box already has is left alone: the lead sends it before every
// wake and reconnect, and reloading would drop the box's proxied connections.
func (w *Worker) SetNetwork(id string, egress keys.EgressMode, domains, allow []string) (*Box, error) {
	unlock, err := w.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	if b.Egress == egress && slices.Equal(b.Domains, domains) && slices.Equal(b.Allow, allow) {
		return b, nil
	}
	b.Egress = egress
	b.Domains = append([]string(nil), domains...)
	b.Allow = append([]string(nil), allow...)
	if b.State == Running && b.Slot != 0 && w.Alive(b) {
		s := slot(b.Slot)
		if err := s.reloadFilter(b.Allow, b.Egress); err != nil {
			return nil, fmt.Errorf("reload network filter: %w", err)
		}
		if w.Keys != nil {
			if err := w.Keys.Open(b.ID, s.netnsPath(), b.Allow, keys.EgressPolicy{Mode: b.Egress, Domains: b.Domains}); err != nil {
				return nil, fmt.Errorf("reload keys proxy: %w", err)
			}
		}
	}
	// Saved once it holds, so that a reload that failed is tried again.
	return b, w.save(b)
}

// syncGuest flushes the guest's page cache to its disk, so the disk alone is a
// consistent copy: a cold boot from it (archive, a move to another snapshot class)
// must not lose the last writes. A guest that doesn't answer is snapshotted anyway.
func (w *Worker) syncGuest(ctx context.Context, b *Box) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	w.guest(b).Exec(ctx, guestproto.Exec{Argv: []string{"sync"}, User: "root"}, io.Discard, io.Discard)
}

func (w *Worker) running(b *Box) *vm {
	return &vm{w: w, box: b, slot: slot(b.Slot), jail: w.jailRoot(b.ID), api: firecracker.NewClient(filepath.Join(w.jailRoot(b.ID), jailAPI))}
}

// snapshotGen pauses a running box and writes its next generation: the memory file
// is the previous one with the diff applied, and the disk is reflinked while the VM
// is paused, so both match. The VM stays paused. On failure (a full disk, say) what
// was written is dropped and the VM resumed.
func (w *Worker) snapshotGen(ctx context.Context, b *Box, m *vm) error {
	gen, commit, err := w.stage(b.ID, b.Generation+1)
	if err != nil {
		return err
	}
	// Firecracker forgets which pages were written once it has saved them, so from
	// here until the new generation is recorded, the record names no base for a
	// diff: after a failure or a hutchd killed partway, the next snapshot is full.
	if b.BaseMem != "" || b.Fresh {
		unbased := *b
		unbased.BaseMem, unbased.Fresh = "", false
		if err := w.save(&unbased); err != nil {
			return err
		}
	}
	w.syncGuest(ctx, b)
	state, diff, err := m.snapshot(ctx)
	fail := func(err error) error {
		os.RemoveAll(gen)
		os.Remove(filepath.Join(m.jail, jailSnap, "vmstate"))
		os.Remove(filepath.Join(m.jail, jailSnap, "mem"))
		b.BaseMem, b.Fresh = "", false // as the record already says
		// Called off or not, the VM runs on, as after a hutchd killed here.
		if rerr := m.resume(ctx); rerr != nil {
			return fmt.Errorf("%w; and resuming the VM failed: %w", err, rerr)
		}
		w.saved(b.ID)
		return err
	}
	if err != nil {
		return fail(err)
	}
	mem := filepath.Join(gen, "mem")
	if b.BaseMem != "" {
		if err := clone(b.BaseMem, mem); err != nil {
			return fail(err)
		}
		if err := applyDiff(mem, diff); err != nil {
			return fail(err)
		}
		os.Remove(diff)
	} else {
		if err := os.Rename(diff, mem); err != nil {
			return fail(err)
		}
		if err := applyDiff(mem, mem); err != nil {
			return fail(err)
		}
	}
	if err := os.Rename(state, filepath.Join(gen, "vmstate")); err != nil {
		return fail(err)
	}
	if err := clone(filepath.Join(w.boxDir(b.ID), "rootfs.ext4"), filepath.Join(gen, "rootfs.ext4")); err != nil {
		return fail(err)
	}
	if err := w.markUnsynced(gen); err != nil {
		return fail(err)
	}
	if err := commit(); err != nil {
		return fail(err)
	}
	b.Generation, b.Checkpointed, b.Fresh = b.Generation+1, time.Now().UTC(), false
	return nil
}

// ForceStop unconditionally stops a box's VM or sandbox. The monitor then records
// it like any that died.
func (w *Worker) ForceStop(id string) error {
	release, err := w.end(id)
	if err != nil {
		return err
	}
	defer release()
	b, err := w.load(id)
	if err != nil {
		return err
	}
	w.stop(b)
	return nil
}

// Remove deletes a box, once its upload in flight, if any, has stopped. The box
// is gone, and its name free, once its folder is renamed out of the way.
func (w *Worker) Remove(id string) error {
	return w.RemoveIf(id, func(*Box) bool { return true })
}

// RemoveIf removes box id if meant says so of what is there under that name.
func (w *Worker) RemoveIf(id string, meant func(*Box) bool) error {
	// Before anything of it is ended, and again once nothing changes it.
	if b, err := w.load(id); err == nil && !meant(b) {
		return nil
	}
	defer w.stopUploads(id)()
	release, err := w.end(id)
	if err != nil {
		return err
	}
	defer release()
	b, err := w.load(id)
	if rpc.KindOf(err) == rpc.NotFound {
		// Already gone, as after a failed start.
		if err := w.free(id); err != nil {
			return err
		}
		// By a hutchd killed before that was on disk, maybe.
		if err := disk.SyncOne(filepath.Join(w.Root, "boxes")); err != nil {
			return err
		}
		return nil
	} else if err != nil {
		return err
	}
	if !meant(b) {
		return nil
	}
	trash := filepath.Join(w.Root, "boxes", fmt.Sprintf("%s%d-%s", trashPrefix, time.Now().UnixNano(), id))
	if err := os.Rename(w.boxDir(id), trash); err != nil {
		return err
	}
	w.repairs.Delete(id)
	w.stop(b)
	if b.Slot != 0 {
		w.teardown(slot(b.Slot))
	}
	if err := disk.SyncOne(filepath.Dir(trash)); err != nil {
		return err
	}
	if err := removeDir(trash); err != nil {
		log.Printf("%s: removed, but its files stay until hutchd restarts: %v", id, err)
	}
	return nil
}

func (w *Worker) loadRunning(id string) (*Box, error) {
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	if b.State != Running {
		return nil, rpc.Errorf(rpc.Conflict, "%w", NotRunningError{ID: id, State: b.State})
	}
	if w.DiskPaused(id) {
		return nil, rpc.Errorf(rpc.Conflict, "%w", DiskPausedError{ID: id})
	}
	return b, nil
}

// loadSavable is loadRunning for a save. That can come from a `hutchd box`
// command, whose process doesn't know what the daemon froze, so it asks the
// runtime. Under the box's lock, only PauseForDisk leaves a box paused.
func (w *Worker) loadSavable(ctx context.Context, id string) (*Box, error) {
	b, err := w.loadRunning(id)
	if err != nil {
		return nil, err
	}
	if w.runtime(b).paused(ctx, b) {
		return nil, rpc.Errorf(rpc.Conflict, "%w", DiskPausedError{ID: id})
	}
	return b, nil
}

// DiskPausedError: a box that had to be running is frozen because the machine's
// disk is nearly full.
type DiskPausedError struct{ ID string }

func (e DiskPausedError) Error() string {
	return fmt.Sprintf("box %q is paused: the machine's disk is nearly full (machine.disk_reserve); it runs again once space is freed (hutch machine gc, or remove boxes there)", e.ID)
}

// DiskPaused reports whether PauseForDisk froze the box and it hasn't resumed.
func (w *Worker) DiskPaused(id string) bool {
	_, ok := w.diskPaused.Load(id)
	return ok
}

// PauseForDisk freezes a running box so it writes nothing more to a disk that
// is filling up. A pause writes nothing, unlike a sleep, which needs room for a
// snapshot. It reports whether the box was frozen now.
func (w *Worker) PauseForDisk(ctx context.Context, id string) (bool, error) {
	ctx, unlock, err := w.lockVM(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return false, err
	}
	if b.State != Running || !w.Alive(b) || w.DiskPaused(id) {
		return false, nil
	}
	if err := w.runtime(b).pause(ctx, b); err != nil {
		return false, err
	}
	w.diskPaused.Store(id, true)
	return true, nil
}

// ResumeFromDisk runs a box PauseForDisk froze. It reports whether it was frozen.
func (w *Worker) ResumeFromDisk(ctx context.Context, id string) (bool, error) {
	ctx, unlock, err := w.lockVM(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !w.DiskPaused(id) {
		return false, nil
	}
	b, err := w.load(id)
	if err == nil && b.State == Running && w.Alive(b) {
		w.runtime(b).resume(ctx, b)
	}
	w.diskPaused.Delete(id)
	return true, nil
}

// asleep reports whether err is loadRunning's for a box that sleeps.
func asleep(err error) bool {
	var not NotRunningError
	return errors.As(err, &not) && not.State.Sleeping()
}

// NotRunningError: a box that had to be running wasn't.
type NotRunningError struct {
	ID    string
	State State
}

func (e NotRunningError) Error() string { return fmt.Sprintf("box %q is %s", e.ID, e.State) }

func (w *Worker) Exec(ctx context.Context, id string, e guestproto.Exec, stdout, stderr io.Writer) (int, error) {
	b, err := w.loadRunning(id)
	if err != nil {
		return 0, err
	}
	c := w.guest(b)
	return c.Exec(ctx, e, stdout, stderr)
}

// WriteFiles writes files into a running box and adds watch to the files its
// status reports hashes of.
func (w *Worker) WriteFiles(ctx context.Context, id string, f guestproto.Files, generation int) error {
	ctx, unlock, err := w.lockVM(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	b, err := w.loadRunning(id)
	if err != nil {
		return err
	}
	if f.Keep && b.Generation != generation {
		return rpc.Errorf(rpc.Conflict, "%s's save changed while applying config; apply it again", id)
	}
	if len(f.Files) == 0 {
		return nil
	}
	return w.guest(b).Files(ctx, f)
}

// DialPort opens a byte stream to a TCP port on a running box's loopback.
func (w *Worker) DialPort(ctx context.Context, id string, port int) (net.Conn, error) {
	b, err := w.loadRunning(id)
	if err != nil {
		return nil, err
	}
	return w.portGuest(b).DialPort(ctx, port)
}

// GuestVersion returns the protocol version a running box's hutch-guest speaks.
func (w *Worker) GuestVersion(ctx context.Context, id string) (int, error) {
	b, err := w.loadRunning(id)
	if err != nil {
		return 0, err
	}
	hello, err := w.guest(b).Hello(ctx)
	return hello.Version, err
}

// DialGuest returns a dialer of raw connections to the hutch-guest of the
// running box called id. It keeps to the box it first finds: one later given the
// same name is never reached.
func (w *Worker) DialGuest(id string) func(context.Context) (net.Conn, error) {
	var created time.Time
	return func(ctx context.Context) (net.Conn, error) {
		b, err := w.loadRunning(id)
		if err != nil {
			return nil, err
		}
		if !created.IsZero() && !b.Created.Equal(created) {
			return nil, removedError(id)
		}
		created = b.Created
		return w.guest(b).Dial(ctx)
	}
}

func (w *Worker) GuestStatus(ctx context.Context, id string) (guestproto.Status, error) {
	b, err := w.loadRunning(id)
	if err != nil {
		return guestproto.Status{}, err
	}
	return w.guest(b).Status(ctx, guestproto.StatusParams{Git: true})
}

// GuestThreads is a running box's guest status without its watched files: what
// its threads show.
func (w *Worker) GuestThreads(ctx context.Context, id string) (guestproto.Status, error) {
	b, err := w.load(id)
	if err != nil {
		return guestproto.Status{}, err
	}
	return w.guest(b).Status(ctx, guestproto.StatusParams{})
}

// ThreadOp performs a native persistent PTY thread operation inside a running box.
func (w *Worker) ThreadOp(ctx context.Context, id string, op guestproto.ThreadOp) (*guestproto.ThreadStatus, error) {
	b, err := w.loadRunning(id)
	if err != nil {
		return nil, err
	}
	return w.guest(b).Thread(ctx, op)
}

// Alive reports whether a running box's Firecracker or sandbox process still exists.
func (w *Worker) Alive(b *Box) bool {
	return b.State == Running && b.PID > 0 && w.runtime(b).owns(b)
}

func (b *Box) ReachIP() string {
	if b.Slot == 0 {
		return ""
	}
	return slot(b.Slot).ReachIP()
}

// clone makes a copy-on-write copy (reflink) of src at dst.
func clone(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		out.Close()
		os.Remove(dst)
		return fmt.Errorf("reflink %s: %w (is %s on XFS with reflink?)", src, err, filepath.Dir(dst))
	}
	return out.Close()
}

// coldStart boots a box from its disk alone, on this worker's backend, with the
// machine's hutch-guest: no process needs the one on the disk.
func (w *Worker) coldStart(ctx context.Context, b *Box) error {
	// A sandbox left by a hutchd that stopped may still have the disk mounted.
	if err := w.unmountDisk(b.ID); err != nil {
		return err
	}
	if err := w.installGuest(filepath.Join(w.boxDir(b.ID), "rootfs.ext4")); err != nil {
		return err
	}
	b.BaseMem, b.Class, b.FCVersion, b.GVisor = "", w.Class(), w.FCVersion, w.GVisor
	b.GVisorFeatures = nil
	return w.runtime(b).coldStart(ctx, b)
}

// guestPath is where a box's disk holds the hutch-guest it boots as init.
const guestPath = "/usr/local/bin/hutch-guest"

// installGuest writes the machine's hutch-guest (its layer's) into a box disk
// that nothing has mounted.
func (w *Worker) installGuest(disk string) error {
	guest := filepath.Join(w.Root, "layer", "hutch-guest")
	fi, err := os.Stat(guest)
	if errors.Is(err, os.ErrNotExist) {
		return nil // a worker in tests, with no layer
	} else if err != nil {
		return err
	}
	// A snapshot's disk was never unmounted: its journal is replayed first, so
	// the boot's replay can't undo the write. Exit 1 is errors corrected.
	if out, err := exec.Command("e2fsck", "-p", disk).CombinedOutput(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() >= 4 {
			return fmt.Errorf("e2fsck %s: %w: %s", disk, err, out)
		}
	}
	// debugfs exits 0 whatever its commands do, so the result is checked after.
	script := fmt.Sprintf("rm %[2]s\nwrite %[1]q %[2]s\nsif %[2]s mode 0100755\nsif %[2]s uid 0\nsif %[2]s gid 0\n", guest, guestPath)
	cmd := exec.Command("debugfs", "-w", "-f", "-", disk)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("debugfs %s: %w: %s", disk, err, out)
	}
	out, err := exec.Command("debugfs", "-R", "stat "+guestPath, disk).CombinedOutput()
	if err != nil {
		return fmt.Errorf("debugfs %s: %w: %s", disk, err, out)
	}
	if !strings.Contains(string(out), fmt.Sprintf("Size: %d\n", fi.Size())) {
		return fmt.Errorf("writing hutch-guest into %s failed: %s", disk, out)
	}
	return nil
}

// resetDisk replaces a box's disk with a reflink of a snapshot's.
func resetDisk(snapshot, disk string) error {
	os.Remove(disk + ".reset")
	if err := clone(snapshot, disk+".reset"); err != nil {
		return err
	}
	return os.Rename(disk+".reset", disk)
}
