package keys

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func openLimited(t *testing.T) (addr string) {
	p := NewProxy()
	t.Cleanup(p.Shutdown)
	p.listen = func(string, string) (net.Listener, error) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			addr = l.Addr().String()
		}
		return l, err
	}
	if err := p.Open("b", "ns", nil, EgressPolicy{Mode: EgressDeny}); err != nil {
		t.Fatal(err)
	}
	return addr
}

// ask sends a CONNECT the box's policy refuses, with pad bytes of header.
func ask(c net.Conn, pad int) (int, error) {
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nX-A: "+strings.Repeat("a", pad)+"\r\n\r\n"); err != nil {
		return 0, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, nil
}

func TestABoxHoldsOnlySoMuchOfItsProxy(t *testing.T) {
	addr := openLimited(t)
	dial := func() net.Conn {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	if code, err := ask(dial(), maxHeaderBytes+8<<10); err != nil || code != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("a long header: %d %v", code, err)
	}
	// The server takes a moment to close what it refused.
	time.Sleep(time.Second)
	var held []net.Conn
	for range maxBoxConns {
		held = append(held, dial())
	}
	if code, err := ask(dial(), 0); err == nil {
		t.Fatalf("a connection past the box's share was answered %d", code)
	}
	for _, c := range held {
		c.Close()
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		code, err := ask(dial(), 0)
		if err == nil && code == http.StatusForbidden {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after closing them: %d %v", code, err)
		}
	}
}
