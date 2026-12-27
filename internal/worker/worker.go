//go:build linux

package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/disk"
	"github.com/mouizahmed/hutch/internal/firecracker"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Worker manages boxes under Root (an XFS volume with reflink):
//
//	firecracker/<version>/{firecracker,jailer}
//	kernel/vmlinux                                          Firecracker guest kernel
//	images/<name>/{rootfs.ext4,image.json}                 built by package image
//	boxes/<id>/{box.json,rootfs.ext4,base.mem,console.log,console.in,firecracker.log}
//	boxes/<id>/snapshots/<gen>/{rootfs.ext4,vmstate,mem}   latest snapshot (disk reflinked)
//	boxes/<id>/ref/{rootfs.ext4,vmstate,mem,manifest.json}  what the bucket last stored
//	cache/chunks/                                          downloaded chunks, LRU
//	jail/firecracker/<id>/root/   jailer chroot while the box runs
type Worker struct {
	Root      string
	FCVersion string
	// GVisor is the gVisor version boxes run in on a machine without /dev/kvm; it is
	// empty where boxes are Firecracker VMs. The backend follows the host.
	GVisor string
	// Keys serves each running box's HTTPS_PROXY in its network; nil serves none.
	Keys interface {
		Open(box, ns string, allow []string, egress ...keys.EgressPolicy) error
		Close(ns string)
	}
	vendor string
	// fake replaces the runtime a box would use, in tests.
	fake boxRuntime
	// netns is where the machine's network namespaces are named; empty leaves
	// them alone.
	netns string

	// diskPaused is the boxes PauseForDisk froze, by id.
	diskPaused sync.Map
	// opsMu guards ops, the operations talking to each box's VM, and ending, the
	// boxes being ended (lockVM, end).
	opsMu  sync.Mutex
	ops    map[string]map[*operation]bool
	ending map[string]int
	// exits is how the VMs this hutchd started ended, by process ID (deathOf).
	exits sync.Map
	// repairs is how often e2fsck failed on a dead box's disk, by id.
	repairs sync.Map

	// reportMu guards what waits for the agent's next report: coldWakes are
	// refused-snapshot fallbacks, and crashes what Crashes returns.
	reportMu  sync.Mutex
	coldWakes []api.ColdWake
	crashes   []api.Crash

	// uploadMu guards uploads, the uploads in flight by box, and removing, the
	// boxes being removed, which start none.
	uploadMu sync.Mutex
	uploads  map[string]*upload
	removing map[string]int
}

// upload is one box's upload in flight: cancel stops it, and done is closed
// once it has returned.
type upload struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// State is api.BoxState; a worker never records BoxCrashed.
type State = api.BoxState

const (
	Running  = api.BoxRunning
	Asleep   = api.BoxAsleep
	Archived = api.BoxArchived
	Failed   = api.BoxFailed
)

type Box struct {
	ID         string    `json:"id"`
	Image      string    `json:"image"`
	VCPUs      int       `json:"vcpus"`
	MemMiB     int       `json:"mem_mib"`
	State      State     `json:"state"`
	Slot       int       `json:"slot,omitempty"`
	PID        int       `json:"pid,omitempty"`
	Generation int       `json:"generation"`
	FCVersion  string    `json:"fc_version"`
	Class      string    `json:"machine_class"`
	Created    time.Time `json:"created"`
	// BaseMem is the memory file the running VM was restored from (empty after a cold
	// boot); the next diff snapshot is applied on top of a copy of it.
	BaseMem string `json:"base_mem,omitempty"`
	// Fresh is a VM that booted and hasn't been saved since, not even in part: what
	// it wrote since it booted is all of its memory.
	Fresh bool `json:"fresh,omitempty"`
	Idle  Idle `json:"idle"`
	// Allow lists private targets (host:port) the box may reach despite the blocked ranges.
	Allow []string `json:"allow,omitempty"`
	// Domains are the DNS names Egress allowlist mode lets through.
	Egress  keys.EgressMode `json:"egress,omitempty"`
	Domains []string        `json:"domains,omitempty"`
	// Store says where the box's snapshots go in the bucket; nil for boxes never stored.
	Store *Store `json:"store,omitempty"`
	// GVisor is the gVisor version a gVisor box runs (FCVersion is empty then).
	GVisor string `json:"gvisor,omitempty"`
	// GVisorFeatures bounds the CPU features exposed to this snapshot. A shared
	// vendor/runtime class alone cannot establish cross-machine compatibility.
	GVisorFeatures []string `json:"gvisor_features,omitempty"`
	// Token is what hutchd presents to a gVisor box's hutch-guest. It lives in the
	// box's memory, so it goes wherever the box goes: forks, the bucket, a new machine.
	Token string `json:"token,omitempty"`
	// GuestProto is the guest protocol of the hutch-guest in the box's memory, as
	// it said at its last start; 0 when unknown (boxes from before it was kept).
	// Like Token, it goes wherever the box's snapshot goes.
	GuestProto int `json:"guest_proto,omitempty"`
	// Started is new at each start, and saved with the address it was given
	// (sameStart).
	Started int64 `json:"started,omitempty"`
	// StaleGuest is set on the box Fork returns when it cold booted because its
	// source's snapshot held an older guest; never saved.
	StaleGuest bool `json:"-"`
	// Snapshot is a copy of a box, kept to start others from and never started.
	Snapshot bool `json:"snapshot,omitempty"`
	// Size is set on the box Snapshot returns: the disk it takes; never saved.
	Size int64 `json:"-"`
	// Uploaded is the generation the bucket last stored.
	Uploaded int `json:"uploaded,omitempty"`
	// RefFrom is the manifest a copy's upload reference was taken from, its
	// source's, until the copy has uploaded one of its own.
	RefFrom string `json:"ref_from,omitempty"`
	// Checkpointed is when the box's state was last captured: a snapshot, or the start
	// from one.
	Checkpointed time.Time `json:"checkpointed,omitzero"`
	// Creating, until the lead says the box's create has ended: it isn't put to
	// sleep for being idle, or saved now and then.
	Creating bool `json:"creating,omitempty"`
	// Problem is why a box failed whose record couldn't be read, and what can be
	// done.
	Problem string `json:"problem,omitempty"`
	// Rev orders what this machine says about the box (stamp).
	Rev int64 `json:"rev,omitempty"`
}

// Store places a box's snapshots in the bucket: manifests <Prefix>/<Owner>-<generation>
// (durable.ManifestName), encrypted with Environment's key.
type Store struct {
	Environment string `json:"project"` // the name saved boxes have it under
	Prefix      string `json:"prefix"`
	Owner       string `json:"owner,omitempty"`
	// Shared is the namespace of the default template the box's snapshots share
	// chunks with, "" for none.
	Shared string `json:"shared,omitempty"`
}

// Idle is a box's idle policy; zero values mean the defaults.
type Idle struct {
	Timeout      time.Duration `json:"timeout,omitempty"`
	CPUThreshold float64       `json:"cpu_threshold,omitempty"`
}

// ForReset is a worker to clear root with: it needs no box runtime but those of the
// boxes there, and changes nothing else on the host.
func ForReset(root string) *Worker { return &Worker{Root: root, netns: netnsDir} }

func New(root, fcVersion string) (*Worker, error) {
	vendor, err := firecracker.CPUVendor()
	if err != nil {
		return nil, err
	}
	w := &Worker{Root: root, FCVersion: fcVersion, vendor: vendor, netns: netnsDir}
	if NoBoxes(root) {
		// A machine that only coordinates has no box runtime to find.
		w.FCVersion = ""
	} else if _, err := os.Stat("/dev/kvm"); err == nil {
		for _, f := range []string{"firecracker", "jailer"} {
			if _, err := os.Stat(w.fcBin("", f)); err != nil {
				return nil, fmt.Errorf("firecracker %s not installed: %w", fcVersion, err)
			}
		}
	} else {
		v := w.gvisorVersions()
		if len(v) == 0 {
			return nil, errors.New("no /dev/kvm, and gVisor isn't installed: run hutch setup again")
		}
		w.FCVersion, w.GVisor = "", v[len(v)-1]
	}
	if err := hostNAT(); err != nil {
		return nil, fmt.Errorf("host NAT: %w", err)
	}
	return w, os.MkdirAll(filepath.Join(root, "boxes"), 0o755)
}

// Class is the snapshot class new boxes get: the newest Firecracker's or gVisor's.
func (w *Worker) Class() string {
	if w.GVisor != "" {
		return gvisorClass(w.vendor, w.GVisor)
	}
	return firecracker.MachineClass(w.vendor, w.FCVersion)
}

// Classes lists candidate runtime families, one per installed version kept side
// by side. Imported gVisor snapshots also require compatible CPU features.
func (w *Worker) Classes() []string {
	var out []string
	if w.GVisor != "" {
		for _, v := range w.gvisorVersions() {
			out = append(out, gvisorClass(w.vendor, v))
		}
		return out
	}
	for _, v := range w.versions() {
		out = append(out, firecracker.MachineClass(w.vendor, v))
	}
	return out
}

// versions lists the installed Firecracker versions.
func (w *Worker) versions() []string {
	entries, _ := os.ReadDir(filepath.Join(w.Root, "firecracker"))
	var out []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(w.Root, "firecracker", e.Name(), "firecracker")); err == nil {
			out = append(out, e.Name())
		}
	}
	return out
}

// warm checks the runtime family. Imports also check the manifest's CPU features.
func (w *Worker) warm(c string) bool { return slices.Contains(w.Classes(), c) }

// fcBin is a Firecracker binary of a version ("" for the newest).
func (w *Worker) fcBin(version, name string) string {
	if version == "" {
		version = w.FCVersion
	}
	return filepath.Join(w.Root, "firecracker", version, name)
}
func (w *Worker) imageDir(name string) string { return filepath.Join(w.Root, "images", name) }
func (w *Worker) kernelPath() string          { return filepath.Join(w.Root, "kernel", "vmlinux") }
func (w *Worker) boxDir(id string) string     { return filepath.Join(w.Root, "boxes", id) }
func (w *Worker) jailRoot(id string) string {
	return filepath.Join(w.Root, "jail", "firecracker", JailID(id), "root")
}

// JailID names a box's jail, its cgroup and its Firecracker process. A jail's
// sockets are dialed by their whole path, which a Unix socket limits to 107
// bytes, so a long box name is shortened there; the capital keeps the result
// apart from every box name.
func JailID(id string) string {
	if len(id) <= 32 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("J%s-%X", id[:14], sum[:8])
}
func (w *Worker) genDir(id string, gen int) string {
	return filepath.Join(w.snapshots(id), fmt.Sprint(gen))
}

func (w *Worker) ConsolePath(id string) string   { return filepath.Join(w.boxDir(id), "console.log") }
func (w *Worker) FCLogPath(id string) string     { return filepath.Join(w.boxDir(id), "firecracker.log") }
func (w *Worker) consoleInPath(id string) string { return filepath.Join(w.boxDir(id), "console.in") }

func (w *Worker) Get(id string) (*Box, error) { return w.load(id) }

func (w *Worker) load(id string) (*Box, error) {
	if !names.Valid(id) {
		return nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", id)
	}
	b, err := readRecord(filepath.Join(w.boxDir(id), "box.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, rpc.Errorf(rpc.NotFound, "no box %q", id)
	}
	return b, err
}

func readRecord(path string) (*Box, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var box Box
	if err := json.Unmarshal(data, &box); err != nil {
		return nil, fmt.Errorf("%w: %w", errUnreadable, err)
	}
	return &box, nil
}

var errUnreadable = errors.New("its record can't be read")

// stamp raises Rev for a record about to be written, past that of a box removed
// under the same name too, so the lead can drop what was said before it.
func (b *Box) stamp() { b.Rev = max(b.Rev+1, time.Now().UnixNano()) }

func (w *Worker) save(b *Box) error {
	return writeRecord(filepath.Join(w.boxDir(b.ID), "box.json"), b)
}

func writeRecord(path string, b *Box) error {
	b.stamp()
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	// The record holds the token to the box: no other user of the machine reads it.
	return disk.Write(path, append(data, '\n'), 0o600)
}

// lock serializes operations on one box (or on slot allocation, with id "").
func (w *Worker) lock(id string) (func(), error) {
	return w.lockBox(id, syscall.LOCK_EX)
}

// lockBox returns what lets go of the lock, and removes its file when there is no
// such box: what asks for one just after its removal makes the file again.
func (w *Worker) lockBox(id string, how int) (func(), error) {
	name := filepath.Join(w.Root, "boxes", ".slots.lock")
	if id != "" {
		if !names.Valid(id) {
			return nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", id)
		}
		name = filepath.Join(w.Root, "boxes", "."+id+".lock")
	}
	for {
		f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(f.Fd()), how); err != nil {
			f.Close()
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return nil, err
		}
		fdInfo, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		pathInfo, err := os.Stat(name)
		if err != nil {
			f.Close()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if !os.SameFile(fdInfo, pathInfo) {
			f.Close()
			continue
		}
		return func() {
			defer f.Close()
			if _, err := os.Stat(w.boxDir(id)); id == "" || !errors.Is(err, os.ErrNotExist) {
				return
			}
			// Still this file: another would be someone else's lock.
			if now, err := os.Stat(name); err == nil && os.SameFile(fdInfo, now) {
				os.Remove(name)
			}
		}, nil
	}
}

func (w *Worker) List() ([]*Box, error) {
	entries, err := os.ReadDir(filepath.Join(w.Root, "boxes"))
	if err != nil {
		return nil, err
	}
	var boxes []*Box
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := w.load(e.Name())
		if err != nil {
			continue
		}
		boxes = append(boxes, b)
	}
	sort.Slice(boxes, func(i, j int) bool { return boxes[i].Created.Before(boxes[j].Created) })
	return boxes, nil
}

// newNetwork picks a free slot and creates its netns under the lock, so concurrent
// starts can't pick the same slot.
func (w *Worker) newNetwork(id string, allow []string, egress keys.EgressPolicy) (slot, error) {
	unlock, err := w.lock("")
	if err != nil {
		return 0, err
	}
	defer unlock()
	used, err := w.heldSlots()
	if err != nil {
		return 0, err
	}
	for s := 1; s <= maxSlot; s++ {
		if !used[s] {
			if _, err := os.Stat(slot(s).netnsPath()); err == nil {
				continue
			}
			if err := slot(s).setup(slot(s).uid(), allow, egress.Mode, w.GVisor != ""); err != nil {
				return 0, err
			}
			if w.Keys != nil {
				if err := w.Keys.Open(id, slot(s).netnsPath(), allow, egress); err != nil {
					slot(s).teardown()
					return 0, err
				}
			}
			return slot(s), nil
		}
	}
	return 0, errors.New("no free network slots")
}

// heldSlots is the slots that boxes' records name, those of boxes being deleted
// included: their networks are still being torn down.
func (w *Worker) heldSlots() (map[int]bool, error) {
	entries, err := os.ReadDir(filepath.Join(w.Root, "boxes"))
	if err != nil {
		return nil, err
	}
	held := map[int]bool{}
	for _, e := range entries {
		if b, err := readRecord(filepath.Join(w.Root, "boxes", e.Name(), "box.json")); err == nil && b.Slot != 0 {
			held[b.Slot] = true
		}
	}
	return held, nil
}

// teardown removes a slot's network and the box's proxy in it.
func (w *Worker) teardown(s slot) {
	if w.Keys != nil {
		w.Keys.Close(s.netnsPath())
	}
	s.teardown()
}

// OpenKeys serves the proxy of every box running now, as after hutchd restarts.
func (w *Worker) OpenKeys() {
	boxes, err := w.List()
	if err != nil || w.Keys == nil {
		return
	}
	for _, b := range boxes {
		if b.State == Running && b.Slot != 0 && w.Alive(b) {
			if err := w.Keys.Open(b.ID, slot(b.Slot).netnsPath(), b.Allow, keys.EgressPolicy{Mode: b.Egress, Domains: b.Domains}); err != nil {
				log.Print(err)
			}
		}
	}
}

// uid is the unprivileged user a box's Firecracker runs as. It is above the ids
// useradd gives users as subordinates, whose holder could otherwise signal it.
func (s slot) uid() int { return 0x48540000 + int(s) }

// NoBoxes reports whether this machine only coordinates: hutch setup
// --no-boxes marks it, and it runs no boxes (machine.run_boxes = false).
func NoBoxes(root string) bool {
	_, err := os.Stat(filepath.Join(root, "no-boxes"))
	return err == nil
}
