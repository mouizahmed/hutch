package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// ErrOldMachine is the answer of a machine that serves no /v1 over the session.
var ErrOldMachine = errors.New("the machine's hutchd is older than this command: hutch machine upgrade")

// V1 is a client of the machine's /v1 API over sess.
func V1(sess *yamux.Session) *apiclient.Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		// The transport closes the connection when a request is canceled.
		conn, err := rpc.OpenStream(context.WithoutCancel(ctx), sess, api.V1, struct{}{})
		return &v1Conn{Conn: conn}, err
	}
	return apiclient.New("http://localhost", "", apiclient.WithHTTPClient(&http.Client{
		Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true},
	}))
}

// v1Conn is a stream that turns into HTTP after the machine's first frame. The
// request is sent without waiting for it, which would cost a round trip.
type v1Conn struct {
	net.Conn
	ready bool
}

func (c *v1Conn) Read(b []byte) (int, error) {
	if !c.ready {
		var f rpc.Frame
		if err := wire.ReadMax(c.Conn, &f, wire.MaxRPCFrame); err != nil {
			return 0, fmt.Errorf("the machine: %w", err)
		}
		if f.Type == rpc.FrameError {
			return 0, ErrOldMachine
		}
		c.ready = true
	}
	return c.Conn.Read(b)
}
