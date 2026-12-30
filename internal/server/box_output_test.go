package server

import (
	"context"
	"encoding/json"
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
