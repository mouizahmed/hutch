//go:build linux

package worker

import (
	"os"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Only vCPU threads are pinned, each to one CPU.
func TestPinVCPUs(t *testing.T) {
	ready, done := make(chan int), make(chan struct{})
	defer close(done)
	thread := func(name string) int {
		go func() {
			runtime.LockOSThread() // never unlocked: the thread ends with this
			b := append([]byte(name), 0)
			if _, err := unix.PrctlRetInt(unix.PR_SET_NAME, uintptr(unsafe.Pointer(&b[0])), 0, 0, 0); err != nil {
				t.Error(err)
			}
			ready <- unix.Gettid()
			<-done
		}()
		return <-ready
	}
	vcpus, other := []int{thread("fc_vcpu 0"), thread("fc_vcpu 1")}, thread("fc_api")
	if err := pinVCPUs(os.Getpid()); err != nil {
		t.Fatal(err)
	}
	cpus := func(tid int) unix.CPUSet {
		var set unix.CPUSet
		if err := unix.SchedGetaffinity(tid, &set); err != nil {
			t.Fatal(err)
		}
		return set
	}
	for _, tid := range vcpus {
		if set := cpus(tid); set.Count() != 1 {
			t.Errorf("a vCPU may run on %d CPUs, want 1", set.Count())
		}
	}
	if runtime.NumCPU() > 1 {
		if cpus(vcpus[0]) == cpus(vcpus[1]) {
			t.Error("two vCPUs share a CPU though there are more")
		}
		if set := cpus(other); set.Count() == 1 {
			t.Error("a thread that is no vCPU was pinned")
		}
	}
}
