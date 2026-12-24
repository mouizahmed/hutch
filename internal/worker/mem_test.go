//go:build linux

package worker

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func page(b byte) []byte { return bytes.Repeat([]byte{b}, pageSize) }

func writePages(t *testing.T, path string, size int, pages map[int][]byte) {
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(int64(size * pageSize)); err != nil {
		t.Fatal(err)
	}
	for i, p := range pages {
		if _, err := f.WriteAt(p, int64(i*pageSize)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestApplyDiff(t *testing.T) {
	dir := t.TempDir()
	if f, err := os.Create(filepath.Join(dir, "probe")); err == nil {
		f.Truncate(pageSize)
		err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, pageSize)
		f.Close()
		if err != nil {
			t.Skipf("this file system can't punch holes (gVisor's can't): %v", err)
		}
	}
	base, diff := filepath.Join(dir, "base"), filepath.Join(dir, "diff")
	writePages(t, base, 8, map[int][]byte{0: page(1), 1: page(2), 2: page(3), 5: page(4)})
	// Pages 1-3 changed (2 to zero), page 6 written for the first time; 0 and 5 untouched.
	writePages(t, diff, 8, map[int][]byte{1: page(9), 2: page(0), 3: page(8), 6: page(7)})

	if err := applyDiff(base, diff); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Join([][]byte{page(1), page(9), page(0), page(8), page(0), page(4), page(7), page(0)}, nil)
	if !bytes.Equal(got, want) {
		t.Fatal("merged memory differs")
	}
	if isData(t, base, 2) {
		t.Error("zeroed page 2 is not a hole")
	}

	if err := applyDiff(diff, diff); err != nil {
		t.Fatal(err)
	}
	if isData(t, diff, 2) || !isData(t, diff, 3) {
		t.Error("in place: want only zero pages punched")
	}
}

// Diffs of scattered pages, however many, leave a memory file with at most one
// extent per block, so no save ever has to copy all of it to defragment it.
func TestApplyDiffBoundsExtents(t *testing.T) {
	const blocks, perBlock = 64, memBlock / pageSize
	// The last block is short of memBlock, as any memory file's may be.
	const pages = blocks*perBlock - 3
	dir := t.TempDir()
	full := map[int][]byte{}
	for i := range pages {
		full[i] = page(1)
	}
	mem := filepath.Join(dir, "mem0")
	writePages(t, mem, pages, full)
	want := bytes.Repeat([]byte{1}, pages*pageSize)

	for gen := 1; gen <= 8; gen++ {
		diff := map[int][]byte{pages - 1: page(byte(gen))}
		for i := gen; i < pages; i += 7 {
			diff[i] = page(byte(gen + 1))
		}
		diff[gen*perBlock] = page(0)
		for i, p := range diff {
			copy(want[i*pageSize:], p)
		}
		writePages(t, filepath.Join(dir, "diff"), pages, diff)
		next := filepath.Join(dir, fmt.Sprint("mem", gen))
		if err := clone(mem, next); err != nil {
			t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS): %v", err)
		}
		mem = next
		if err := applyDiff(mem, filepath.Join(dir, "diff")); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(mem)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("diff %d: merged memory differs", gen)
		}
		f, err := os.Open(mem)
		if err != nil {
			t.Fatal(err)
		}
		e, err := extents(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		// A zeroed page is a hole, which splits its block's extent in two.
		if most := blocks + gen; len(e) > most {
			t.Fatalf("diff %d: %d extents, want at most %d", gen, len(e), most)
		}
	}
}

func isData(t *testing.T, path string, pageN int) bool {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	off, err := unix.Seek(int(f.Fd()), int64(pageN*pageSize), unix.SEEK_DATA)
	return err == nil && off == int64(pageN*pageSize)
}

// prefetch fills the page cache from a memory file, so a woken VM's first
// touches don't read the disk page by page.
func TestPrefetch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem")
	const n = 8192 // 32 MiB, mostly a hole
	// Data, a hole, then data: memory files are sparse.
	pages := map[int][]byte{}
	for i := range n {
		if i < 64 || i >= n-64 {
			pages[i] = page(byte(i%250 + 1))
		}
	}
	writePages(t, path, n, pages)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
		t.Fatal(err)
	}
	m, err := unix.Mmap(int(f.Fd()), 0, n*pageSize, unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(m)
	resident := func() int {
		vec := make([]byte, n)
		if _, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&m[0])), uintptr(len(m)), uintptr(unsafe.Pointer(&vec[0]))); errno != 0 {
			t.Fatal(errno)
		}
		c := 0
		for _, v := range vec {
			c += int(v & 1)
		}
		return c
	}
	if r := resident(); r > 64 {
		t.Skipf("%d of %d pages stay cached after FADV_DONTNEED (tmpfs?); can't tell what prefetch reads", r, n)
	}
	if err := prefetch(path); err != nil {
		t.Fatal(err)
	}
	vec := make([]byte, n)
	if _, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&m[0])), uintptr(len(m)), uintptr(unsafe.Pointer(&vec[0]))); errno != 0 {
		t.Fatal(errno)
	}
	for i := range n {
		if pages[i] != nil && vec[i]&1 == 0 {
			t.Fatalf("data page %d not cached after prefetch (%d of %d pages cached)", i, resident(), n)
		}
	}
	if err := prefetch(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("prefetch of a missing file succeeded")
	}
}

// Firecracker reports the guest's free pages to the host only when the guest
// kernel has page reporting and the balloon driver; without them a template's
// memory file keeps every page its build touched.
func TestKernelReportsFreePages(t *testing.T) {
	configs, err := filepath.Glob("../../images/kernel/*.config")
	if err != nil || len(configs) == 0 {
		t.Fatalf("no kernel configs: %v", err)
	}
	for _, c := range configs {
		data, err := os.ReadFile(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, opt := range []string{"CONFIG_PAGE_REPORTING=y", "CONFIG_VIRTIO_BALLOON=y"} {
			if !bytes.Contains(data, []byte("\n"+opt+"\n")) {
				t.Errorf("%s lacks %s", c, opt)
			}
		}
	}
}
