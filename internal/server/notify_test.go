package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestHTTPNotifyTest(t *testing.T) {
	s := newTestServer(t)
	token := func(scopes ...string) string {
		raw, _ := json.Marshal(api.TokenCreateParams{Name: strings.Join(scopes, "-"), Scopes: scopes})
		res, err := s.tokenCreate(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.TokenCreateResult).Secret
	}
	admin, reader := token("admin"), token("boxes:read")
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	post := func(secret string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/notify/test", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, b
	}

	// Non-admin token is refused.
	if status, _ := post(reader); status != http.StatusForbidden {
		t.Fatalf("non-admin POST /v1/notify/test status = %d; want 403", status)
	}

	// Unset notify.command returns 400 Bad Request and an rpc.Invalid error.
	if status, body := post(admin); status != http.StatusBadRequest {
		t.Fatalf("unset notify.command status = %d (%s); want 400", status, body)
	}
	if _, err := s.notifyTest(t.Context(), nil, nil); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("unset notifyTest RPC err kind = %q (%v); want %q", rpc.KindOf(err), err, rpc.Invalid)
	}

	// Passing command runs once and returns stdout + exit_code 0.
	out := filepath.Join(t.TempDir(), "count")
	if _, _, err := s.store.putConfig("user", 0, "version = 1\nnotify.command = 'printf \"%s|%s|%s\" \"$HUTCH_EVENT\" \"$HUTCH_TITLE\" \"$HUTCH_MESSAGE\"; echo ran >> "+out+"'\n"); err != nil {
		t.Fatal(err)
	}
	status, body := post(admin)
	if status != http.StatusOK {
		t.Fatalf("passing POST /v1/notify/test status = %d (%s); want 200", status, body)
	}
	var passRes api.NotifyTestResult
	if err := json.Unmarshal(body, &passRes); err != nil {
		t.Fatal(err)
	}
	if !passRes.OK || passRes.ExitCode != 0 || passRes.Stdout != "test|Hutch|Notifications from your machine work." || passRes.Stderr != "" {
		t.Fatalf("passRes = %+v", passRes)
	}
	if b, err := os.ReadFile(out); err != nil || strings.TrimSpace(string(b)) != "ran" {
		t.Fatalf("count file = %q, %v; want single execution", b, err)
	}

	// Failing command returns exit_code, stdout, and stderr.
	if _, _, err := s.store.putConfig("user", 1, "version = 1\nnotify.command = 'echo out-line; echo err-line >&2; exit 7'\n"); err != nil {
		t.Fatal(err)
	}
	status, body = post(admin)
	if status != http.StatusOK {
		t.Fatalf("failing POST /v1/notify/test status = %d (%s); want 200", status, body)
	}
	var failRes api.NotifyTestResult
	if err := json.Unmarshal(body, &failRes); err != nil {
		t.Fatal(err)
	}
	if failRes.OK || failRes.ExitCode != 7 || strings.TrimSpace(failRes.Stdout) != "out-line" || strings.TrimSpace(failRes.Stderr) != "err-line" || failRes.Error == "" {
		t.Fatalf("failRes = %+v", failRes)
	}

	// RPC returns the same structured result.
	rpcRaw, err := s.notifyTest(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rpcRes := rpcRaw.(api.NotifyTestResult)
	if rpcRes.OK || rpcRes.ExitCode != 7 || strings.TrimSpace(rpcRes.Stderr) != "err-line" {
		t.Fatalf("rpcRes = %+v", rpcRes)
	}
}
