package keys

import (
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
)

// A live network change opens a box's proxy again, on the same port.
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
