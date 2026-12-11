package guest

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"syscall"
)

// proc is a process the guest starts. Every one is built by cmd, so they agree
// on environment, user and process group.
type proc struct {
	argv []string
	// user runs it as that account (with its groups, when the guest is root),
	// argv[0] found on its PATH, with its PATH, HOME, USER and LOGNAME and then
	// the machine's environment. nil runs it as the guest, in the guest's own
	// environment.
	user *user.User
	dir  string   // default: the user's home
	term string   // a terminal: SHELL, TERM and LANG are set too
	env  []string // added last
	// group puts it in its own process group, all of which is killed when ctx
	// ends. Not for a terminal, which gets its own session.
	group bool
}

func (p proc) cmd(ctx context.Context) *exec.Cmd {
	name := p.argv[0]
	attr := &syscall.SysProcAttr{Setpgid: p.group}
	var env []string
	if u := p.user; u != nil {
		name = lookPath(name, u.HomeDir)
		env = []string{userPath(u.HomeDir), "HOME=" + u.HomeDir, "USER=" + u.Username, "LOGNAME=" + u.Username}
		if p.term != "" {
			env = append(env, "SHELL=/bin/bash", "TERM="+p.term, "LANG=C.UTF-8")
		}
		env = append(env, machineEnv()...)
		if os.Geteuid() == 0 {
			attr.Credential = credential(u)
		}
	} else {
		env = os.Environ()
	}
	cmd := exec.CommandContext(ctx, name, p.argv[1:]...)
	cmd.Dir = p.dir
	if cmd.Dir == "" && p.user != nil {
		cmd.Dir = p.user.HomeDir
	}
	cmd.Env = append(env, p.env...)
	cmd.SysProcAttr = attr
	if p.group {
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	}
	return cmd
}
