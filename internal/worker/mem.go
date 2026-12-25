//go:build linux

package worker

import (
	"encoding/binary"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const (
	pageSize = 4096
	// memBlock is what applyDiff writes memory in: the whole aligned block around
	// each changed page. A memory file then has about one extent per block at
	// most, however many diffs it has had, and nothing ever copies all of it to
	// defragment it. Both matter: a reflink, taken while the box is paused, costs
	// about 45 µs of CPU per extent, and a wake from hundreds of thousands of
	// extents takes seconds. A larger block means fewer extents but more bytes
	// written for scattered changes, at most memBlock for each changed page.
	memBlock = 64 << 10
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

// applyDiff writes the pages of a diff snapshot's memory file into mem. The diff's
// data regions are the pages the VM wrote since its last snapshot. Each memBlock
// holding any is rewritten whole (see memBlock). Zero pages become holes, so mem
// stays sparse without rescanning all of it. When mem is the diff itself (the
// first snapshot after a cold boot, or a full one), only holes are punched.
func applyDiff(mem, diff string) error {
	d, err := os.Open(diff)
	if err != nil {
		return err
	}
	defer d.Close()
	m, err := os.OpenFile(mem, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer m.Close()
	fi, err := m.Stat()
	if err != nil {
		return err
	}
	inPlace := mem == diff
	dfd, mfd := int(d.Fd()), int(m.Fd())

	buf := make([]byte, memBlock)
	var off int64
	for {
		start, err := unix.Seek(dfd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return nil
		}
		if err != nil {
			return err
		}
		at := start - start%memBlock
		off = at + memBlock
		block := buf[:min(memBlock, fi.Size()-at)]
		if _, err := m.ReadAt(block, at); err != nil {
			return err
		}
		// Lay the diff's pages over the block; in place, they are there already.
		for pos := start; !inPlace && pos < off; {
			end, err := unix.Seek(dfd, pos, unix.SEEK_HOLE)
			if err != nil {
				return err
			}
			end = min(end, off)
			if _, err := d.ReadAt(block[pos-at:end-at], pos); err != nil {
				return err
			}
			if pos, err = unix.Seek(dfd, end, unix.SEEK_DATA); errors.Is(err, unix.ENXIO) {
				break
			} else if err != nil {
				return err
			}
		}
		// Runs of data or zero pages are one write or one hole punch.
		for i := 0; i < len(block); {
			zero := isZeroPage(block[i:min(i+pageSize, len(block))])
			j := i + pageSize
			for j < len(block) && isZeroPage(block[j:min(j+pageSize, len(block))]) == zero {
				j += pageSize
			}
			j = min(j, len(block))
			if zero {
				err = unix.Fallocate(mfd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, at+int64(i), int64(j-i))
			} else if !inPlace {
				_, err = m.WriteAt(block[i:j], at+int64(i))
			}
			if err != nil {
				return err
			}
			i = j
		}
	}
}
