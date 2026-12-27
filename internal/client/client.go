// Package client connects the CLI to hutchd, locally or over SSH.
package client

import (
	"bytes"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
)

// Socket is hutchd's API socket on its machine.
const Socket = "/run/hutch/api.sock"

// Dial connects to hutchd on this machine through its socket, or, when sshTarget
// is set, by running `hutchd api` on that host over SSH.
func Dial(sshTarget, socketPath string) (*yamux.Session, error) {
	return dial(sshTarget, socketPath, false)
}

// DialFresh is like Dial, but bypasses any pre-existing SSH ControlMaster socket
// so group membership changes (such as after `usermod -aG hutch`) take effect
// immediately.
func DialFresh(sshTarget, socketPath string) (*yamux.Session, error) {
	return dial(sshTarget, socketPath, true)
}

func dial(sshTarget, socketPath string, fresh bool) (*yamux.Session, error) {
	var conn io.ReadWriteCloser
	if sshTarget == "" {
		c, err := net.Dial("unix", socketPath)
		if err != nil {
			return nil, err
		}
		conn = c
	} else {
		c, err := sshConn(sshTarget, fresh)
		if err != nil {
			return nil, err
		}
		conn = c
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = nil
	cfg.Logger = log.New(io.Discard, "", 0)
	return yamux.Client(conn, cfg)
}

// SSHKeyPath is Hutch's key for reaching boxes over SSH (hutch ssh-config).
func SSHKeyPath() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "hutch", "ssh", "id_ed25519")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "hutch", "ssh", "id_ed25519")
}

func sshConn(target string, fresh bool) (io.ReadWriteCloser, error) {
	sshStderr.Reset()
	args := []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}
	if fresh {
		args = append(args, "-o", "ControlMaster=no", "-o", "ControlPath=none")
	}
	args = append(args, "--", target, "hutchd", "api")
	cmd := exec.Command("ssh", args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	cmd.Stderr = &sshStderr
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, err
	}
	return &pipeConn{r: stdout, w: stdin, cmd: cmd}, nil
}

// sshStderr keeps what ssh and hutchd api said, for when the connection fails.
var sshStderr lockedBuffer

const maxSSHStderr = 16 << 10

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rem := maxSSHStderr - l.b.Len(); rem > 0 {
		if len(p) > rem {
			l.b.Write(p[:rem])
		} else {
			l.b.Write(p)
		}
	}
	return len(p), nil
}

// SSHError is what ssh or hutchd api printed before a connection closed.
func SSHError() string {
	sshStderr.mu.Lock()
	defer sshStderr.mu.Unlock()
	return strings.TrimSpace(sshStderr.b.String())
}

// pipeConn presents an SSH child process's stdio as an io.ReadWriteCloser for yamux.
type pipeConn struct {
	r         io.ReadCloser
	w         io.WriteCloser
	cmd       *exec.Cmd
	closeOnce sync.Once
}

func (p *pipeConn) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeConn) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeConn) Close() error {
	p.closeOnce.Do(func() {
		p.w.Close()
		p.r.Close()
		if p.cmd.Process != nil {
			p.cmd.Process.Kill()
		}
		p.cmd.Wait()
	})
	return nil
}

// starting reports whether systemd has hutchd starting or running, so a socket
// that refuses is one it hasn't opened yet (a restart, like an upgrade's).
var starting = func() bool {
	out, _ := exec.Command("systemctl", "is-active", "hutchd").Output()
	s := strings.TrimSpace(string(out))
	return s == "active" || s == "activating" || s == "reloading"
}

// dialRetry is how long Bridge waits for a starting hutchd's socket.
var dialRetry = 15 * time.Second

// Bridge connects stdin/stdout to hutchd's socket; it is what `hutchd api` runs.
func Bridge(socketPath string) error { return bridge(socketPath, os.Stdin, os.Stdout) }

func bridge(socketPath string, in io.Reader, out io.Writer) error {
	conn, err := net.Dial("unix", socketPath)
	for deadline := time.Now().Add(dialRetry); err != nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) &&
		time.Now().Before(deadline) && starting(); {
		time.Sleep(200 * time.Millisecond)
		conn, err = net.Dial("unix", socketPath)
	}
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("not running here: sudo systemctl start hutchd (journalctl -u hutchd says why it stopped)")
	case errors.Is(err, os.ErrPermission):
		return errors.New("this user can't reach hutchd yet: it's in the hutch group from its next login (or run hutch setup again)")
	case err != nil:
		return err
	}
	defer conn.Close()
	go func() {
		io.Copy(conn, in)
		if uc, ok := conn.(*net.UnixConn); ok {
			uc.CloseWrite()
		}
	}()
	io.Copy(out, conn)
	return nil
}
