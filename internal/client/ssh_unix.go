//go:build unix

package client

import (
	"os/exec"
	"syscall"
)

// ownGroup keeps a terminal's Ctrl-C from ssh: what's left to tell the machine then
// still goes over it. ssh asks nothing (BatchMode), so it doesn't need the terminal.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
