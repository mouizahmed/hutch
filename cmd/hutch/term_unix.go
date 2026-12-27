//go:build !windows

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

func resized() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	return ch, func() { signal.Stop(ch) }
}

func prepareTerminal() {}

// editor is a shell command line.
func editorCommand(editor, file string) *exec.Cmd {
	return exec.Command("sh", "-c", editor+` "$1"`, "sh", file)
}

const defaultEditor = "vi"

func laptopPath(dir string) string { return dir }

const nullFile = "/dev/null"

// movesSessions: hutch cloud and local carry agent sessions, whose paths are the
// laptop's.
const movesSessions = true
