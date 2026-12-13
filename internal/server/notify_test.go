package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A worker's refused-snapshot wake reaches both the event log and notify.command,
// once; the next report carries no cold wakes. The reason is untrusted shell text.
func TestReportColdWakeNotifies(t *testing.T) {
	for _, connected := range []bool{true, false} {
		t.Run(map[bool]string{true: "machine name", false: "worker ID"}[connected], func(t *testing.T) {
			s := newTestServer(t)
			machine := "w1"
			if connected {
				machine = "test-machine"
				serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: machine, Online: true}, rpc.Mux{})
			}
			out := filepath.Join(t.TempDir(), "notified")
			if _, _, err := s.store.putConfig("user", 0, "version = 1\nnotify.command = 'printf \"%s\\n\" \"$HUTCH_EVENT|$HUTCH_BOX|$HUTCH_TITLE|$HUTCH_MESSAGE\" >> "+out+"'\n"); err != nil {
				t.Fatal(err)
			}
			reason := "this machine refused the memory snapshot: firecracker PUT /snapshot/load: 400: $(exit 1) `exit 1` \"bad vmstate\""
			report := api.Report{WokeCold: []api.ColdWake{{Box: "b", Reason: reason}}}
			for _, r := range []api.Report{report, {}} {
				raw, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), raw, nil); err != nil {
					t.Fatal(err)
				}
			}
			msg := "b's processes restarted from its disk on " + machine + " because this machine refused its memory snapshot: " + reason
			events := eventsOf(t, s, "b")
			if len(events) != 1 || events[0].Kind != "woke-cold" || events[0].Message != msg {
				t.Fatalf("events = %+v; want one woke-cold with %q", events, msg)
			}
			eventually(t, "cold wake notification", func() bool {
				b, _ := os.ReadFile(out)
				return len(b) > 0
			})
			b, err := os.ReadFile(out)
			if err != nil || strings.TrimSpace(string(b)) != "woke-cold|b|Box woke cold|"+msg {
				t.Fatalf("notification = %q, %v; want one notification with reason and machine", b, err)
			}
		})
	}
}
