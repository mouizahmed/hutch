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
// core.checkStat: a gVisor box's files have new inode numbers after a wake or
// in a copy, and this poll never writes the index, so comparing them would
// reread every file each time.
const gitStatusScript = boxgit.ReadOnlyShell + `export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_1=core.checkStat GIT_CONFIG_VALUE_1=minimal
git rev-parse --git-dir >/dev/null 2>&1 || exit 3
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
	out, err := asDev(ctx, "/workspace", "sh", "-c", gitStatusScript)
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
