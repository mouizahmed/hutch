//go:build linux

package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mouizahmed/hutch/internal/boxgit"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

const gitStatusDir = "/run/hutch-git"

var sessions, quietCPU atomic.Int64

func status(p guestproto.StatusParams) guestproto.Status {
	st := guestproto.Status{Sessions: int(sessions.Load()) + waitingCommands()}
	st.Threads, st.Clients = defaultPTYManager.snapshot()
	st.Ports = listeningPorts()
	st.InputIdle = inputIdle()
	if p.Git {
		st.Git = gitStatus()
	}
	st.DesktopCPU = desktopCPU()
	return st
}

// The work's lines count from the parent of the first commit no remote has
// (the empty tree when there is none), so pushed work stops counting. Text
// files only, and at most 500 new ones.
//
// It reads through a copy of the index in the directory $1, named after the
// index it was taken from, so it never locks or rewrites the repository's own
// and still doesn't reread unchanged files every time. Only update-index writes
// the copy: a status allowed to lock would also rewrite a submodule's index, as
// git drops GIT_INDEX_FILE there.
const gitStatusScript = boxgit.ReadOnlyShell + `git rev-parse --git-dir >/dev/null 2>&1 || exit 3
index=$(git rev-parse --git-path index)
if key=$(stat -c '%i %s %y' "$index" 2>/dev/null | tr -c '0-9\n' -) && [ -n "$key" ]; then
  copy=$1/index-$key own=$1/index-$key.$$
  trap 'rm -f "$own"' EXIT
  write() {
    GIT_INDEX_FILE=$own git -c core.hooksPath=/dev/null -c core.fsync=none \
      update-index -q --unmerged --force-write-index --refresh
  }
  # Start from the last poll's copy, or the index itself without a good one. -p:
  # the file's time tells git which files to read to see a change. A subshell, so
  # that a poll out of time still leaves its copy to the next one.
  if ( { { cp -p "$copy" "$own" && write; } || { cp -p "$index" "$own" && write; }; } &&
    ln "$own" "$own.done" && mv -f "$own.done" "$copy" ); then
    export GIT_INDEX_FILE="$own"
  fi >/dev/null 2>&1
  find "$1" -name 'index-*' ! -name "index-$key" -mmin +1 -delete 2>/dev/null
fi
git symbolic-ref --short -q HEAD || echo
git status --porcelain | wc -l
git rev-list --count HEAD --not --remotes 2>/dev/null || echo 0
first=$(git rev-list --reverse HEAD --not --remotes 2>/dev/null | head -n 1)
base=HEAD
if [ -n "$first" ]; then base=$(git rev-parse -q --verify "$first^" || git hash-object -t tree /dev/null); fi
git rev-parse -q --verify HEAD >/dev/null || base=$(git hash-object -t tree /dev/null)
{ git diff --numstat "$base" 2>/dev/null
  git ls-files -z -o --exclude-standard | head -z -n 500 | xargs -0 -r grep -IHc '' -- 2>/dev/null | sed 's/.*:\([0-9]*\)$/\1\t0/'
} | awk '$1 != "-" { a += $1; d += $2 } END { print a + 0, d + 0 }'`

func gitStatus() *guestproto.GitStatus {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := asDev(ctx, "/workspace", "sh", "-c", gitStatusScript, "sh", gitStatusDir)
	if err != nil {
		return nil
	}
	f := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(f) != 4 {
		return nil
	}
	g := &guestproto.GitStatus{Branch: strings.TrimSpace(f[0])}
	g.Changes, _ = strconv.Atoi(strings.TrimSpace(f[1]))
	g.Unpushed, _ = strconv.Atoi(strings.TrimSpace(f[2]))
	fmt.Sscan(f[3], &g.Added, &g.Removed)
	return g
}

func hasDesktop() bool {
	_, err := os.Stat(guestproto.DesktopEnvPath)
	return err == nil
}

func inputIdle() *time.Duration {
	if !hasDesktop() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := asDev(ctx, "/", "xprintidle")
	if err != nil {
		return nil
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return nil
	}
	idle := time.Duration(ms) * time.Millisecond
	return &idle
}

func initServices() (services []guestproto.ServiceStatus) {
	data, _ := os.ReadFile(guestproto.InitStatusPath)
	_ = json.Unmarshal(data, &services)
	return services
}

func desktopCPU() time.Duration {
	total := time.Duration(quietCPU.Load())
	for _, s := range initServices() {
		if s.Name == "desktop: x" || s.Name == "desktop: selkies" {
			total += processCPU(s.PID)
		}
	}
	return total
}

func processCPU(pid int) time.Duration {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	f := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
	if len(f) < 13 {
		return 0
	}
	utime, _ := strconv.ParseInt(f[11], 10, 64)
	stime, _ := strconv.ParseInt(f[12], 10, 64)
	return time.Duration(utime+stime) * 10 * time.Millisecond
}

func listeningPorts() []guestproto.ListenPort {
	desktop := hasDesktop()
	return slices.DeleteFunc(listeningPortsFrom("/proc/net/tcp", "/proc/net/tcp6"),
		func(p guestproto.ListenPort) bool {
			return p.Port == guestproto.Port || desktop && p.Port == guestproto.DesktopPort
		})
}

func listeningPortsFrom(files ...string) []guestproto.ListenPort {
	seen := map[int]int{}
	var ports []guestproto.ListenPort
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n")[1:] {
			f := strings.Fields(line)
			if len(f) < 4 || f[3] != "0A" { // 0A = TCP_LISTEN
				continue
			}
			addr, portHex, ok := strings.Cut(f[1], ":")
			if !ok {
				continue
			}
			port, err := strconv.ParseInt(portHex, 16, 32)
			if err != nil {
				continue
			}
			loopback := addr == "0100007F" || addr == "00000000000000000000000001000000"
			if idx, ok := seen[int(port)]; ok {
				ports[idx].Loopback = ports[idx].Loopback && loopback
				continue
			}
			seen[int(port)] = len(ports)
			ports = append(ports, guestproto.ListenPort{Port: int(port), Loopback: loopback})
		}
	}
	return ports
}

func asDev(ctx context.Context, dir, name string, args ...string) (string, error) {
	u, err := user.Lookup("dev")
	if err != nil {
		return "", err
	}
	cmd := proc{argv: append([]string{name}, args...), user: u, dir: dir}.cmd(ctx)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return out.String(), fmt.Errorf("%s", msg)
		}
		return out.String(), err
	}
	return out.String(), nil
}
