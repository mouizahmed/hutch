//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

func credential(u *user.User) *syscall.Credential {
	uid, _ := strconv.ParseUint(u.Uid, 10, 32)
	gid, _ := strconv.ParseUint(u.Gid, 10, 32)
	c := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
	if ids, err := u.GroupIds(); err == nil {
		for _, id := range ids {
			if g, err := strconv.ParseUint(id, 10, 32); err == nil {
				c.Groups = append(c.Groups, uint32(g))
			}
		}
	}
	return c
}

// userPath puts ~/.local/bin first: agents such as Claude Code install there.
func userPath(home string) string {
	return "PATH=" + home + "/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
}

// machineEnv is what the machine asks every process in the box to have, from
// guestproto.EnvPath (its keys proxy and CA), and where its desktop is.
func machineEnv() []string {
	var env []string
	for _, path := range []string{guestproto.EnvPath, guestproto.DesktopEnvPath} {
		b, _ := os.ReadFile(path)
		for _, l := range strings.Split(string(b), "\n") {
			if strings.Contains(l, "=") {
				env = append(env, l)
			}
		}
	}
	return env
}

// lookPath resolves a command against the user's PATH, not hutch-guest's own.
func lookPath(name, home string) string {
	if strings.Contains(name, "/") {
		return name
	}
	for _, dir := range strings.Split(strings.TrimPrefix(userPath(home), "PATH="), ":") {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return name
}

func execute(ctx context.Context, e guestproto.Exec, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	name := e.User
	if name == "" {
		name = "dev"
	}
	u, err := user.Lookup(name)
	if err != nil {
		return 0, err
	}

	cmd := proc{argv: e.Argv, user: u, dir: e.Dir, env: e.Env, group: true}.cmd(ctx)

	// Plain pipes rather than StdoutPipe: background processes the command starts
	// inherit them, and the call must still end when the command itself exits.
	outR, outW, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return 0, err
	}
	defer outR.Close()
	defer errR.Close()
	cmd.Stdout, cmd.Stderr = outW, errW
	// Input through a real pipe: with a plain reader, Wait would also wait for the
	// host's input to end, which may be never.
	var inW *os.File
	if stdin != nil {
		var inR *os.File
		if inR, inW, err = os.Pipe(); err != nil {
			return 0, err
		}
		defer inR.Close()
		cmd.Stdin = inR
	}
	err = cmd.Start()
	outW.Close()
	errW.Close()
	if err != nil {
		if inW != nil {
			inW.Close()
		}
		return 0, err
	}
	if inW != nil {
		go func() {
			io.Copy(inW, stdin)
			inW.Close()
		}()
	}

	var wg sync.WaitGroup
	var exited atomic.Bool
	wg.Add(2)
	go stream(&wg, outR, stdout, &exited)
	go stream(&wg, errR, stderr, &exited)
	err = cmd.Wait()
	if s := cmd.ProcessState; e.Quiet && s != nil {
		quietCPU.Add(int64(s.UserTime() + s.SystemTime()))
	}
	// Read what is already written, then stop if background processes keep the pipes open.
	// The deadlines first: they end a read that waits now, and stream sets its own
	// once it sees the exit.
	outR.SetReadDeadline(time.Now().Add(drainQuiet))
	errR.SetReadDeadline(time.Now().Add(drainQuiet))
	exited.Store(true)
	wg.Wait()

	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exitErr):
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return exitErr.ExitCode(), nil
	default:
		return 0, fmt.Errorf("wait: %w", err)
	}
}

// drainQuiet is how long output is still read after a command's own, for what
// its children write last. What it left running may write for ever.
const drainQuiet = 200 * time.Millisecond

// stream copies a command's output to dst: all that it wrote itself, which is in
// the pipe when it exits however slowly dst takes it, and drainQuiet more.
func stream(wg *sync.WaitGroup, src *os.File, dst io.Writer, exited *atomic.Bool) {
	defer wg.Done()
	buf := make([]byte, 32<<10)
	own := -1 // of the command's own output, still to read; -1 until it exits
	var end time.Time
	for {
		if own < 0 && exited.Load() {
			own = buffered(src)
		}
		switch {
		case own > 0:
			src.SetReadDeadline(time.Time{})
		case own == 0 && end.IsZero():
			end = time.Now().Add(drainQuiet)
			src.SetReadDeadline(end)
		case own == 0 && time.Now().After(end):
			return
		}
		n, err := src.Read(buf)
		if n > 0 {
			dst.Write(buf[:n])
			if own > 0 {
				own = max(0, own-n)
			}
		}
		if err != nil {
			return
		}
	}
}

func buffered(pipe *os.File) (n int) {
	if c, err := pipe.SyscallConn(); err == nil {
		c.Control(func(fd uintptr) { n, _ = unix.IoctlGetInt(int(fd), unix.TIOCINQ) })
	}
	return n
}
