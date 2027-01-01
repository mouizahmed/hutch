//go:build linux

package guest

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

func TestListeningPortsReallocAndDedup(t *testing.T) {
	dir := t.TempDir()
	tcp4 := filepath.Join(dir, "tcp")
	tcp6 := filepath.Join(dir, "tcp6")

	var b4 strings.Builder
	b4.WriteString("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n")
	for i := 0; i < 35; i++ {
		port := 8000 + i
		fmt.Fprintf(&b4, "%4d: 0100007F:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 1 1 0 0 0 0 -1\n", i, port)
	}
	fmt.Fprintf(&b4, "  99: 00000000:%04X 00000000:0000 01 00000000:00000000 00:00000000 00000000 0 0 1 1 0 0 0 0 -1\n", 9999)
	if err := os.WriteFile(tcp4, []byte(b4.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	var b6 strings.Builder
	b6.WriteString("  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n")
	for _, port := range []int{8000, 8001, 8002} {
		fmt.Fprintf(&b6, "   0: 00000000000000000000000000000000:%04X 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 1 1 0 0 0 0 -1\n", port)
	}
	fmt.Fprintf(&b6, "   1: 00000000000000000000000001000000:%04X 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 1 1 0 0 0 0 -1\n", 8003)
	if err := os.WriteFile(tcp6, []byte(b6.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	ports := listeningPortsFrom(tcp4, tcp6)
	if len(ports) != 35 {
		t.Fatalf("got %d ports, want 35", len(ports))
	}
	byPort := map[int]bool{}
	for _, p := range ports {
		byPort[p.Port] = p.Loopback
	}
	for _, port := range []int{8000, 8001, 8002} {
		if byPort[port] {
			t.Errorf("port %d: got Loopback=true, want false (wildcard in tcp6)", port)
		}
	}
	for port := 8003; port < 8035; port++ {
		if !byPort[port] {
			t.Errorf("port %d: got Loopback=false, want true", port)
		}
	}
}

func TestParseFstabBinds(t *testing.T) {
	fstab := `
# comment line
UUID=1234 / ext4 defaults 0 1
/mnt/data /workspace/data none bind 0 0
/var/cache/pkg /opt/cache none defaults,bind,ro 0 0
relative/src /abs/dst none bind 0 0
/abs/src relative/dst none bind 0 0
/a /b none nobind 0 0
/short/line /only/three none
/trailing/slash/ /clean/dst/ none bind 0 0
`
	got := parseFstabBinds(fstab)
	want := []fstabBind{
		{src: "/mnt/data", dst: "/workspace/data"},
		{src: "/var/cache/pkg", dst: "/opt/cache"},
		{src: "/trailing/slash", dst: "/clean/dst"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d binds (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("bind %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestADesktopConnectionIsNoSession(t *testing.T) {
	conn, other := net.Pipe()
	defer conn.Close()
	defer other.Close()
	before := sessions.Load()
	for port, want := range map[int]int64{guestproto.DesktopPort: 0, 3000: 1} {
		done := forwarded(conn, port)
		if got := sessions.Load() - before; got != want {
			t.Errorf("a connection to %d is %d sessions, want %d", port, got, want)
		}
		done()
	}
}
