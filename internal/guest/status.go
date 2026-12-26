//go:build linux

package guest

import (
	"bytes"
	"context"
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

// gitStatusDir holds the status poll's copy of the index.
const gitStatusDir = "/run/hutch-git"

// sessions counts open exec and terminal requests.
var sessions atomic.Int64

func status(p guestproto.StatusParams) guestproto.Status {
	st := guestproto.Status{Sessions: int(sessions.Load()) + waitingCommands()}
	st.Threads, st.Clients = defaultPTYManager.snapshot()
	st.Ports = listeningPorts()
	if p.Git {
		st.Git = gitStatus()
	}
	return st
}

// The work's lines count from the parent of the first commit no remote has
// (the empty tree when there is none), so pushed work stops counting. Text
// files only, and at most 500 new ones.
//
// It reads through a copy of the index in the directory $1, named after the
// index it was taken from, so it never locks or rewrites the repository's own and still
// doesn't reread unchanged files every time. Only update-index writes the copy:
// a status allowed to lock would also rewrite a submodule's index, as git drops
// GIT_INDEX_FILE there.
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

// gitStatus reads /workspace's repository, or nil when it has none.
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

// listeningPorts reads TCP sockets in LISTEN state from /proc/net/tcp{,6}.
func listeningPorts() []guestproto.ListenPort {
	// Not hutch-guest's own.
	return slices.DeleteFunc(listeningPortsFrom("/proc/net/tcp", "/proc/net/tcp6"),
		func(p guestproto.ListenPort) bool { return p.Port == guestproto.Port })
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

// asDev runs a command as user dev and returns its stdout; on failure the error
// includes stderr.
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
