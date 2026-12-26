//go:build linux

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/rpc"
)

// errRuined is of a disk past repair, as opposed to a check that failed.
var errRuined = errors.New("past repair")

const (
	// A replayed journal and what e2fsck corrects need room: without it, e2fsck
	// calls a sound disk broken, or never ends.
	repairRoom  = 1 << 30
	repairTries = 10
)

// e2fsck runs one pass on a disk that nothing has mounted, and returns its exit
// status: below 4, the disk is sound now. err says that it didn't finish.
func e2fsck(ctx context.Context, answer, disk string) (code int, out string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	said, err := exec.CommandContext(ctx, "e2fsck", "-f", answer, disk).CombinedOutput()
	out = strings.TrimSpace(string(said))
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		return exit.ExitCode(), out, nil
	} else if err != nil {
		return 0, out, fmt.Errorf("e2fsck %s: %w: %s", disk, errors.Join(err, context.Cause(ctx)), out)
	}
	return 0, out, nil
}

func isExt4(disk string) (bool, error) {
	f, err := os.Open(disk)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var magic [2]byte
	if _, err := f.ReadAt(magic[:], 1024+0x38); err != nil && err != io.EOF {
		return false, err
	}
	return magic == [2]byte{0x53, 0xef}, nil
}

// repairDisk makes the disk box id's VM left sound. damaged says that it took more
// than replaying its journal, so files may be missing.
func (w *Worker) repairDisk(ctx context.Context, id, disk string) (damaged bool, err error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(filepath.Dir(disk), &fs); err != nil {
		return false, err
	}
	if fs.Bavail*uint64(fs.Bsize) < repairRoom {
		return false, rpc.Errorf(rpc.Unavailable, "its disk is checked once the machine has 1 GB free")
	}
	code, out, err := e2fsck(ctx, "-p", disk)
	if err == nil && code >= 4 {
		damaged = code < 8
		code, out, err = e2fsck(ctx, "-y", disk)
	}
	if err != nil {
		return false, err
	}
	// 8 and up is e2fsck's own trouble, or a disk with nothing of a filesystem left.
	if code >= 8 {
		n, _ := w.repairs.LoadOrStore(id, 0)
		w.repairs.Store(id, n.(int)+1)
		if ext4, err := isExt4(disk); err != nil || ext4 && n.(int)+1 < repairTries {
			return false, fmt.Errorf("e2fsck %s: exit status %d: %s", disk, code, out)
		}
	}
	w.repairs.Delete(id)
	if code >= 4 {
		return false, fmt.Errorf("%w: %s", errRuined, out)
	}
	if damaged {
		// It may have saved a filesystem and lost the system on it.
		stat, err := exec.Command("debugfs", "-R", "stat "+guestPath, disk).Output()
		if err != nil {
			return false, err
		} else if !strings.Contains(string(stat), "Type: regular") {
			return false, fmt.Errorf("%w: the box's system isn't on it any more", errRuined)
		}
	}
	return damaged, nil
}
