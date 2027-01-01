package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The desktop is installed when hutch.toml asks for it, while the build is online.
func TestDesktopSetting(t *testing.T) {
	v := newRepoVM(t, "app")
	for name, toml := range map[string]string{"with": "desktop = true\n", "without": ""} {
		v.call(http.MethodPost, "/v1/environments", map[string]any{"name": name, "repos": []map[string]any{{"repo": "github.com/acme/app"}},
			"recipe": map[string]string{"hutch.toml": toml + "network.egress = \"deny\"\n"}}, http.StatusCreated)
		v.template(name, map[string]any{})
		var ran []keys.EgressMode
		for _, c := range v.ran {
			if c.box == name+"-template" && strings.Contains(c.argv, string(agents.Desktop)) {
				ran = append(ran, c.egress)
			}
		}
		if name == "without" && len(ran) != 0 || name == "with" && (len(ran) != 1 || ran[0] != keys.EgressOpen) {
			t.Errorf("%s: the desktop was installed with egress %q", name, ran)
		}
	}
}

func TestDesktopNeedsApt(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, _ *rpc.Out) (any, error) {
			if p.Argv[len(p.Argv)-1] == "command -v apt-get" {
				return rpc.ExitCode(1), nil
			}
			return rpc.ExitCode(0), nil
		}),
	}, nil)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b", Worker: "w1", State: api.BoxRunning}); err != nil {
		t.Fatal(err)
	}
	err = s.installAgents(t.Context(), w, "b", []byte("desktop = true\n"), &strings.Builder{}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "needs an image with apt-get") {
		t.Errorf("got %v, want the reason", err)
	}
}

// What a build stops spares the desktop, and restarting a box's services does too.
func TestServicePIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "init.json")
	status, _ := json.Marshal([]guestproto.ServiceStatus{
		{Name: "hutch-guest", PID: 10, Since: time.Now()},
		{Name: "desktop: x", PID: 11, UID: 1000, Since: time.Now()},
		{Name: "service: redis-server", PID: 12, UID: 1000, Since: time.Now()},
		{Name: "service: false", UID: 1000, Fails: 1},
	})
	if err := os.WriteFile(path, status, 0o600); err != nil {
		t.Fatal(err)
	}
	for script, want := range map[string]string{servicePIDs: "12", devServices + onlyPIDs: "11 12"} {
		out, err := exec.Command("sh", "-c", strings.ReplaceAll(script, guestproto.InitStatusPath, path)).Output()
		if got := strings.Join(strings.Fields(string(out)), " "); err != nil || got != want {
			t.Errorf("%s: got %q (%v), want %q", script, got, err, want)
		}
	}
}
