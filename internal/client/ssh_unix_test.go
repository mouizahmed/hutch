//go:build unix

package client

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Ctrl-C at a terminal goes to every process of hutch's group. ssh isn't in it.
func TestCtrlCDoesNotReachSSH(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	conn, err := sshConn("machine", false)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	group, err := syscall.Getpgid(conn.(*pipeConn).cmd.Process.Pid)
	if err != nil || group == syscall.Getpgrp() {
		t.Fatalf("ssh is in group %d, hutch in %d, %v", group, syscall.Getpgrp(), err)
	}
}
