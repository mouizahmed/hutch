//go:build linux

package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// hutch run --attach copies each file into the box as it is, to a folder of its
// own, and names them in the run.
func TestRunAttachesFiles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	copied := map[string]string{} // by path in the box
	var ran *api.RunParams
	old := openCommandServer
	t.Cleanup(func() { openCommandServer = old })
	openCommandServer = func(context.Context) (*yamux.Session, error) {
		a, b := net.Pipe()
		srv, err := yamux.Server(a, nil)
		if err != nil {
			return nil, err
		}
		go rpc.Serve(t.Context(), srv, rpc.Mux{}, rpc.Streams{
			api.BoxExecIn: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
				defer conn.Close()
				var p api.ExecParams
				if err := rpc.Decode(raw, &p); err != nil {
					return err
				}
				var data strings.Builder
				for in := (guestproto.Input{}); in.Type != guestproto.InputEOF; data.Write(in.Data) {
					in = guestproto.Input{}
					if err := wire.Read(conn, &in); err != nil {
						return err
					}
				}
				copied[p.Argv[4]] = data.String()
				return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit})
			},
			api.BoxRun: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
				defer conn.Close()
				return rpc.Decode(raw, &ran)
			},
		})
		return yamux.Client(b, nil)
	}

	dir := t.TempDir()
	file := func(name, data string, size int64) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if size > 0 {
			if err := os.Truncate(p, size); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	one, two := file("a/shot.png", "\x89PNG\x00\xff", 0), file("b/shot.png", "two", 0)
	if _, err := runHutch(t, "run", "b1", "fix this", "--attach", one, "--attach", two); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if ran == nil || ran.Prompt != "fix this" || len(ran.Attachments) != 2 || len(copied) != 2 {
		t.Fatalf("ran %+v with %q copied", ran, copied)
	}
	for i, want := range []string{"\x89PNG\x00\xff", "two"} {
		at := ran.Attachments[i]
		if copied[at] != want || path.Base(at) != "shot.png" || !regexp.MustCompile(`^/home/dev/\.hutch/attachments/\w{20,}/shot\.png$`).MatchString(at) {
			t.Errorf("%s has %q, want %q", at, copied[at], want)
		}
	}

	ran = nil
	clear(copied)
	eleven := []string{"run", "b1", "hi"}
	for range 11 {
		eleven = append(eleven, "--attach", one)
	}
	for want, args := range map[string][]string{
		"no-such":     {"run", "b1", "hi", "--attach", one, "--attach", filepath.Join(dir, "no-such")},
		"not a file":  {"run", "b1", "hi", "--attach", dir},
		"over 32 MiB": {"run", "b1", "hi", "--attach", file("big", "", 32<<20+1)},
		"at most 10":  eleven,
	} {
		if _, err := runHutch(t, args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want a refusal with %q", err, want)
		}
	}
	if ran != nil || len(copied) != 0 {
		t.Errorf("a refused run copied %q and ran %+v", copied, ran)
	}
}
