//go:build linux

package guest

import (
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"

	"github.com/creack/pty"
)

// startTerminal starts cmd on a new pseudo-terminal as its controlling terminal,
// in its own session, and returns the terminal's master side. The terminal
// belongs to u, as login gives a user their tty, so the user's processes that
// have no terminal of their own can still reach it by path: Claude Code's hooks
// ring the bell on Claude Code's terminal. nil u leaves it the guest's.
func startTerminal(cmd *exec.Cmd, u *user.User, ws *pty.Winsize) (*os.File, error) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer tty.Close()
	if err := pty.Setsize(ptmx, ws); err != nil {
		ptmx.Close()
		return nil, err
	}
	if u != nil && os.Geteuid() == 0 {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		if err := tty.Chown(uid, gid); err != nil {
			ptmx.Close()
			return nil, err
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	if err := cmd.Start(); err != nil {
		ptmx.Close()
		return nil, err
	}
	return ptmx, nil
}
