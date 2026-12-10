package client

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Bridge waits for the socket of a hutchd systemd is starting, as right after an
// upgrade restarts it, and fails at once when hutchd is stopped (MOU-147).
func TestBridgeWaitsForStartingHutchd(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "api.sock")
	defer func(f func() bool, d time.Duration) { starting, dialRetry = f, d }(starting, dialRetry)

	starting, dialRetry = func() bool { return false }, 5*time.Second
	begin := time.Now()
	if err := Bridge(sock); err == nil || !strings.Contains(err.Error(), "not running here") || time.Since(begin) > time.Second {
		t.Fatalf("stopped hutchd: %v after %s", err, time.Since(begin))
	}

	starting = func() bool { return true }
	go func() {
		time.Sleep(500 * time.Millisecond)
		l, err := net.Listen("unix", sock)
		if err != nil {
			return
		}
		c, err := l.Accept()
		if err == nil {
			c.Close()
		}
		l.Close()
	}()
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	os.Stdin, _ = os.Open(os.DevNull)
	if err := Bridge(sock); err != nil {
		t.Fatalf("starting hutchd: %v", err)
	}
}
