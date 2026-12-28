package keys

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestOpenAgainReplacesThePolicy(t *testing.T) {
	p := NewProxy()
	defer p.Shutdown()
	addr := "127.0.0.1:0"
	taken := false // as while hutchd starts a process
	p.listen = func(string, string) (net.Listener, error) {
		if taken {
			taken = false
			return nil, &net.OpError{Op: "listen", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
		}
		l, err := net.Listen("tcp", addr)
		if err == nil {
			addr = l.Addr().String()
		}
		return l, err
	}
	if err := p.Open("box", "ns", nil, EgressPolicy{Mode: EgressOpen}); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{}}
	get := func() int {
		t.Helper()
		resp, err := client.Get("http://" + addr + "/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	get() // leaves a connection open
	before := p.listeners["ns"]
	taken = true
	if err := p.Open("box", "ns", nil, EgressPolicy{Mode: EgressDeny}); err != nil {
		t.Fatal(err)
	}
	get()
	if h := p.listeners["ns"].(served).srv.Handler.(*boxHandler); h.egress.Mode != EgressDeny || p.listeners["ns"] == before {
		t.Fatalf("policy after reopening = %q", h.egress.Mode)
	}
	p.Close("ns")
	if _, err := client.Get("http://" + addr + "/"); err == nil {
		t.Fatal("still served after Close")
	}
}

// A tunnel outlives the HTTP server that made it unless it is closed by hand.
func TestTighterPolicyClosesTunnels(t *testing.T) {
	p := NewProxy()
	defer p.Shutdown()
	var addr string
	p.listen = func(string, string) (net.Listener, error) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			addr = l.Addr().String()
		}
		return l, err
	}
	// A login's host is answered by the proxy itself, so no upstream is dialed.
	p.table = Table{Logins: []Login{{Name: "x", Adapter: "x", Hosts: []string{"login.test"}}}, Grants: map[string][]string{"box": {"x"}}}
	if err := p.Open("box", "ns", nil, EgressPolicy{Mode: EgressOpen}); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "CONNECT login.test:443 HTTP/1.1\r\nHost: login.test:443\r\n\r\n")
	r := bufio.NewReader(conn)
	if resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect}); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	if err := p.Open("box", "ns", nil, EgressPolicy{Mode: EgressDeny}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadByte(); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("the tunnel is still open under the old policy")
	}
}
