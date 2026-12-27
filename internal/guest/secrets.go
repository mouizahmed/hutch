//go:build linux

package guest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// writeUnder writes and removes req's files under req.Root, for user uid. Every
// folder is opened without following a symlink, so none leads outside, even one
// swapped in meanwhile. It does what it can, and names what it couldn't.
func writeUnder(req guestproto.Files, uid, gid int) error {
	root, err := unix.Open(req.Root, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s: %w", req.Root, err)
	}
	defer unix.Close(root)
	var failed []string
	for _, f := range req.Files {
		if err := writeOne(root, f, req.Keep, uid, gid); err != nil {
			failed = append(failed, fmt.Sprintf("%s %v", f.Path, err))
		}
	}
	if failed != nil {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

func writeOne(root int, f guestproto.File, keep bool, uid, gid int) error {
	parts := strings.Split(f.Path, "/")
	if slices.ContainsFunc(parts, func(p string) bool { return p == "" || p == "." || p == ".." }) {
		return errors.New("is not a path inside the checkout")
	}
	dir, err := unix.Dup(root)
	if err != nil {
		return err
	}
	defer func() { unix.Close(dir) }()
	name := parts[len(parts)-1]
	for i, part := range parts[:len(parts)-1] {
		const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		next, err := unix.Openat(dir, part, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			if f.Remove {
				return nil
			}
			made := unix.Mkdirat(dir, part, 0o755)
			if made == nil {
				made = unix.Fchownat(dir, part, uid, gid, unix.AT_SYMLINK_NOFOLLOW)
			}
			if made != nil && !errors.Is(made, unix.EEXIST) {
				return made
			}
			next, err = unix.Openat(dir, part, flags, 0)
		}
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return fmt.Errorf("was refused: %s is a symlink or a file, and a secret file is only written in the checkout's own folders", strings.Join(parts[:i+1], "/"))
		} else if err != nil {
			return err
		}
		unix.Close(dir)
		dir = next
	}

	var st unix.Stat_t
	err = unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	exists := err == nil
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	if !exists && f.Remove {
		return nil
	}
	if exists {
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return errors.New("is a folder in the box")
		}
		// The contents' hash; a symlink or anything else has none.
		have := ""
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			file := os.NewFile(uintptr(fd), name)
			defer file.Close()
			h := sha256.New()
			if !f.Remove {
				data, err := io.ReadAll(io.LimitReader(file, int64(len(f.Data))+1))
				if err != nil {
					return err
				}
				if bytes.Equal(data, f.Data) {
					return nil
				}
				h.Write(data)
			}
			if _, err := io.Copy(h, file); err != nil {
				return err
			}
			have = fmt.Sprintf("%x", h.Sum(nil))
		}
		if keep && !slices.Contains(f.Was, have) {
			switch {
			// Nothing new to put there.
			case !f.Remove && slices.Equal(f.Was, []string{fmt.Sprintf("%x", sha256.Sum256(f.Data))}):
				return nil
			case st.Mode&unix.S_IFMT == unix.S_IFLNK:
				return errors.New("was left as it is: it is a symlink in the box")
			case len(f.Was) == 0:
				return errors.New("was left as it is: the box has its own file there")
			}
			return errors.New("was left as it is: it was edited in the box (delete it there and apply again)")
		}
	}
	if f.Remove {
		return errors.Join(unix.Unlinkat(dir, name, 0), syncFolder(dir))
	}

	tmp := ".hutch-" + rand.Text()
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, f.Mode)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), tmp)
	_, err = file.Write(f.Data)
	err = errors.Join(err, file.Chmod(os.FileMode(f.Mode)), file.Chown(uid, gid), file.Sync(), file.Close())
	if err == nil {
		err = unix.Renameat(dir, tmp, dir, name)
	}
	if err != nil {
		unix.Unlinkat(dir, tmp, 0)
		return err
	}
	return syncFolder(dir)
}

// syncFolder puts what changed in dir, an O_PATH descriptor, on disk: a box whose
// VM dies keeps its disk, and mustn't come back with a secret that was replaced.
func syncFolder(dir int) error {
	fd, err := unix.Openat(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fsync(fd)
}
