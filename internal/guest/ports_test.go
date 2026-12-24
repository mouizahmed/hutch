//go:build linux

package guest

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// The TCP listener for a box's ports takes port dials with the token of the
// box's last start, and nothing else (HUTCH-341).
func TestPortListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go servePorts(t.Context(), ln)
	app, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	port := app.Addr().(*net.TCPAddr).Port
	defer portToken.Store(nil)

	client := func(token string) *guestproto.Client {
		return &guestproto.Client{Addr: ln.Addr().String(), Token: token}
	}
	refused := func(token string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if c, err := client(token).DialPort(ctx, port); err == nil {
			c.Close()
			t.Errorf("token %q got in", token)
		}
	}
	refused("") // before the box's first start
	first, second := "first", "second"
	portToken.Store(&first)
	refused("")
	refused("other")
	c, err := client(first).DialPort(t.Context(), port)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := client(first).Hello(t.Context()); err == nil || !strings.Contains(err.Error(), "dial requests only") {
		t.Errorf("hello over the port listener: %v", err)
	}
	portToken.Store(&second)
	refused(first)
}
