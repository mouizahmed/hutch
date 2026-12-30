package server

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestOutputABoxWritesIsNotAllHeld(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true}, rpc.Mux{
		api.BoxExec: func(_ context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
			for range heldOutputBytes>>20 + 8 {
				if err := out.Stdout(chunk); err != nil {
					return nil, err
				}
			}
			return rpc.ExitCode(0), nil
		},
	}, nil)
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_, err = s.execInBox(t.Context(), "b1", execHTTPRequest{Command: "yes"})
	if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "more than 64 MiB") {
		t.Fatalf("err = %v", err)
	}
}

func TestABoxsGitWorkIsNotSpooledWithoutEnd(t *testing.T) {
	defer func(n int) { maxBoxWork = n }(maxBoxWork)
	maxBoxWork = 1 << 20
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true}, rpc.Mux{
		api.BoxExec: func(_ context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
			return rpc.ExitCode(0), out.Stdout(make([]byte, 2<<20))
		},
	}, nil)
	box := api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	work, err := s.captureBoxWork(t.Context(), box, "", "", io.Discard)
	if err == nil {
		work.Close()
		os.Remove(work.Name())
	}
	if err == nil || !strings.Contains(err.Error(), "more than 1 MiB") {
		t.Fatalf("err = %v", err)
	}
}

func TestAnEventCannotDriveATerminal(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.store.event("b1", "verify", "CI failed: \x1b]52;c;aGk=\a")
	var got string
	if err := s.store.readDB.QueryRow(`SELECT message FROM events`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "CI failed: ]52;c;aGk=" {
		t.Fatalf("%q", got)
	}
}
