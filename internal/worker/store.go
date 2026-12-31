//go:build linux

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/disk"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The files of a snapshot, a Firecracker VM's or a gVisor sandbox's; an archived
// box has only its disk.
var snapshotFiles = append([]string{"rootfs.ext4", "mem", "vmstate"}, checkpointFiles...)

func (w *Worker) refDir(id string) string { return filepath.Join(w.boxDir(id), "ref") }

func ManifestName(s *Store, gen int) string { return durable.ManifestName(s.Prefix, s.Owner, gen) }

func cloneDir(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			if err := clone(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

type bucketNow struct {
	id     string
	copies []string
}

// SetBucket records the ID of the bucket in use, and the boxes here that are
// copies of template versions.
func (w *Worker) SetBucket(id string, copies []string) { w.bucket.Store(&bucketNow{id, copies}) }

func (w *Worker) bucketNow() bucketNow {
	if now := w.bucket.Load(); now != nil {
		return *now
	}
	return bucketNow{}
}

// Pending reports whether this machine has yet to upload the box's latest generation.
func (w *Worker) Pending(b *Box) bool {
	now := w.bucketNow()
	return b.pending(now.id) && !slices.Contains(now.copies, b.ID)
}

// pending reports whether the bucket with this ID lacks the box's latest generation.
func (b *Box) pending(bucket string) bool {
	return b.Store != nil && b.Generation > 0 && (b.Uploaded < b.Generation || b.Bucket != bucket)
}

// Upload stores the box's latest generation in the bucket. Only chunks whose blocks
// changed since the last upload are read; the rest are taken from its manifest.
func (w *Worker) Upload(ctx context.Context, id string, s *durable.Store, k durable.Key) (map[string]durable.Stats, error) {
	st := map[string]durable.Stats{}
	work := filepath.Join(w.boxDir(id), "upload")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	up := &upload{cancel: cancel, done: make(chan struct{})}
	b, err := w.prepareUpload(id, s.ID, work, up)
	if err != nil || b == nil {
		return st, err
	}
	defer w.endUpload(id, up)
	defer os.RemoveAll(work)

	sharing := *s
	if ns := b.Store.Shared; ns != "" && s.KeyOf != nil {
		if key, ok := s.KeyOf(ns); ok {
			sharing.Shared = &key
		}
	}
	s = &sharing
	ref := w.reference(id)
	if b.Bucket != s.ID {
		ref, b.RefFrom = nil, ""
	}
	// A copy reuses its source's chunks, which garbage collection keeps only while
	// the source's manifest is there. Without it, every chunk is read and checked.
	switch {
	case b.Store.Shared != "" && s.Shared == nil:
		// Without the template's key, the box uploads everything.
		ref = nil
	case b.RefFrom != "":
		// The lead refuses a linked machine the manifest of a source that was
		// removed (rpc.Forbidden).
		if _, err := s.Bucket.Head(ctx, b.RefFrom); errors.Is(err, bucket.ErrNotFound) || rpc.KindOf(err) == rpc.Forbidden {
			ref = nil
		} else if err != nil {
			return st, err
		} else if ref == nil && b.Store.Shared != "" {
			// A fork of the template itself: its manifest is in the bucket alone.
			// Another box's, which the template's key doesn't open, was copied
			// here with the fork; if that was lost, the fork uploads everything.
			data, err := s.Bucket.Get(ctx, b.RefFrom)
			if err != nil {
				return st, err
			}
			if m, err := durable.OpenManifest(*s.Shared, b.RefFrom, data); err == nil {
				m.Reference(true)
				ref = m
			}
		}
	}
	name := ManifestName(b.Store, b.Generation)
	template := strings.HasPrefix(b.Store.Environment, durable.SharedPrefix)
	m := &durable.Manifest{Created: time.Now().UTC(), Files: map[string]*durable.File{},
		Box: &durable.BoxInfo{Image: b.Image, VCPUs: b.VCPUs, MemMiB: b.MemMiB, FCVersion: b.FCVersion, GVisor: b.GVisor, GVisorFeatures: b.GVisorFeatures, GuestToken: b.Token, GuestProto: b.GuestProto, Class: b.Class, Creating: b.Creating, Snapshot: b.Snapshot,
			IdleTimeout: b.Idle.Timeout, CPUThreshold: b.Idle.CPUThreshold, Allow: b.Allow, Egress: b.Egress, Domains: b.Domains}}
	for _, name := range snapshotFiles {
		// A default template is stored for the chunks boxes share with it, never
		// restored: they share its disk and next to none of its memory.
		if template && name != "rootfs.ext4" {
			continue
		}
		f, err := os.Open(filepath.Join(work, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return st, err
		}
		var refFile *durable.File
		if ref != nil {
			refFile = ref.Files[name]
		}
		file, fst, err := uploadFile(ctx, s, k, f, filepath.Join(w.refDir(id), name), refFile)
		f.Close()
		if err != nil {
			return st, fmt.Errorf("upload %s %s: %w", id, name, err)
		}
		m.Files[name] = file
		st[name] = fst
		if len(file.Shared) > 0 {
			m.Shared = b.Store.Shared
		}
	}
	m.Box.Archived = m.Files["mem"] == nil && m.Files["pages.img"] == nil
	err = s.PutManifest(ctx, k, name, m)
	if errors.Is(err, bucket.ErrExists) {
		// Left by a try that wasn't recorded, or by a save this machine lost in a
		// power cut. It may list other chunks than m, or be of other contents, and
		// the box's next uploads build on m.
		err = s.ReplaceManifest(ctx, k, name, m)
	}
	if err != nil {
		return st, err
	}
	// Looked at again now the copy's own manifest holds the chunks: a source
	// removed meanwhile may have had them collected. A worker that reaches the
	// bucket through the lead can't delete, but the lead checked every chunk of
	// the manifest it wrote.
	if ref != nil && b.RefFrom != "" {
		if _, err := s.Bucket.Head(ctx, b.RefFrom); err != nil {
			s.Bucket.Delete(ctx, name)
			return st, fmt.Errorf("upload %s: the box it was copied from went away, so it uploads again: %w", id, err)
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		return st, err
	}
	if err := os.WriteFile(filepath.Join(work, "manifest.json"), data, 0o600); err != nil {
		return st, err
	}
	return st, w.finishUpload(id, work, s.ID, b)
}

func (w *Worker) reference(id string) *durable.Manifest {
	data, err := os.ReadFile(filepath.Join(w.refDir(id), "manifest.json"))
	if err != nil {
		return nil
	}
	ref := &durable.Manifest{}
	if json.Unmarshal(data, ref) != nil {
		return nil
	}
	return ref
}

// prepareUpload reflinks the latest generation into work under the box's lock, so
// the upload reads files nothing changes. It returns nil when there's nothing to do.
// It registers up as the box's upload in flight, and does nothing for a box
// being removed.
func (w *Worker) prepareUpload(id, bucket, work string, up *upload) (*Box, error) {
	unlock, err := w.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil || !b.pending(bucket) {
		return nil, err
	}
	if !w.beginUpload(id, up) {
		return nil, nil
	}
	os.RemoveAll(work)
	if err := cloneDir(w.genDir(id, b.Generation), work); err != nil {
		os.RemoveAll(work)
		w.endUpload(id, up)
		return nil, err
	}
	return b, nil
}

// beginUpload records up as box id's upload in flight, unless the box is being
// removed.
func (w *Worker) beginUpload(id string, up *upload) bool {
	w.uploadMu.Lock()
	defer w.uploadMu.Unlock()
	if w.removing[id] > 0 {
		return false
	}
	if w.uploads == nil {
		w.uploads = map[string]*upload{}
	}
	w.uploads[id] = up
	return true
}

func (w *Worker) endUpload(id string, up *upload) {
	w.uploadMu.Lock()
	if w.uploads[id] == up {
		delete(w.uploads, id)
	}
	w.uploadMu.Unlock()
	close(up.done)
}

// stopUploads keeps box id from starting an upload, and stops and waits for the
// one in flight, so none writes to the bucket once the box is removed: its
// manifest would land after the lead deleted the box's place there. The
// returned func lets uploads start again.
func (w *Worker) stopUploads(id string) func() {
	w.uploadMu.Lock()
	if w.removing == nil {
		w.removing = map[string]int{}
	}
	w.removing[id]++
	up := w.uploads[id]
	w.uploadMu.Unlock()
	if up != nil {
		up.cancel()
		<-up.done
	}
	return func() {
		w.uploadMu.Lock()
		if w.removing[id]--; w.removing[id] <= 0 {
			delete(w.removing, id)
		}
		w.uploadMu.Unlock()
	}
}

// finishUpload makes the uploaded files the new reference, unless the box was
// removed or moved meanwhile.
func (w *Worker) finishUpload(id, work, bucket string, uploaded *Box) error {
	unlock, err := w.lock(id)
	if err != nil {
		return err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return err
	}
	if b.Store == nil || *b.Store != *uploaded.Store || b.Bucket == bucket && b.Uploaded >= uploaded.Generation {
		return nil
	}
	ref := w.refDir(id)
	os.RemoveAll(ref)
	if err := os.Rename(work, ref); err != nil {
		return err
	}
	b.Uploaded, b.RefFrom, b.Bucket = uploaded.Generation, "", bucket
	return w.save(b)
}

// uploadFile stores f, reusing chunks of the reference copy at refPath (whose
// manifest entry is refFile) where its blocks are unchanged.
func uploadFile(ctx context.Context, s *durable.Store, k durable.Key, f *os.File, refPath string, refFile *durable.File) (*durable.File, durable.Stats, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, durable.Stats{}, err
	}
	var refData *os.File
	if refFile != nil {
		if rf, err := os.Open(refPath); err == nil {
			defer rf.Close()
			refData = rf
		} else {
			refFile = nil
		}
	}
	change, err := changes(f, refData)
	if err != nil {
		return nil, durable.Stats{}, err
	}
	return s.PutFile(ctx, k, f, fi.Size(), refFile, change)
}

// Restore creates a box from a manifest in the bucket. It is asleep, ready to wake
// warm, or archived (to cold boot) when the manifest has no memory or was taken on
// another snapshot class.
func (w *Worker) Restore(ctx context.Context, id string, store *Store, gen int, s *durable.Store, k durable.Key) (*Box, error) {
	if !names.Valid(id) {
		return nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", id)
	}
	unlock, err := w.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// There already, from a copy the lead didn't hear had ended.
	if b, err := w.load(id); err == nil && b.Store != nil && b.Store.Prefix == store.Prefix && b.Store.Owner == store.Owner && b.Generation == gen {
		return b, nil
	}
	if err := w.free(id); err != nil {
		return nil, err
	}
	name := ManifestName(store, gen)
	m, err := s.GetManifest(ctx, k, name)
	if err != nil {
		return nil, err
	}
	if m.Box == nil || m.Files["rootfs.ext4"] == nil {
		return nil, fmt.Errorf("%s is not a box backup", name)
	}
	placed := *store
	store, placed.Shared = &placed, m.Shared
	if m.Shared != "" {
		key, ok := s.KeyOf(m.Shared)
		if !ok {
			return nil, fmt.Errorf("no key for the default template %s shares on this worker", id)
		}
		sharing := *s
		sharing.Shared = &key
		s = &sharing
	}
	warm := w.restoresWarm(m.Box)
	tmp := filepath.Join(w.Root, "boxes", restorePrefix+id)
	os.RemoveAll(tmp)
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tmp)
		}
	}()
	work := filepath.Join(tmp, "ref")
	if err := os.MkdirAll(work, 0o755); err != nil {
		return nil, err
	}
	for _, f := range snapshotFiles {
		if m.Files[f] == nil || (!warm && f != "rootfs.ext4") {
			continue
		}
		out, err := os.OpenFile(filepath.Join(work, f), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, err
		}
		err = s.GetFile(ctx, k, m.Files[f], out)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, fmt.Errorf("restore %s: %w", f, err)
		}
	}
	if s.Cache != nil {
		s.Cache.Evict()
	}
	genDir := filepath.Join(tmp, "snapshots", fmt.Sprint(gen))
	if err := cloneDir(work, genDir); err != nil {
		return nil, err
	}
	if err := clone(filepath.Join(work, "rootfs.ext4"), filepath.Join(tmp, "rootfs.ext4")); err != nil {
		return nil, err
	}
	stored := m
	if !warm {
		// The reference must match the files kept: the disk only.
		stored = &durable.Manifest{Format: m.Format, Created: m.Created, Box: m.Box, Shared: m.Shared, Files: map[string]*durable.File{"rootfs.ext4": m.Files["rootfs.ext4"]}}
	}
	data, _ := json.Marshal(stored)
	if err := os.WriteFile(filepath.Join(work, "manifest.json"), data, 0o600); err != nil {
		return nil, err
	}
	b := &Box{ID: id, Image: m.Box.Image, VCPUs: m.Box.VCPUs, MemMiB: m.Box.MemMiB, FCVersion: m.Box.FCVersion, GVisor: m.Box.GVisor, GVisorFeatures: m.Box.GVisorFeatures, Token: m.Box.GuestToken, GuestProto: m.Box.GuestProto, Class: m.Box.Class, Snapshot: m.Box.Snapshot,
		State: Asleep, Generation: gen, Uploaded: gen, Bucket: s.ID, Created: time.Now().UTC(), Store: store,
		Idle: Idle{Timeout: m.Box.IdleTimeout, CPUThreshold: m.Box.CPUThreshold}, Allow: m.Box.Allow, Egress: m.Box.Egress, Domains: m.Box.Domains}
	if !warm {
		b.State = Archived
	}
	// The record is written before the directory takes the box's name, so a
	// stop never leaves a box without one.
	if err := writeRecord(filepath.Join(tmp, "box.json"), b); err != nil {
		return nil, err
	}
	if err := disk.Rename(tmp, w.boxDir(id)); err != nil {
		return nil, err
	}
	ok = true
	return b, nil
}

// Archive drops a sleeping box's memory, keeping its disk: a new generation holding
// only the disk, which the next upload stores so the bucket can drop the memory too.
func (w *Worker) Archive(id string) (*Box, error) {
	unlock, err := w.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	if b.State != Asleep {
		return nil, fmt.Errorf("box %q is %s", id, b.State)
	}
	if err := w.archive(b); err != nil {
		return nil, err
	}
	return b, nil
}

// archive makes a sleeping box's disk a new generation of its own and drops
// the old one with its memory. The caller holds the box's lock.
func (w *Worker) archive(b *Box) error {
	return w.diskOnly(b, 0)
}

// diskOnly records b as archived at a new generation holding only its last one's
// disk, grown to size when that is larger.
func (w *Worker) diskOnly(b *Box, size int64) (err error) {
	prev := b.Generation
	gen, commit, err := w.stage(b.ID, prev+1)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(gen)
			os.RemoveAll(w.genDir(b.ID, prev+1))
		}
	}()
	staged := filepath.Join(gen, "rootfs.ext4")
	if err := clone(filepath.Join(w.genDir(b.ID, prev), "rootfs.ext4"), staged); err != nil {
		return err
	}
	if err := growDisk(staged, size); err != nil {
		return err
	}
	if err := disk.Sync(gen); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	b.State, b.Generation = Archived, prev+1
	if err := w.save(b); err != nil {
		b.Generation = prev
		return err
	}
	if err := settleIn(w.snapshots(b.ID), b.Generation); err != nil {
		log.Printf("%s: drop its memory: %v", b.ID, err)
	}
	return nil
}

// coldWake boots an archived box from its disk. Its processes start fresh.
func (w *Worker) coldWake(ctx context.Context, b *Box) (*Box, error) {
	// Not the live one, as in Wake: a start cut short has written to it.
	if err := resetDisk(filepath.Join(w.genDir(b.ID, b.Generation), "rootfs.ext4"), filepath.Join(w.boxDir(b.ID), "rootfs.ext4")); err != nil {
		return nil, err
	}
	if err := w.coldStart(ctx, b); err != nil {
		b.State, b.PID = Archived, 0
		w.save(b)
		return nil, err
	}
	return b, nil
}

// Resize changes a sleeping box's size. Its memory snapshot no longer fits the VM,
// so it is dropped as in Archive and the next wake is a cold boot. Disks only grow.
func (w *Worker) Resize(id string, vcpus, memMiB int, diskBytes int64) (*Box, error) {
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
		return nil, fmt.Errorf("box %q is %s", id, b.State)
	}
	if diskBytes > 0 {
		fi, err := os.Stat(filepath.Join(w.genDir(id, b.Generation), "rootfs.ext4"))
		if err != nil {
			return nil, err
		}
		if diskBytes < fi.Size() {
			return nil, fmt.Errorf("disks only grow: %s is %d GB", id, fi.Size()>>30)
		}
	}
	if vcpus > 0 {
		b.VCPUs = vcpus
	}
	if memMiB > 0 {
		b.MemMiB = memMiB
	}
	if err := w.diskOnly(b, diskBytes); err != nil {
		return nil, err
	}
	return b, nil
}

// RecordDeath records a box whose VM died, with its disk as it was left (keepDisk).
func (w *Worker) RecordDeath(id string) (*Box, Death, error) {
	// A box being ended didn't die on its own.
	ctx, unlock, err := w.lockVM(context.Background(), id)
	if err != nil {
		return nil, Death{}, err
	}
	defer unlock()
	b, err := w.load(id)
	if err != nil {
		return nil, Death{}, err
	}
	if b.State != Running || w.Alive(b) {
		return nil, Death{}, fmt.Errorf("box %q is %s", id, b.State)
	}
	d, err := w.recordDeath(ctx, b, false)
	return b, d, err
}

// recordDeath is RecordDeath of b, under its lock. asleep has the lead leave it so.
func (w *Worker) recordDeath(ctx context.Context, b *Box, asleep bool) (Death, error) {
	d, since := w.deathOf(b), b.Checkpointed
	w.stop(b)
	for _, path := range []string{w.FCLogPath(b.ID), w.ConsolePath(b.ID)} {
		if tail := strings.TrimSpace(fileTail(path, 1024)); tail != "" {
			d.Last += "\n" + filepath.Base(path) + ": " + tail
		}
	}
	if err := w.keepDisk(ctx, b, &d); err != nil {
		return d, err
	}
	w.reportMu.Lock()
	defer w.reportMu.Unlock()
	w.crashes = append(w.crashes, api.Crash{Box: b.ID, State: b.State, Since: since, How: d.How, Slept: asleep, Kept: d.Kept, Repaired: d.Repaired})
	return d, nil
}

// keepDisk makes the disk that b's VM left when it stopped b's newest snapshot,
// without memory: its files, and its agents' conversations among them, are worth
// more than the programs of an older one. Only a disk past repair isn't kept: b
// goes back to the snapshot it has. The check is of a copy, so however it ends
// the disk itself is as it was, and any other trouble is an error to try again.
func (w *Worker) keepDisk(ctx context.Context, b *Box, d *Death) error {
	if err := w.unmountDisk(b.ID); err != nil {
		return err
	}
	live := filepath.Join(w.boxDir(b.ID), "rootfs.ext4")
	if _, err := os.Stat(live); errors.Is(err, os.ErrNotExist) {
		return w.rollBackStopped(b)
	}
	w.adopt(b)
	gen, commit, err := w.stage(b.ID, b.Generation+1)
	if err != nil {
		return err
	}
	disk := filepath.Join(gen, "rootfs.ext4")
	if err := clone(live, disk); err != nil {
		return err
	}
	d.Repaired, err = w.repairDisk(ctx, b.ID, disk)
	if errors.Is(err, errRuined) {
		log.Printf("%s: its disk can't be used as it was left: %v", b.ID, err)
		os.RemoveAll(gen)
		return w.rollBackStopped(b)
	} else if err != nil {
		return err
	}
	if err := w.markUnsynced(gen); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	if b.Slot != 0 {
		w.teardown(slot(b.Slot))
	}
	b.State, b.Generation, b.Checkpointed = Archived, b.Generation+1, time.Now().UTC()
	b.Slot, b.PID, b.BaseMem, b.Fresh = 0, 0, "", false
	if err := w.save(b); err != nil {
		return err
	}
	d.Kept = true
	w.settle(b)
	return nil
}

type Death struct {
	OutOfMemory bool   // the kernel killed it when memory ran out
	How         string // in a few words
	Last        string // the last lines of its logs
	Kept        bool   // its files are as they were left
	Repaired    bool   // but for what e2fsck couldn't save of a damaged disk
}

// deathOf reads how b's VM ended, before what it left is cleared away.
func (w *Worker) deathOf(b *Box) Death {
	cgroup := w.fcCgroup(b.ID)
	if b.GVisor != "" {
		cgroup = filepath.Join("/sys/fs/cgroup", w.cgroupPath(b.ID))
	}
	events, _ := os.ReadFile(filepath.Join(cgroup, "memory.events"))
	for line := range strings.Lines(string(events)) {
		if n, ok := strings.CutPrefix(line, "oom_kill "); ok && strings.TrimSpace(n) != "0" {
			return Death{OutOfMemory: true, How: "out of memory"}
		}
	}
	// Known only to the hutchd that started it.
	if how, ok := w.exits.Load(b.PID); ok {
		return Death{How: how.(string)}
	}
	return Death{How: "for an unknown reason"}
}

// rollBackStopped tears down a stopped box's network slot and resets it to its
// newest snapshot (asleep/archived), or marks it failed if none exists or rollback fails.
func (w *Worker) rollBackStopped(b *Box) error {
	// A save may have been written completely and not recorded.
	if b.State == Running {
		w.adopt(b)
	}
	if b.Slot != 0 {
		w.teardown(slot(b.Slot))
	}
	b.Slot, b.PID, b.BaseMem = 0, 0, ""
	gen := w.genDir(b.ID, b.Generation)
	disk := filepath.Join(gen, "rootfs.ext4")
	if _, err := os.Stat(disk); b.Generation == 0 || err != nil {
		b.State = Failed
		return w.save(b)
	}
	b.State = Archived
	if hasMemory(gen) {
		b.State = Asleep
	}
	if err := w.save(b); err != nil {
		return err
	}
	// To free what it has no more use for: a wake does this again.
	if err := resetDisk(disk, filepath.Join(w.boxDir(b.ID), "rootfs.ext4")); err != nil {
		log.Printf("%s: %v", b.ID, err)
	}
	return nil
}

// hasMemory reports whether the snapshot in gen holds more than the disk.
func hasMemory(gen string) bool {
	for _, mem := range []string{"mem", "pages.img"} {
		if _, err := os.Stat(filepath.Join(gen, mem)); err == nil {
			return true
		}
	}
	return false
}
