//go:build linux

package worker

import (
	"encoding/binary"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const (
	pageSize               = 4096
	compactExtentThreshold = 4096
)

func isZeroPage(b []byte) bool {
	i := 0
	for ; i+64 <= len(b); i += 64 {
		if binary.NativeEndian.Uint64(b[i:])|
			binary.NativeEndian.Uint64(b[i+8:])|
			binary.NativeEndian.Uint64(b[i+16:])|
			binary.NativeEndian.Uint64(b[i+24:])|
			binary.NativeEndian.Uint64(b[i+32:])|
			binary.NativeEndian.Uint64(b[i+40:])|
			binary.NativeEndian.Uint64(b[i+48:])|
			binary.NativeEndian.Uint64(b[i+56:]) != 0 {
			return false
		}
	}
	for ; i+8 <= len(b); i += 8 {
		if binary.NativeEndian.Uint64(b[i:]) != 0 {
			return false
		}
	}
	for ; i < len(b); i++ {
		if b[i] != 0 {
			return false
		}
	}
	return true
}

// compactCopy copies a sparse file from src to dst unshared using SEEK_DATA/SEEK_HOLE,
// skipping zero pages so holes stay sparse and fragmented extents are compacted.
func compactCopy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			out.Close()
			os.Remove(dst)
		}
	}()
	if err := out.Truncate(fi.Size()); err != nil {
		return err
	}
	inFd := int(in.Fd())
	buf := make([]byte, 1<<20)
	var off int64
	for {
		start, err := unix.Seek(inFd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break
		}
		if err != nil {
			return err
		}
		end, err := unix.Seek(inFd, start, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		for pos := start; pos < end; {
			n, err := in.ReadAt(buf[:min(int64(len(buf)), end-pos)], pos)
			if err != nil {
				return err
			}
			runStart := -1
			for i := 0; i < n; i += pageSize {
				pageEnd := min(i+pageSize, n)
				if isZeroPage(buf[i:pageEnd]) {
					if runStart >= 0 {
						if _, err := out.WriteAt(buf[runStart:i], pos+int64(runStart)); err != nil {
							return err
						}
						runStart = -1
					}
				} else if runStart < 0 {
					runStart = i
				}
			}
			if runStart >= 0 {
				if _, err := out.WriteAt(buf[runStart:n], pos+int64(runStart)); err != nil {
					return err
				}
			}
			pos += int64(n)
		}
		off = end
	}
	if err := out.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

// prefetchFile hints to the kernel to read path into the page cache asynchronously.
func prefetchFile(path string) {
	go prefetch(path)
}

// prefetch reads path's data into the page cache: a restored VM faults its
// memory in from the file at random-read IOPS, which a cold cache makes slow
// (seconds for the first guest status), while reading it in order is fast. It
// reads only data extents (memory files are sparse) and returns when done.
// FADV_WILLNEED isn't enough: some kernels read only the device's readahead
// window (128 KB) of it.
func prefetch(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fd := int(f.Fd())
	_ = unix.Fadvise(fd, 0, 0, unix.FADV_SEQUENTIAL)
	buf := make([]byte, 1<<20)
	var off int64
	for {
		data, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return nil // no data past off
		}
		if err != nil {
			return err
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		for off = data; off < hole; {
			n, err := f.ReadAt(buf[:min(int64(len(buf)), hole-off)], off)
			off += int64(n)
			if err != nil {
				return err
			}
		}
	}
}

// applyDiff writes the pages of a diff snapshot's memory file into mem. The diff's
// data regions are the pages the VM wrote since its last snapshot; zero pages among
// them become holes in mem, so mem stays sparse without rescanning all of it. When
// mem is the diff itself (the first snapshot after a cold boot), only holes are punched.
func applyDiff(mem, diff string) error {
	d, err := os.Open(diff)
	if err != nil {
		return err
	}
	defer d.Close()
	m, err := os.OpenFile(mem, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer m.Close()
	inPlace := mem == diff
	dfd, mfd := int(d.Fd()), int(m.Fd())

	buf := make([]byte, 1<<20)
	// Runs of data or zero pages are flushed as one write or one hole punch.
	var runStart int64
	var runZero bool
	var run []byte
	flush := func(end int64) error {
		if end == runStart {
			return nil
		}
		var err error
		if runZero {
			err = unix.Fallocate(mfd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, runStart, end-runStart)
		} else if !inPlace {
			_, err = m.WriteAt(run, runStart)
		}
		run = run[:0]
		runStart = end
		return err
	}

	var off int64
	for {
		start, err := unix.Seek(dfd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return nil
		}
		if err != nil {
			return err
		}
		end, err := unix.Seek(dfd, start, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		runStart, run = start, run[:0]
		for pos := start; pos < end; {
			n, err := d.ReadAt(buf[:min(int64(len(buf)), end-pos)], pos)
			if err != nil {
				return err
			}
			for i := 0; i < n; i += pageSize {
				page := buf[i:min(i+pageSize, n)]
				isZero := isZeroPage(page)
				at := pos + int64(i)
				if at > runStart && isZero != runZero {
					if err := flush(at); err != nil {
						return err
					}
				}
				runZero = isZero
				if !isZero && !inPlace {
					run = append(run, page...)
				}
			}
			pos += int64(n)
			if !runZero && len(run) >= 8<<20 {
				if err := flush(pos); err != nil {
					return err
				}
			}
		}
		if err := flush(end); err != nil {
			return err
		}
		off = end
	}
}
