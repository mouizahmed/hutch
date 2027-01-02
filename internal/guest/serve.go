//go:build linux

package guest

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdlayher/vsock"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
	"github.com/mouizahmed/hutch/internal/wire"
)

// ListenAndServe serves on vsock (Firecracker boxes), on TCP when listen is
// "tcp:ADDR" (gVisor boxes, which have no vsock; clients present the token), or on
// a Unix socket when listen is "unix:PATH" (the protocol compatibility tests).
func ListenAndServe(ctx context.Context, listen string) error {
	var ln net.Listener
	var err error
	token := os.Getenv(TokenEnv)
	if path, ok := strings.CutPrefix(listen, "unix:"); ok {
		ln, err = net.Listen("unix", path)
	} else if addr, ok := strings.CutPrefix(listen, "tcp:"); ok {
		if token == "" {
			return fmt.Errorf("listening on TCP needs %s", TokenEnv)
		}
		ln, err = net.Listen("tcp", addr)
	} else {
		// From the start, so that no program of the box's can take the port first.
		if err := listenPorts(ctx, fmt.Sprintf(":%d", guestproto.Port)); err != nil {
			log.Printf("ports: %v", err)
		}
		ln, err = vsock.Listen(guestproto.Port, nil)
	}
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	go restoreThreads()
	go showPointer(DesktopRuntimeDir, "/tmp/.X11-unix/X1", pointerStays)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if _, ok := ln.(*net.TCPListener); ok {
			go func() {
				if checkToken(conn, token) {
					handle(ctx, conn, "")
				}
			}()
			continue
		}
		go handle(ctx, conn, "")
	}
}

// portToken is what the host presents to reach the box's ports over TCP. A
// Firecracker box has none until the host restores it, which every start does.
var portToken atomic.Pointer[string]

// listenPorts serves connections to the box's ports over TCP, which a save leaves
// open as it doesn't a vsock one. It takes nothing but those.
func listenPorts(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	go servePorts(ctx, ln)
	return nil
}

func servePorts(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			token := portToken.Load()
			if token == nil {
				conn.Close()
				return
			}
			if checkToken(conn, *token) {
				handle(ctx, conn, guestproto.TypeDial)
			}
		}()
	}
}

func checkToken(conn net.Conn, token string) bool {
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := guestproto.ReadLine(conn)
	conn.SetReadDeadline(time.Time{})
	got, ok := strings.CutPrefix(line, "TOKEN ")
	if err != nil || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
		conn.Close()
		return false
	}
	if _, err := conn.Write([]byte("OK hutch-guest\n")); err != nil {
		conn.Close()
		return false
	}
	return true
}

type responder struct {
	mu   sync.Mutex
	conn net.Conn
}

func (r *responder) send(resp guestproto.Response) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return wire.Write(r.conn, resp)
}

func (r *responder) fail(err error) {
	r.send(guestproto.Response{Type: guestproto.RespError, Error: err.Error(), Code: rpc.KindOf(err)})
}

var open = struct {
	sync.Mutex
	conns map[net.Conn]bool
}{conns: map[net.Conn]bool{}}

func track(conn net.Conn, on bool) {
	open.Lock()
	defer open.Unlock()
	if on {
		open.conns[conn] = true
	} else {
		delete(open.conns, conn)
	}
}

func closeOthers(keep net.Conn) {
	open.Lock()
	defer open.Unlock()
	for c := range open.conns {
		if c != keep {
			c.Close()
		}
	}
}

func handle(ctx context.Context, conn net.Conn, only guestproto.RequestType) {
	defer conn.Close()
	var req guestproto.Request
	if err := wire.Read(conn, &req); err != nil {
		log.Printf("read request: %v", err)
		return
	}
	r := &responder{conn: conn}
	if only != "" && req.Type != only {
		r.fail(fmt.Errorf("this connection takes %s requests only", only))
		return
	}
	if err := serve(ctx, conn, r, req); err != nil {
		r.fail(err)
	}
}

func session(conn net.Conn) func() {
	sessions.Add(1)
	track(conn, true)
	return func() {
		track(conn, false)
		sessions.Add(-1)
	}
}

// A desktop's viewer isn't a session; hutchd counts it if the desktop can't say more.
func forwarded(conn net.Conn, port int) func() {
	if port != guestproto.DesktopPort {
		return session(conn)
	}
	viewers.Add(1)
	track(conn, true)
	return func() {
		track(conn, false)
		viewers.Add(-1)
	}
}

// serve answers req; an error it returns is the reply. Status and thread
// requests are quick questions, attached terminals count as clients, and the
// rest are sessions.
func serve(ctx context.Context, conn net.Conn, r *responder, req guestproto.Request) error {
	switch req.Type {
	case guestproto.TypeStatus:
		var p guestproto.StatusParams
		if req.Status != nil {
			p = *req.Status
		}
		st := status(p)
		return r.send(guestproto.Response{Type: guestproto.RespStatus, Status: &st})
	case guestproto.TypeThread:
		if req.Thread == nil {
			return errors.New("thread request without an operation")
		}
		ts, err := defaultPTYManager.handleOp(*req.Thread)
		if err != nil {
			return err
		}
		if ts == nil {
			return r.send(guestproto.Response{Type: guestproto.RespOK})
		}
		return r.send(guestproto.Response{Type: guestproto.RespThread, Thread: ts})
	case guestproto.TypeAttach:
		if req.Attach == nil {
			return errors.New("attach request without parameters")
		}
		track(conn, true)
		defer track(conn, false)
		return defaultPTYManager.attach(conn, *req.Attach)
	case guestproto.TypeHello:
		defer session(conn)()
		return r.send(guestproto.Response{Type: guestproto.RespHello, Version: guestproto.Version, Guest: version.String()})
	case guestproto.TypeDial:
		if req.Dial == nil {
			return errors.New("dial request without a port")
		}
		defer forwarded(conn, req.Dial.Port)()
		dial(conn, *req.Dial)
		return nil
	case guestproto.TypePTY:
		if req.PTY == nil || len(req.PTY.Argv) == 0 {
			return errors.New("pty request without a command")
		}
		defer session(conn)()
		return runPTY(conn, *req.PTY)
	case guestproto.TypeRestore:
		if req.Restore == nil {
			return errors.New("restore request without body")
		}
		defer session(conn)()
		// Connections from before a sleep look open but their host is gone, and
		// their terminals would count as watched forever.
		closeOthers(conn)
		if t := req.Restore.PortToken; t != "" {
			portToken.Store(&t)
		}
		copied, err := restore(*req.Restore)
		restoredCommands(copied)
		if err != nil {
			return err
		}
		return r.send(guestproto.Response{Type: guestproto.RespOK})
	case guestproto.TypeFiles:
		if req.Files == nil {
			return errors.New("files request without body")
		}
		defer session(conn)()
		if err := writeFiles(*req.Files); err != nil {
			return err
		}
		return r.send(guestproto.Response{Type: guestproto.RespOK})
	case guestproto.TypeExec:
		if req.Exec == nil || req.Exec.ID == "" || len(req.Exec.Argv) == 0 {
			return errors.New("exec request without a command")
		}
		track(conn, true)
		defer track(conn, false)
		return serveCommand(ctx, conn, r, *req.Exec, func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
			return execute(ctx, *req.Exec, stdin, stdout, stderr)
		})
	}
	return fmt.Errorf("unsupported request type %q", req.Type)
}
