package client

import (
	"os/exec"
	"syscall"
)

// ownGroup keeps a console's Ctrl-C from ssh: what's left to tell the machine then
// still goes over it.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}
