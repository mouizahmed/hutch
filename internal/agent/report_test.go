//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/worker"
)

// A sleeping box is reported once for each change of its record, by this hutchd
// or another (hutchd box …), uploaded or not.
func TestSleepingBoxReportedOnChange(t *testing.T) {
	w := &worker.Worker{Root: t.TempDir()}
	dir := filepath.Join(w.Root, "boxes", "x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	record := func(json string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "box.json"), []byte(json), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	left, right := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	lead, err := yamux.Server(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	defer lead.Close()
	var got []api.BoxReport
	go rpc.Serve(context.Background(), lead, rpc.Mux{api.WorkerReport: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
		var r api.Report
		err := rpc.Decode(params, &r)
		got = r.Boxes
		return nil, err
	}}, nil)
	var server atomic.Pointer[yamux.Session]
	server.Store(sess)
	m := newMonitor(w, &uploader{})
	check := func(want int, rev int64) {
		t.Helper()
		got = nil
		m.check(t.Context(), &server)
		if len(got) != want || want > 0 && got[0].Box.Rev != rev {
			t.Fatalf("reported %+v, want %d at rev %d", got, want, rev)
		}
	}
	record(`{"id":"x","state":"asleep","rev":1}`)
	check(1, 1)
	check(0, 0)
	record(`{"id":"x","state":"archived","rev":2}`)
	check(1, 2)
}
