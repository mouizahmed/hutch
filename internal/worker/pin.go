//go:build linux

package worker

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// losesMovedVCPUs is whether this machine is an Amazon EC2 instance with nested
// virtualization. There a vCPU that the kernel moves to another CPU may be
// refused for good (KVM_EXIT_FAIL_ENTRY, reason 7), and its VM is lost
// (HUTCH-372, github.com/actions/runner-images/issues/15441). Bare-metal
// instances have no hypervisor under them.
var losesMovedVCPUs = sync.OnceValue(func() bool {
	vendor, _ := os.ReadFile("/sys/class/dmi/id/sys_vendor")
	cpuinfo, _ := os.ReadFile("/proc/cpuinfo")
	return strings.HasPrefix(string(vendor), "Amazon EC2") && bytes.Contains(cpuinfo, []byte(" hypervisor "))
})

// lastCPU spreads pinned vCPUs over the machine.
var lastCPU atomic.Uint32

// pin pins the vCPUs of a VM that just started, on a machine that needs it.
func (m *vm) pin() error {
	if !losesMovedVCPUs() {
		return nil
	}
	return pinVCPUs(m.box.PID)
}

// pinVCPUs keeps each vCPU of the Firecracker process pid on one CPU, the next
// in turn.
func pinVCPUs(pid int) error {
	tasks := fmt.Sprintf("/proc/%d/task", pid)
	threads, err := os.ReadDir(tasks)
	if err != nil {
		return err
	}
	for _, t := range threads {
		name, _ := os.ReadFile(filepath.Join(tasks, t.Name(), "comm"))
		tid, err := strconv.Atoi(t.Name())
		if err != nil || !bytes.HasPrefix(name, []byte("fc_vcpu")) {
			continue
		}
		var set unix.CPUSet
		set.Set(int(lastCPU.Add(1)) % runtime.NumCPU())
		if err := unix.SchedSetaffinity(tid, &set); err != nil {
			return fmt.Errorf("pin a vCPU: %w", err)
		}
	}
	return nil
}
