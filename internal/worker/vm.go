//go:build linux

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/firecracker"
)

// Paths inside every jail. Snapshots record these, so any box can restore any snapshot.
const (
	jailKernel = "/vmlinux"
	jailRootfs = "/rootfs.ext4"
	jailVsock  = "/v.sock"
	jailAPI    = "/run/firecracker.socket"
	jailState  = "/vmstate"
	jailMem    = "/mem"
	jailSnap   = "/snapshot"
	jailLog    = "/firecracker.log"
)

// vmmOverheadMiB is what a Firecracker process needs beyond its guest's memory.
const vmmOverheadMiB = 256

type vm struct {
	w    *Worker
	box  *Box
	slot slot
	jail string
	api  *firecracker.Client
}

func (w *Worker) vsockPath(id string) string   { return filepath.Join(w.jailRoot(id), jailVsock) }
func (w *Worker) jailAPIPath(id string) string { return filepath.Join(w.jailRoot(id), jailAPI) }

// startJailer prepares the chroot with hard links to the box's files and starts
// Firecracker in it, detached. The serial console goes to console.log and reads
// input from the console.in FIFO; Firecracker's own log goes to firecracker.log.
func (w *Worker) startJailer(ctx context.Context, b *Box, s slot, links map[string]string) (*vm, error) {
	jail := w.jailRoot(b.ID)
	w.saveFCLog(b.ID)
	os.RemoveAll(filepath.Dir(jail))
	uid := s.uid()
	for _, d := range []string{jail, filepath.Join(jail, "run"), filepath.Join(jail, jailSnap)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
		if err := os.Chown(d, uid, uid); err != nil {
			return nil, err
		}
	}
	for inJail, src := range links {
		if err := os.Link(src, filepath.Join(jail, inJail)); err != nil {
			return nil, fmt.Errorf("link %s into jail: %w", src, err)
		}
	}
	if err := os.Chown(filepath.Join(w.boxDir(b.ID), "rootfs.ext4"), uid, uid); err != nil {
		return nil, err
	}
	fcLog, err := os.OpenFile(filepath.Join(jail, jailLog), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	fcLog.Close()
	if err := os.Chown(filepath.Join(jail, jailLog), uid, uid); err != nil {
		return nil, err
	}

	// Opened read-write so Firecracker never sees end of file between writers.
	in := w.consoleInPath(b.ID)
	os.Remove(in)
	if err := unix.Mkfifo(in, 0o600); err != nil {
		return nil, err
	}
	stdin, err := os.OpenFile(in, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer stdin.Close()

	console, err := os.OpenFile(w.ConsolePath(b.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer console.Close()
	fmt.Fprintf(console, "\n--- hutchd: starting %s at %s ---\n", b.ID, time.Now().UTC().Format(time.RFC3339))

	cmd := exec.Command(w.fcBin(b.FCVersion, "jailer"),
		"--id", JailID(b.ID),
		"--exec-file", w.fcBin(b.FCVersion, "firecracker"),
		"--uid", fmt.Sprint(uid), "--gid", fmt.Sprint(uid),
		"--chroot-base-dir", filepath.Join(w.Root, "jail"),
		"--netns", s.netnsPath(),
		"--cgroup-version", "2",
		// A VM holds at most its memory plus the VMM's own: a runaway one is
		// throttled, not allowed to take the worker's memory.
		"--cgroup", fmt.Sprintf("memory.high=%d", int64(b.MemMiB+vmmOverheadMiB)<<20),
		// Firecracker 1.x installs its seccomp filter by default (each thread
		// shows Seccomp: 2): never pass --no-seccomp (TestSeccompOn).
		"--", "--api-sock", jailAPI, "--log-path", jailLog)
	cmd.Stdin = stdin
	cmd.Stdout = console
	cmd.Stderr = console
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	lock, err := lockMount(w.boxDir(b.ID))
	if err != nil {
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{lock}
	err = cmd.Start()
	lock.Close()
	if err != nil {
		return nil, err
	}
	b.PID = cmd.Process.Pid
	// A jailer that exits ends the wait at once, with its exit status, rather
	// than after the whole timeout.
	exitCtx, exited := context.WithCancelCause(ctx)
	go func() {
		err := cmd.Wait()
		if err == nil {
			err = errors.New("exit status 0")
		}
		w.exits.Store(cmd.Process.Pid, err.Error())
		exited(fmt.Errorf("jailer exited: %w", err))
	}()

	m := &vm{w: w, box: b, slot: s, jail: jail, api: firecracker.NewClient(filepath.Join(jail, jailAPI))}
	waitCtx, cancel := context.WithTimeout(exitCtx, socketTimeout)
	defer cancel()
	if err := firecracker.WaitForSocket(waitCtx, filepath.Join(jail, jailAPI)); err != nil {
		if cause := context.Cause(exitCtx); cause != nil && !errors.Is(cause, context.Canceled) {
			err = fmt.Errorf("%w: %w", err, cause)
		}
		if tail := fileTail(filepath.Join(jail, jailLog), 2048); tail != "" {
			err = fmt.Errorf("%w; firecracker.log: %s", err, tail)
		}
		cmd.Process.Kill()
		m.kill()
		return nil, err
	}
	return m, nil
}

// socketTimeout is how long Firecracker has to open its API socket. A shared CI
// runner busy restoring a snapshot has taken over 10 seconds (HUTCH-165).
const socketTimeout = 30 * time.Second

// fileTail is up to the last n bytes of a file, trimmed, or "".
func fileTail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > n {
		f.Seek(fi.Size()-n, io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	return string(bytes.TrimSpace(b))
}

// writeSoonArgs has the guest write files out within about 5 s, not 30: that is
// what a power cut takes of them.
const writeSoonArgs = "sysctl.vm.dirty_expire_centisecs=300 sysctl.vm.dirty_writeback_centisecs=200"

func (m *vm) coldBoot(ctx context.Context, vendor string) error {
	tmpl, err := firecracker.CPUTemplate(vendor)
	if err != nil {
		return err
	}
	steps := []func() error{
		func() error {
			return m.api.PutMachineConfig(ctx, firecracker.MachineConfig{VCPUs: m.box.VCPUs, MemMiB: m.box.MemMiB, TrackDirtyPages: true})
		},
		func() error { return m.api.PutCPUConfig(ctx, tmpl) },
		func() error {
			return m.api.PutBootSource(ctx, firecracker.BootSource{
				KernelImagePath: jailKernel,
				BootArgs:        "console=ttyS0 reboot=k panic=1 pci=off clocksource=kvm-clock " + writeSoonArgs + " init=/usr/local/bin/hutch-guest " + bootIPArg,
			})
		},
		// Firecracker's default engine, Sync. With Async, a request that finishes while
		// the VM is saved can lose its interrupt, and the restored disk never answers.
		// Writeback, as its default ignores a guest that asks for its writes to be on disk.
		func() error {
			return m.api.PutDrive(ctx, firecracker.Drive{ID: "rootfs", PathOnHost: jailRootfs, IsRootDevice: true, CacheType: "Writeback"})
		},
		func() error {
			return m.api.PutNetworkInterface(ctx, firecracker.NetworkInterface{ID: "eth0", HostDevName: "tap0", GuestMAC: guestMAC})
		},
		func() error { return m.api.PutVsock(ctx, firecracker.Vsock{GuestCID: 3, UDSPath: jailVsock}) },
		func() error {
			return m.api.PutBalloon(ctx, firecracker.Balloon{DeflateOnOOM: true, StatsPollingSecs: 1, FreePageReporting: true})
		},
		func() error { return m.api.Start(ctx) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return m.pin()
}

// errSnapshotRefused is a memory snapshot Firecracker would not load on this
// host, though its class matched: KVM can refuse the source CPU's MSRs or CPUID
// (HUTCH-155). The box's disk is untouched, so it can still cold boot.
var errSnapshotRefused = errors.New("this machine refused the memory snapshot")

func (m *vm) restore(ctx context.Context) error {
	err := m.api.LoadSnapshot(ctx, jailState, jailMem)
	if apiErr := (*firecracker.APIError)(nil); errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest {
		return fmt.Errorf("%w: %w", errSnapshotRefused, err)
	} else if err != nil {
		return err
	}
	return m.pin()
}

// snapshot pauses the VM and writes a snapshot into the jail, returning host paths.
// A diff snapshot captures the pages written since BaseMem, or since the boot of a
// Fresh VM. With neither (after a snapshot that failed or was interrupted), a full
// one captures all guest memory.
func (m *vm) snapshot(ctx context.Context) (state, mem string, err error) {
	if err := m.api.Pause(ctx); err != nil {
		return "", "", err
	}
	if m.box.BaseMem != "" || m.box.Fresh {
		err = m.api.CreateDiffSnapshot(ctx, jailSnap+"/vmstate", jailSnap+"/mem")
	} else {
		err = m.createFullSnapshot(ctx, jailSnap+"/vmstate", jailSnap+"/mem")
	}
	if err != nil {
		return "", "", err
	}
	return filepath.Join(m.jail, jailSnap, "vmstate"), filepath.Join(m.jail, jailSnap, "mem"), nil
}

// createFullSnapshot asks Firecracker for a full memory snapshot over its API socket.
func (m *vm) createFullSnapshot(ctx context.Context, statePath, memPath string) error {
	body, err := json.Marshal(map[string]string{
		"snapshot_type": "Full",
		"snapshot_path": statePath,
		"mem_file_path": memPath,
	})
	if err != nil {
		return err
	}
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", filepath.Join(m.jail, jailAPI))
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://localhost/snapshot/create", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("firecracker PUT /snapshot/create: %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

// resume runs the VM on, whatever ended ctx: a VM left paused is of no use. One
// still writing its memory out answers only after that.
func (m *vm) resume(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoverResume)
	defer cancel()
	return m.api.Resume(ctx)
}

func (m *vm) kill() { m.w.killFirecracker(m.box) }

// The jailer closes extra descriptors before joining its cgroup. Its stdin
// still identifies this launch in that interval, before Firecracker takes over.
func (w *Worker) stopJailer(id string) error {
	console, err := os.Stat(w.consoleInPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		proc := filepath.Join("/proc", entry.Name())
		stdin, err := os.Stat(filepath.Join(proc, "fd/0"))
		if err != nil || !os.SameFile(console, stdin) {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		args := cmdline(pid)
		i := slices.Index(args, "--exec-file")
		j := slices.Index(args, "--id")
		if j < 0 || j+1 >= len(args) || args[j+1] != JailID(id) || i < 0 || i+1 >= len(args) {
			continue
		}
		version := filepath.Base(filepath.Dir(args[0]))
		if filepath.Dir(args[0]) != filepath.Dir(w.fcBin(version, "jailer")) || args[i+1] != w.fcBin(version, "firecracker") {
			continue
		}
		exe, err := os.Stat(filepath.Join(proc, "exe"))
		if err != nil {
			continue
		}
		installed, err := os.Stat(args[0])
		if err != nil || !os.SameFile(exe, installed) {
			continue
		}
		if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
			return err
		}
		for {
			_, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, -1)
			if !errors.Is(err, unix.EINTR) {
				return err
			}
		}
	}
	return nil
}

// killFirecracker stops the box's Firecracker and removes its jail and cgroup.
// It kills what is in the box's cgroup, and b.PID only when that is the box's VM.
func (w *Worker) killFirecracker(b *Box) {
	(microVM{w}).kill(b)
	w.exits.Delete(b.PID)
	b.PID = 0
	w.saveFCLog(b.ID)
	os.RemoveAll(filepath.Dir(w.jailRoot(b.ID)))
	os.Remove(w.consoleInPath(b.ID))
	os.Remove(w.fcCgroup(b.ID))
}

// killProcesses kills what is in a box's cgroup, and pid when it's the box's: a
// process outside its cgroup, as while starting, is named only by its number.
func killProcesses(cgroup string, pid int, owned bool) {
	var pids []int
	procs, _ := os.ReadFile(filepath.Join(cgroup, "cgroup.procs"))
	for _, s := range strings.Fields(string(procs)) {
		if p, err := strconv.Atoi(s); err == nil {
			pids = append(pids, p)
		}
	}
	if owned {
		pids = append(pids, pid)
	}
	for _, p := range pids {
		syscall.Kill(p, syscall.SIGKILL)
	}
	for i := 0; i < 500 && slices.ContainsFunc(pids, processAlive); i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

func (w *Worker) fcCgroup(id string) string {
	return filepath.Join("/sys/fs/cgroup/firecracker", JailID(id))
}

// cmdline is the arguments of the process pid; none once it has exited.
func cmdline(pid int) []string {
	data, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return strings.Split(string(data), "\x00")
}

// isVM reports whether pid is box id's jailer, or the Firecracker it became.
func isVM(pid int, id string) bool {
	args := cmdline(pid)
	i := slices.Index(args, "--id")
	return i >= 0 && i+1 < len(args) && args[i+1] == JailID(id)
}

// saveFCLog appends the log of the box's last Firecracker run, which lives in the
// jail, to firecracker.log in the box directory.
func (w *Worker) saveFCLog(id string) {
	src, err := os.Open(filepath.Join(w.jailRoot(id), jailLog))
	if err != nil {
		return
	}
	defer src.Close()
	dst, err := os.OpenFile(w.FCLogPath(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer dst.Close()
	io.Copy(dst, src)
}

// ConsoleInput opens a running box's serial console input.
func (w *Worker) ConsoleInput(id string) (*os.File, error) {
	b, err := w.load(id)
	if err != nil {
		return nil, err
	}
	if !w.Alive(b) {
		return nil, fmt.Errorf("box %q is not running", id)
	}
	if b.GVisor != "" {
		return nil, fmt.Errorf("gVisor boxes have no serial console; hutch shell %s opens a root shell with --user root", id)
	}
	f, err := os.OpenFile(w.consoleInPath(id), os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENXIO) {
		return nil, fmt.Errorf("box %q was started without console input; sleep and wake it first", id)
	}
	return f, err
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
