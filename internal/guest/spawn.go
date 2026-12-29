package guest

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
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
	// group puts it in its own process group, and killTree ends it when ctx
	// does. Not for a terminal, which gets its own session.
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
		cmd.Cancel = func() error { return killTree(cmd.Process.Pid) }
	}
	return cmd
}

// killTree kills pid's process group and every process descended from pid: an
// agent gives each command it runs a group of its own. What was already let go
// of, its parent having exited, such as a server started with setsid, stays.
func killTree(pid int) error {
	// Stopped before it's killed, or it could start another meanwhile, and its
	// children would be handed to init before they're found.
	syscall.Kill(-pid, syscall.SIGSTOP)
	tree := map[int]bool{pid: true}
	for found := true; found; {
		found = false
		for child, parent := range parents() {
			if tree[parent] && !tree[child] {
				tree[child], found = true, true
				syscall.Kill(child, syscall.SIGSTOP)
			}
		}
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	for p := range tree {
		syscall.Kill(p, syscall.SIGKILL)
	}
	return err
}

// parents is every process's parent.
func parents() map[int]int {
	all := map[int]int{}
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, path := range stats {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		// pid (name) state ppid ...; the name may hold spaces and brackets.
		pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		if f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:])); len(f) > 1 {
			all[pid], _ = strconv.Atoi(f[1])
		}
	}
	return all
}
