package server

// The lead keeps bare mirrors of the repositories it fetches for boxes that
// can't. An environment names their addresses and whoever answers there sends
// what they like, so Git runs as a user that owns one mirror and nothing else,
// reaches only public addresses, and is bounded in time, memory and disk.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// remoteURL is where a repository is fetched from outside a box.
var remoteURL = func(repo string) string { return "https://" + repo + ".git" }

// How the lead reaches a repository and watches it, which tests change.
var (
	leadDial      = keys.PublicDial
	leadCA        string // trusted instead of the system's authorities
	leadProtocols = "https"
	leadStall     = 60 // seconds a fetch may get under 1000 bytes a second
	leadDisk      = diskOf
)

// gitUser is the user and group the lead's Git runs as when hutchd is root. It
// has no account, and owns nothing but the mirrors.
const gitUser = 0x48555443

// fetchTimeout ends a fetch that keeps just fast enough never to stall.
const fetchTimeout = 30 * time.Minute

// CloseRoot shuts the machine's other users out of hutchd's data directory, and
// so out of every box's, template's and image's disk, memory and console under
// it, however those files are made. On a machine without a disk of its own for
// them, hutch setup keeps the whole directory in the file <root>.img. Git, which
// works in mirrors/, passes through by its group. Only root can set that up, and
// only root makes those files.
func CloseRoot(root string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	if err := os.MkdirAll(root, 0o710); err != nil {
		return err
	}
	if err := os.Chown(root, 0, gitUser); err != nil {
		return err
	}
	if err := os.Chmod(root+".img", 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Chmod(root, 0o710)
}

// mirrorRoot is beside the state directory, which only root can enter.
func (s *Server) mirrorRoot() string { return filepath.Join(filepath.Dir(s.cfg.Dir), "mirrors") }

// mirrorDir holds the mirrors of an environment's repositories.
func (s *Server) mirrorDir(environment string) string {
	return filepath.Join(s.mirrorRoot(), environment)
}

func (s *Server) mirrorPath(environment, repo string) string {
	return filepath.Join(s.mirrorDir(environment), fmt.Sprintf("%x.git", sha256.Sum256([]byte(repo))))
}

// removeMirrors removes the mirrors of the repositories in gone that aren't in
// kept: those that left the environment.
func (s *Server) removeMirrors(environment string, gone, kept []api.EnvironmentRepo) error {
	for _, r := range gone {
		if slices.ContainsFunc(kept, func(k api.EnvironmentRepo) bool { return k.Repo == r.Repo }) {
			continue
		}
		mirror := s.mirrorPath(environment, r.Repo)
		unlock := s.mirrors.lock(mirror)
		err := os.RemoveAll(mirror)
		unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// makeMirror makes the directory of a mirror, Git's to write. Its parents are
// root's, so Git can pass through them and can't put anything else in its place.
func (s *Server) makeMirror(mirror string) error {
	for _, dir := range []string{s.mirrorRoot(), filepath.Dir(mirror)} {
		if err := os.MkdirAll(dir, 0o711); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o711); err != nil {
			return err
		}
	}
	if err := os.Mkdir(mirror, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(mirror, gitUser, gitUser)
}

// mirrorGit is git on a mirror, with none of hutchd's environment, user or
// configuration. What it says is in the returned buffer.
func (s *Server) mirrorGit(ctx context.Context, mirror string, args ...string) (*exec.Cmd, *capped) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", mirror}, args...)...)
	cmd.Dir = mirror
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + mirror, "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=" + leadProtocols, "NO_PROXY="}
	if leadCA != "" {
		cmd.Env = append(cmd.Env, "GIT_SSL_CAINFO="+leadCA)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: gitUser, Gid: gitUser}
	}
	// Git's helpers hold its pipes: they end with it.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	said := &capped{max: maxMessage}
	cmd.Stderr = said
	return cmd, said
}

// readMirror is what git on a mirror writes, given input.
func (s *Server) readMirror(ctx context.Context, mirror, input string, args ...string) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, said := s.mirrorGit(ctx, mirror, args...)
	out := &capped{max: 4 * maxBoxOutput, full: cancel}
	cmd.Stdin, cmd.Stdout = strings.NewReader(input), out
	err := cmd.Run()
	if out.over {
		err = fmt.Errorf("git %s wrote too much", args[0])
	}
	if err != nil {
		return "", withOutput(err, said.String())
	}
	return out.String(), nil
}

// fetchMirror brings a mirror of repo up to date and returns its branches and
// tags, one "object ref" a line, and the name of its default branch.
func (s *Server) fetchMirror(ctx context.Context, mirror, repo string) (refs, head string, err error) {
	unlock, err := s.mirrors.lockContext(ctx, mirror)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	cfg, err := s.settings()
	if err != nil {
		return "", "", err
	}
	reserve := cfg.Percent("machine.disk_reserve") / 100
	if err := s.makeMirror(mirror); err != nil {
		return "", "", err
	}
	// What this made after its environment's delete had removed them.
	if environment := filepath.Dir(mirror); s.store.removed(api.Box{Environment: filepath.Base(environment)}) {
		return "", "", cmp.Or(os.RemoveAll(environment), errEnvironmentGone)
	}
	full := rpc.Errorf(rpc.Unavailable, "the lead's disk is below machine.disk_reserve: free space there")
	if !diskAboveReserve(leadDisk(mirror), reserve) {
		return "", "", full
	}
	if _, err := s.readMirror(ctx, mirror, "", "init", "-q", "--bare"); err != nil {
		return "", "", err
	}
	proxy, stop, err := publicProxy()
	if err != nil {
		return "", "", err
	}
	defer stop()

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	ctx, abort := context.WithCancelCause(ctx)
	watched := make(chan struct{})
	defer func() {
		abort(nil)
		<-watched
	}()
	go func() {
		defer close(watched)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
				if !diskAboveReserve(leadDisk(mirror), reserve) {
					abort(full)
				}
			}
		}
	}()
	remote := []string{"-c", "http.proxy=" + proxy,
		"-c", "http.lowSpeedLimit=1000", "-c", fmt.Sprintf("http.lowSpeedTime=%d", leadStall)}
	// The default branch is asked for alongside the fetch, which doesn't say.
	symref, symSaid := s.mirrorGit(ctx, mirror, append(remote, "ls-remote", "--symref", remoteURL(repo), "HEAD")...)
	asked := &capped{max: maxMessage}
	symref.Stdout = asked
	symErr := make(chan error, 1)
	go func() { symErr <- symref.Run() }()
	// Nothing is ever collected: a box may be reading objects from the mirror.
	cmd, said := s.mirrorGit(ctx, mirror, append(remote,
		"-c", "gc.auto=0", "-c", "maintenance.auto=false",
		"fetch", "-q", "--prune", "--no-write-fetch-head", remoteURL(repo), "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")...)
	err = cmd.Run()
	cause := context.Cause(ctx)
	if err != nil {
		abort(nil) // the fetch says why: the other has nothing to add
	}
	headErr := <-symErr
	if err != nil {
		removeUnfinished(mirror)
		if cause != nil {
			return "", "", cause
		}
		return "", "", refused(withOutput(err, said.String()), said.String())
	}
	if headErr != nil {
		return "", "", refused(withOutput(headErr, symSaid.String()), symSaid.String())
	}
	for line := range strings.Lines(asked.String()) {
		if ref, ok := strings.CutPrefix(strings.TrimSpace(line), "ref: refs/heads/"); ok {
			head, _ = strings.CutSuffix(ref, "\tHEAD")
		}
	}
	refs, err = s.readMirror(ctx, mirror, "", "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
	// A name that isn't one of its branches is nothing to point at.
	if !strings.Contains(refs, " refs/heads/"+head+"\n") {
		head = ""
	}
	return refs, head, err
}

// removeUnfinished removes what a fetch that was stopped left half written.
func removeUnfinished(mirror string) {
	filepath.WalkDir(filepath.Join(mirror, "objects"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), "tmp_") {
			os.Remove(path)
		}
		return nil
	})
}

// diskOf is the size and free space of the filesystem path is on, zero when it
// can't be read.
func diskOf(path string) api.Disk {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return api.Disk{}
	}
	return api.Disk{Total: int64(st.Blocks) * int64(st.Bsize), Free: int64(st.Bavail) * int64(st.Bsize)}
}

// publicProxy serves HTTPS tunnels on loopback, to public addresses only, until
// stopped. Every address is checked as it's dialed, redirects' too. Anyone on
// the machine could dial the same, so it takes no password.
func publicProxy() (url string, stop func(), err error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "HTTPS only", http.StatusForbidden)
			return
		}
		up, err := leadDial(r.Context(), "tcp", r.Host)
		if err != nil {
			status := http.StatusBadGateway
			// The dialer's refusal, not a host that's down.
			if strings.Contains(err.Error(), "is not reachable") {
				status = http.StatusForbidden
			}
			http.Error(w, err.Error(), status)
			return
		}
		defer up.Close()
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		defer context.AfterFunc(ctx, func() { conn.Close(); up.Close() })()
		if _, err := conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { io.Copy(up, buf.Reader); done <- struct{}{} }()
		go func() { io.Copy(conn, up); done <- struct{}{} }()
		<-done
	})}
	go srv.Serve(l)
	return "http://" + l.Addr().String(), func() { cancel(); srv.Close() }, nil
}

// capped keeps the first max bytes written to it and drops the rest, calling
// full once when there is more.
type capped struct {
	buf  bytes.Buffer
	max  int
	full func()
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	if room := c.max - c.buf.Len(); n > room {
		p = p[:max(room, 0)]
		if !c.over && c.full != nil {
			c.full()
		}
		c.over = true
	}
	c.buf.Write(p)
	return n, nil
}

func (c *capped) String() string { return c.buf.String() }
