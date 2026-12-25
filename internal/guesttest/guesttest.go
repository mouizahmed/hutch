// Package guesttest stands in for a box's hutch-guest behind a fake machine.
package guesttest

import (
	"context"
	"encoding/json"
	"maps"
	"net"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// Streams adds box.guest to a fake machine's streams, unless they have one. It runs each command with
// mux's box.exec handler, or with streams' box.exec_in when it has input.
func Streams(mux rpc.Mux, streams rpc.Streams) rpc.Streams {
	out := rpc.Streams{}
	maps.Copy(out, streams)
	if out[api.BoxGuest] != nil {
		return out
	}
	out[api.BoxGuest] = func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
		var id api.IDParams
		if err := json.Unmarshal(params, &id); err != nil {
			return err
		}
		var req guestproto.Request
		if err := wire.Read(conn, &req); err != nil {
			return err
		}
		e := req.Exec
		if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil || e.Cancel {
			return err
		}
		p, err := json.Marshal(api.ExecParams{ID: id.ID, Argv: e.Argv, User: e.User, Dir: e.Dir, Env: e.Env, Timeout: e.Timeout})
		if err != nil {
			return err
		}
		if e.Stdin && streams[api.BoxExecIn] != nil {
			return streams[api.BoxExecIn](ctx, p, conn)
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			defer cancel()
			var in guestproto.Input
			for wire.Read(conn, &in) == nil {
			}
		}()
		send := func(typ guestproto.ResponseType) writer {
			return func(b []byte) (int, error) {
				return len(b), wire.Write(conn, guestproto.Response{Type: typ, Data: b})
			}
		}
		if mux[api.BoxExec] == nil {
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespError, Error: "no box.exec here"})
		}
		res, err := mux[api.BoxExec](ctx, p, rpc.NewOutWriters(send(guestproto.RespStdout), send(guestproto.RespStderr)))
		if err != nil {
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespError, Error: err.Error(), Code: rpc.KindOf(err)})
		}
		code, _ := res.(rpc.ExitCode)
		return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: int(code)})
	}
	return out
}

type writer func([]byte) (int, error)

func (w writer) Write(b []byte) (int, error) { return w(b) }
