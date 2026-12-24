package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// cliCaller marks a request that came over the CLI's own socket or SSH, which
// acts with the machine's full authority. Nothing from the network can set it.
type cliCaller struct{}

// v1Stream serves /v1 on a CLI's stream, so a command runs the same handler the
// Console does rather than an RPC method of its own.
func (s *Server) v1Stream(ctx context.Context, _ json.RawMessage, conn net.Conn) error {
	// Says the method is there, before the stream turns into HTTP.
	if err := wire.WriteMax(conn, rpc.Frame{Type: rpc.FrameResult}, wire.MaxRPCFrame); err != nil {
		return nil
	}
	l := &oneConn{conn: conn, done: make(chan struct{})}
	srv := &http.Server{
		Handler:           s.HTTPHandler(),
		ReadHeaderTimeout: time.Minute,
		BaseContext: func(net.Listener) context.Context {
			return context.WithValue(ctx, cliCaller{}, &api.APIToken{Name: "hutch", Scopes: []string{"admin"}})
		},
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed || state == http.StateHijacked {
				l.Close()
			}
		},
	}
	// Serve returns once the one connection has closed.
	_ = srv.Serve(l)
	return nil
}

// oneConn is a listener of a single connection.
type oneConn struct {
	conn     net.Conn
	accepted bool
	done     chan struct{}
	once     sync.Once
}

func (l *oneConn) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.conn, nil
	}
	<-l.done
	return nil, errors.New("closed")
}

func (l *oneConn) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *oneConn) Addr() net.Addr { return l.conn.LocalAddr() }
