package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// boxRuntime is what runs a box: a Firecracker microVM on a machine with KVM, or a
// gVisor sandbox. A box keeps the one it was made on until a cold boot.
type boxRuntime interface {
	// coldStart boots b from its disk alone.
	coldStart(ctx context.Context, b *Box) error
	// linkBase links a snapshot generation's memory into a fork's directory,
	// as the base the fork starts from.
	linkBase(b *Box, gen, dir string) error
	// startFork starts a fork from the base linkBase left.
	startFork(ctx context.Context, b *Box) error
	// wake starts b from its snapshot generation gen.
	wake(ctx context.Context, b *Box, gen string) error
	// snapshot writes b's next generation. Without leaveRunning, b is left
	// paused for its caller to stop. The caller saves b, then calls settle.
	snapshot(ctx context.Context, b *Box, leaveRunning bool) error
	// resume runs b again after a pause a stopped hutchd left behind.
	resume(ctx context.Context, b *Box)
	// pause freezes b's guest, so it writes nothing more to its disk.
	pause(ctx context.Context, b *Box) error
	// paused reports whether b's guest is frozen.
	paused(ctx context.Context, b *Box) bool
	stop(b *Box)
	// kill ends b's processes, and nothing more of it.
	kill(b *Box)
	// owns reports whether b.PID is b's VM or sandbox still: the number alone
	// may have been used again.
	owns(b *Box) bool
	guest(b *Box) *guestproto.Client
	cpuTime(b *Box) (time.Duration, error)
	memUse(b *Box) (int, error)
	reclaim(ctx context.Context, b *Box, headroomMiB int) (int, error)
	release(ctx context.Context, b *Box) error
}

func (w *Worker) runtime(b *Box) boxRuntime {
	if w.fake != nil {
		return w.fake
	}
	if b.GVisor != "" {
		return sandbox{w}
	}
	return microVM{w}
}

func (w *Worker) guest(b *Box) *guestproto.Client {
	c := w.runtime(b).guest(b)
	c.Saved = w.savedPath(b.ID)
	c.Check = w.sameStart(b)
	return c
}

// sameStart checks that b's address or socket still leads to the box as it was
// read. A box's record holds its network slot from before a start until its
// network is gone, so no other box has its address meanwhile: a connection made
// while the record shows the same start went to that start.
func (w *Worker) sameStart(b *Box) func() error {
	id, created, started := b.ID, b.Created, b.Started
	return func() error {
		now, err := w.load(id)
		switch {
		case err != nil:
			return err
		case !now.Created.Equal(created):
			return removedError(id)
		case now.State != Running:
			return NotRunningError{ID: id, State: now.State}
		case now.Started != started:
			return rpc.Errorf(rpc.Conflict, "box %q was restarted while being reached; try again", id)
		}
		return nil
	}
}

// removedError: the box asked for is gone, though another may have its name.
func removedError(id string) error {
	return rpc.Errorf(rpc.NotFound, "no box %q: it was removed", id)
}

func (w *Worker) savedPath(id string) string   { return filepath.Join(w.boxDir(id), "saved") }
func (w *Worker) stoppedPath(id string) string { return filepath.Join(w.boxDir(id), "stopped") }

// tcpGuest is a box's hutch-guest over TCP, through the address DNATed to it.
func tcpGuest(b *Box) *guestproto.Client {
	return &guestproto.Client{Addr: net.JoinHostPort(b.ReachIP(), fmt.Sprint(guestproto.Port)), Token: b.Token}
}

// portGuest reaches a box's ports. A save pauses the box but keeps its memory and
// the network in front of it, so a TCP connection lives through one: only a stop
// ends it.
func (w *Worker) portGuest(b *Box) *guestproto.Client {
	c := tcpGuest(b)
	c.Saved, c.Check = w.stoppedPath(b.ID), w.sameStart(b)
	return c
}

// saved ends the vsock connections to a box's guest, which a save has ended on
// the guest's side only.
func (w *Worker) saved(id string) { w.rewrite(id, w.savedPath(id)) }

// rewrite ends the connections that watch path.
func (w *Worker) rewrite(id, path string) {
	if err := os.WriteFile(path, nil, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("%s: end the connections to it: %v", id, err)
	}
}

// disconnect ends every connection to a box's guest. A start does it too, though
// there are none: a connection that found no file to watch can't tell a deleted
// box, whose files are gone, from its own.
func (w *Worker) disconnect(id string) {
	w.saved(id)
	w.rewrite(id, w.stoppedPath(id))
}

// stop ends a box's VM or sandbox.
func (w *Worker) stop(b *Box) {
	w.diskPaused.Delete(b.ID)
	w.disconnect(b.ID)
	w.runtime(b).stop(b)
}

// CPUTime returns the total CPU time a running box has used.
func (w *Worker) CPUTime(b *Box) (time.Duration, error) { return w.runtime(b).cpuTime(b) }

// MemUse returns the host memory a running box holds, in MiB.
func (w *Worker) MemUse(b *Box) (int, error) { return w.runtime(b).memUse(b) }

// Reclaim takes the memory a running box's guest doesn't need, keeping
// headroom free, and returns the MiB taken. Release gives it all back.
func (w *Worker) Reclaim(ctx context.Context, b *Box, headroomMiB int) (int, error) {
	return w.runtime(b).reclaim(ctx, b, headroomMiB)
}

func (w *Worker) Release(ctx context.Context, b *Box) error { return w.runtime(b).release(ctx, b) }

// restoreGuestTimeout is how long a restored box's hutch-guest has to answer
// Hello and finish Restore (including ssh-keygen on a cold disk). A 4 GB host
// with a cold page cache can take >6 s (HUTCH-213).
const restoreGuestTimeout = 30 * time.Second

// microVM runs boxes as Firecracker microVMs.
type microVM struct{ w *Worker }

func (r microVM) coldStart(ctx context.Context, b *Box) error {
	w := r.w
	b.Fresh = true
	return r.start(ctx, b, map[string]string{
		jailKernel: w.kernelPath(),
		jailRootfs: filepath.Join(w.boxDir(b.ID), "rootfs.ext4"),
	}, func(m *vm) error { return m.coldBoot(ctx, w.vendor) }, 60*time.Second)
}

// start starts Firecracker in a jail with links to the box's files, and runs boot
// (cold boot or restore) in it.
func (r microVM) start(ctx context.Context, b *Box, links map[string]string, boot func(*vm) error, guestTimeout time.Duration) error {
	return r.w.start(ctx, b, guestTimeout, func(s slot) error {
		m, err := r.w.startJailer(ctx, b, s, links)
		if err != nil {
			return err
		}
		return boot(m)
	})
}

func (r microVM) linkBase(b *Box, gen, dir string) error {
	if err := os.Link(filepath.Join(gen, "mem"), filepath.Join(dir, "base.mem")); err != nil {
		return err
	}
	if err := os.Link(filepath.Join(gen, "vmstate"), filepath.Join(dir, "base.vmstate")); err != nil {
		return err
	}
	b.BaseMem = filepath.Join(dir, "base.mem")
	return nil
}

func (r microVM) startFork(ctx context.Context, b *Box) error {
	return r.restore(ctx, b, filepath.Join(r.w.boxDir(b.ID), "base.vmstate"))
}

func (r microVM) wake(ctx context.Context, b *Box, gen string) error {
	b.BaseMem = filepath.Join(gen, "mem")
	return r.restore(ctx, b, filepath.Join(gen, "vmstate"))
}

// restore starts b from the VM state at state, with b.BaseMem its memory.
// Nothing reads that file ahead: the VM loads the pages it touches, so a wake
// costs the disk what the box uses, not its size (HUTCH-339).
func (r microVM) restore(ctx context.Context, b *Box, state string) error {
	return r.start(ctx, b, map[string]string{
		jailRootfs: filepath.Join(r.w.boxDir(b.ID), "rootfs.ext4"),
		jailState:  state,
		jailMem:    b.BaseMem,
	}, func(m *vm) error { return m.restore(ctx) }, restoreGuestTimeout)
}

func (r microVM) snapshot(ctx context.Context, b *Box, leaveRunning bool) error {
	m := r.w.running(b)
	if err := r.w.snapshotGen(ctx, b, m); err != nil || !leaveRunning {
		return err
	}
	if err := m.resume(ctx); err != nil {
		return fmt.Errorf("resume after checkpoint: %w", err)
	}
	r.w.saved(b.ID)
	// The next diff is relative to this snapshot.
	b.BaseMem = filepath.Join(r.w.genDir(b.ID, b.Generation), "mem")
	return nil
}

func (r microVM) resume(ctx context.Context, b *Box) { r.w.running(b).api.Resume(ctx) }
func (r microVM) pause(ctx context.Context, b *Box) error {
	return r.w.running(b).api.Pause(ctx)
}
func (r microVM) paused(ctx context.Context, b *Box) bool {
	paused, err := r.w.running(b).api.Paused(ctx)
	return err == nil && paused
}
func (r microVM) stop(b *Box) { r.w.killFirecracker(b) }
func (r microVM) kill(b *Box) {
	killProcesses(r.w.fcCgroup(b.ID), b.PID, b.PID > 0 && isVM(b.PID, b.ID))
}
func (r microVM) owns(b *Box) bool { return isVM(b.PID, b.ID) }

// guest is the box's hutch-guest over vsock.
func (r microVM) guest(b *Box) *guestproto.Client {
	return &guestproto.Client{UDSPath: r.w.vsockPath(b.ID)}
}

// cpuTime is the Firecracker process's.
func (r microVM) cpuTime(b *Box) (time.Duration, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", b.PID))
	if err != nil {
		return 0, err
	}
	// Fields after the parenthesized command name; utime and stime are fields 14 and 15.
	s := string(data)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 13 {
		return 0, fmt.Errorf("short /proc/%d/stat", b.PID)
	}
	utime, _ := strconv.ParseInt(f[11], 10, 64)
	stime, _ := strconv.ParseInt(f[12], 10, 64)
	return time.Duration(utime+stime) * time.Second / 100, nil
}

// memUse is the VM's proportional share, so pages it shares with its template
// or other forks count once across them.
func (r microVM) memUse(b *Box) (int, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/smaps_rollup", b.PID))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "Pss:"); ok {
			kb, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(rest), " kB"))
			return kb / 1024, err
		}
	}
	return 0, fmt.Errorf("no Pss for box %s", b.ID)
}

// reclaim inflates the VM's balloon.
func (r microVM) reclaim(ctx context.Context, b *Box, headroomMiB int) (int, error) {
	c := r.w.running(b).api
	st, err := c.BalloonStats(ctx)
	if err != nil {
		return 0, err
	}
	take := st.ActualMiB + int(st.Available>>20) - headroomMiB
	if take <= st.ActualMiB {
		return 0, nil
	}
	return take - st.ActualMiB, c.SetBalloon(ctx, take)
}

func (r microVM) release(ctx context.Context, b *Box) error {
	return r.w.running(b).api.SetBalloon(ctx, 0)
}

// sandbox runs boxes as gVisor sandboxes.
type sandbox struct{ w *Worker }

func (r sandbox) coldStart(ctx context.Context, b *Box) error {
	if features, err := r.w.gvisorCPUFeatures(b.GVisor); err == nil {
		b.GVisorFeatures = features
	} else {
		log.Printf("%s: boots without CPU features, so its saves restore cold on other machines: %v", b.ID, err)
	}
	if b.Token == "" {
		b.Token = newToken()
	}
	return r.w.startSandbox(ctx, b, "", 60*time.Second)
}

// linkBase links the checkpoint a fork restores from; its pages load lazily,
// so it stays until the fork's first sleep.
func (r sandbox) linkBase(_ *Box, gen, dir string) error {
	if err := os.Mkdir(filepath.Join(dir, "base"), 0o755); err != nil {
		return err
	}
	for _, f := range checkpointFiles {
		if err := os.Link(filepath.Join(gen, f), filepath.Join(dir, "base", f)); err != nil {
			return err
		}
	}
	return nil
}

func (r sandbox) startFork(ctx context.Context, b *Box) error {
	return r.w.startSandbox(ctx, b, filepath.Join(r.w.boxDir(b.ID), "base"), restoreGuestTimeout)
}

func (r sandbox) wake(ctx context.Context, b *Box, gen string) error {
	return r.w.startSandbox(ctx, b, gen, restoreGuestTimeout)
}

func (r sandbox) snapshot(ctx context.Context, b *Box, leaveRunning bool) error {
	return r.w.snapshotSandbox(ctx, b, leaveRunning)
}

func (r sandbox) resume(ctx context.Context, b *Box) {
	r.w.leaveSaveCgroup(b) // where a stopped hutchd left it
	r.w.runscBox(ctx, b, "resume")
}
func (r sandbox) pause(_ context.Context, b *Box) error {
	return r.w.runscBox(context.Background(), b, "pause")
}
func (r sandbox) paused(ctx context.Context, b *Box) bool {
	st, err := r.w.sandboxState(ctx, b)
	return err == nil && st.Status == "paused"
}
func (r sandbox) stop(b *Box) { r.w.killSandbox(b) }
func (r sandbox) kill(b *Box) {
	killProcesses(filepath.Join("/sys/fs/cgroup", r.w.cgroupPath(b.ID)), b.PID, b.PID > 0 && r.owns(b))
}
func (r sandbox) owns(b *Box) bool { return slices.Contains(cmdline(b.PID), sandboxID(b.ID)) }

// guest is the box's hutch-guest over TCP with the machine's token, through
// the address DNATed to it.
func (r sandbox) guest(b *Box) *guestproto.Client { return tcpGuest(b) }

// cpuTime is the sandbox cgroup's.
func (r sandbox) cpuTime(b *Box) (time.Duration, error) {
	us, err := r.w.cgroupStat(b, "cpu.stat", "usage_usec")
	return time.Duration(us) * time.Microsecond, err
}

func (r sandbox) memUse(b *Box) (int, error) {
	n, err := r.w.cgroupStat(b, "memory.current", "")
	return int(n >> 20), err
}

// reclaim takes nothing: gVisor hands freed memory back to the host itself.
func (r sandbox) reclaim(context.Context, *Box, int) (int, error) { return 0, nil }
func (r sandbox) release(context.Context, *Box) error             { return nil }
