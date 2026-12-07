//go:build linux

package guest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// sessions counts open exec and terminal requests.
var sessions atomic.Int64

func status(p guestproto.StatusParams) (guestproto.Status, error) {
	st := guestproto.Status{Sessions: int(sessions.Load())}
	threads, clients, viewers := defaultPTYManager.snapshot()
	st.Threads = threads
	st.Clients = clients
	st.Viewers = viewers
	st.Ports = listeningPorts()
	if p.Git {
		st.Git = gitStatus()
	}
	return st, nil
}

// gitStatus reads /workspace's repository, or nil when it has none.
func gitStatus() *guestproto.GitStatus {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// The work's lines count from the parent of the first commit no remote has
	// (the empty tree when there is none), so pushed work stops counting. Text
	// files only, and at most 500 new ones.
	out, err := asDev(ctx, "/workspace", "sh", "-c", `export GIT_OPTIONAL_LOCKS=0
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
} | awk '$1 != "-" { a += $1; d += $2 } END { print a + 0, d + 0 }'`)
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
	return listeningPortsFrom("/proc/net/tcp", "/proc/net/tcp6")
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
	cmd := exec.CommandContext(ctx, lookPath(name, u.HomeDir), args...)
	cmd.Dir = dir
	cmd.Env = append([]string{userPath(u.HomeDir), "HOME=" + u.HomeDir, "USER=dev"}, machineEnv()...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential(u)}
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
