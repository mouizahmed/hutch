package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agent"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/release"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func testReleaseBundle(t *testing.T, contents map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range contents {
		h := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	return buf.Bytes(), sum
}

func TestHTTPUpgradeAdminOnlyAndValidation(t *testing.T) {
	s := newTestServer(t)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"boxes:read", "boxes:write", "exec"} {
		tok, err := s.createToken(api.TokenCreateParams{Name: scope, Scopes: []string{scope}})
		if err != nil {
			t.Fatal(err)
		}
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/upgrade", tok.Secret, map[string]any{"version": "v0.3.0"})
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s token: status %d, want 403", scope, resp.StatusCode)
		}
	}

	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/upgrade", admin.Secret, map[string]any{"version": "not-a-version"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid version: status %d, want 400", resp.StatusCode)
	}
}

func TestHTTPUpgradeCheckpointFirstAndUnreachableSkip(t *testing.T) {
	s := newTestServer(t)
	s.upgradeWaitTimeout = 5 * time.Second

	var restarted atomic.Bool
	s.cfg.Restart = func() { restarted.Store(true) }

	binPath := filepath.Join(t.TempDir(), "hutchd")
	if err := os.WriteFile(binPath, []byte("old-lead-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.upgradeHooks = &agent.UpgradeHooks{
		BinaryPath:  binPath,
		HasKVM:      func() bool { return false },
		RebuildBase: func(context.Context, string) error { return nil },
	}

	bundleBytes, sum := testReleaseBundle(t, map[string]string{
		"hutchd":         "new-hutchd-v0.3.0",
		"hutch-guest":    "new-guest-v0.3.0",
		"vmlinux-x86_64": "new-kernel",
		"terminfo.tar":   "new-terminfo",
	})
	checksums := fmt.Sprintf("%s  hutch-machine_v0.3.0_linux_amd64.tar.gz\n", sum)
	relSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0.3.0/checksums.txt":
			_, _ = w.Write([]byte(checksums))
		case "/v0.3.0/hutch-machine_v0.3.0_linux_amd64.tar.gz":
			_, _ = w.Write(bundleBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer relSrv.Close()
	t.Setenv("HUTCH_RELEASE_URL", relSrv.URL)
	s.releaseClient = release.NewClient()

	// Offline/unreachable worker recorded in the store.
	if err := s.store.ensureWorker("w-offline", "offline-box-host"); err != nil {
		t.Fatal(err)
	}

	// Lead's own worker with one running box to verify checkpoint-first.
	s.local = "w-lead"
	var leadCheckpointed atomic.Bool
	serveWorkerWithStreams(t, s, "w-lead", api.Worker{
		ID: "w-lead", Name: "lead-host", Online: true, Version: "v0.2.0",
		Boxes: []api.Box{{ID: "box-lead", State: api.BoxRunning}},
	}, rpc.Mux{
		api.BoxSnapshot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			if p.ID != "box-lead" {
				t.Fatalf("unexpected checkpoint box %q", p.ID)
			}
			// Binary must not have been replaced yet when checkpoint runs.
			if got, _ := os.ReadFile(binPath); string(got) != "old-lead-bin" {
				t.Fatalf("lead binary replaced before checkpoint: %q", got)
			}
			leadCheckpointed.Store(true)
			return &api.Box{ID: "box-lead", State: api.BoxRunning}, nil
		},
	}, nil)
	if err := s.store.putBox(api.Box{ID: "box-lead", Worker: "w-lead", State: api.BoxRunning, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// Online worker that receives the streamed bundle and reconnects at v0.3.0.
	var workerGotBundle atomic.Bool
	serveWorkerWithStreams(t, s, "w-online", api.Worker{
		ID: "w-online", Name: "worker-02", Online: true, Version: "v0.2.0",
	}, rpc.Mux{}, rpc.Streams{
		api.WorkerUpgrade: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var p api.WorkerUpgradeParams
			if err := rpc.Decode(raw, &p); err != nil {
				return err
			}
			got, err := io.ReadAll(io.LimitReader(conn, p.Size))
			if err != nil {
				return err
			}
			if fmt.Sprintf("%x", sha256.Sum256(got)) != sum {
				_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Error: "checksum mismatch"})
				return nil
			}
			workerGotBundle.Store(true)
			_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Version: p.Version})
			// Simulate worker reconnecting on the new version.
			go func() {
				time.Sleep(50 * time.Millisecond)
				serveWorkerWithStreams(t, s, "w-online", api.Worker{
					ID: "w-online", Name: "worker-02", Online: true, Version: "v0.3.0",
				}, rpc.Mux{}, nil)
			}()
			return nil
		},
	})

	// Subscribe to /v1/events to verify progress and skipped events arrive.
	ch, _ := s.events.subscribe()
	defer s.events.unsubscribe(ch)

	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/upgrade", admin.Secret, map[string]any{"version": "v0.3.0"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /v1/upgrade status %d: %s", resp.StatusCode, b)
	}
	var done opDoneHTTPResponse
	if err := json.NewDecoder(resp.Body).Decode(&done); err != nil {
		t.Fatal(err)
	}
	if done.Upgrade == nil {
		t.Fatalf("missing upgrade result in %+v", done)
	}
	if !slices.Contains(done.Upgrade.Upgraded, "worker-02") || !slices.Contains(done.Upgrade.Upgraded, "lead-host") {
		t.Fatalf("upgraded = %v, skipped = %+v, output = %q", done.Upgrade.Upgraded, done.Upgrade.Skipped, done.Output)
	}
	if len(done.Upgrade.Skipped) != 1 || done.Upgrade.Skipped[0].Name != "offline-box-host" {
		t.Fatalf("skipped = %+v, want offline-box-host", done.Upgrade.Skipped)
	}
	if !done.Upgrade.LeadRestarting {
		t.Fatal("expected LeadRestarting=true")
	}
	if !leadCheckpointed.Load() {
		t.Fatal("lead running box was not checkpointed before upgrade")
	}
	if !workerGotBundle.Load() {
		t.Fatal("worker-02 did not receive upgrade bundle")
	}
	if got, _ := os.ReadFile(binPath); string(got) != "new-hutchd-v0.3.0" {
		t.Fatalf("lead binary = %q, want new-hutchd-v0.3.0", got)
	}

	// Wait briefly for the 200ms scheduled Restart callback.
	deadline := time.Now().Add(2 * time.Second)
	for !restarted.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !restarted.Load() {
		t.Fatal("lead Restart callback was not invoked")
	}

	// Check that EventUpgrade events recorded both progress and the skipped worker.
	var sawSkipped, sawUpgraded bool
	for {
		select {
		case ev := <-ch:
			if ev.Type == api.EventUpgrade && ev.Upgrade != nil {
				if ev.Upgrade.Status == "skipped" && ev.Upgrade.Machine == "offline-box-host" {
					sawSkipped = true
				}
				if ev.Upgrade.Status == "upgraded" && ev.Upgrade.Machine == "worker-02" {
					sawUpgraded = true
				}
			}
		default:
			goto checkedEvents
		}
	}
checkedEvents:
	if !sawSkipped || !sawUpgraded {
		t.Fatalf("missing upgrade events: sawSkipped=%v sawUpgraded=%v", sawSkipped, sawUpgraded)
	}
}
