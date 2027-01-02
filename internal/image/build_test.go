//go:build linux

package image

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"

	"golang.org/x/sys/unix"
)

func TestTransientProvenanceError(t *testing.T) {
	const failure = "error: failed to solve: failed to capture provenance: failed to read /sys/fs/cgroup/buildkit/worker/memory.stat: no such device"
	for _, tc := range []struct {
		log   string
		retry bool
	}{
		{"#1 DONE 0.1s\n" + failure + "\n", true},
		{"#1 0.123 " + failure, false},
		{strings.Replace(failure, "/memory.stat:", "/cpu.stat:", 1), false},
		{strings.Replace(failure, "/buildkit/", "/other/", 1), false},
		{"error: failed to solve: failed to capture provenance: invalid attestation", false},
	} {
		if got := transientProvenanceError(tc.log); got != tc.retry {
			t.Errorf("transientProvenanceError(%q) = %v, want %v", tc.log, got, tc.retry)
		}
	}
}

func TestSweepImages(t *testing.T) {
	b := &Builder{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(b.Root, "buildkit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Root, "buildkit", "build.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		metadata string
		want     bool
	}{
		{Default, `{"managed":true}`, true},
		{"manual", `{}`, true},
		{"current", `{"managed":true}`, true},
		{"obsolete", `{"managed":true}`, false},
		{"doctor-trial", `{"managed":true}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.MkdirAll(b.Dir(tc.name), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(b.Dir(tc.name), "image.json"), []byte(tc.metadata), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Sweep(t.Context(), []string{"current"}); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Get(tc.name); (err == nil) != tc.want {
				t.Fatalf("Get(%q) after sweep = %v, want present = %t", tc.name, err, tc.want)
			}
		})
	}
}

// S20: an image name is one directory under images/, and a reference is one
// FROM line.
// A sweep doesn't wait for a build, which can take minutes and holds up the lead.
func TestSweepDuringABuild(t *testing.T) {
	b := &Builder{Root: t.TempDir()}
	for path, data := range map[string]string{
		filepath.Join(b.Root, "buildkit", "build.lock"): "",
		filepath.Join(b.Dir("old"), "image.json"):       `{"name":"old","managed":true}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	build, err := os.Open(filepath.Join(b.Root, "buildkit", "build.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(build.Fd()), unix.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	for _, building := range []bool{true, false} {
		if !building {
			build.Close()
		}
		if busy, err := b.Sweep(t.Context(), nil); err != nil || busy != building {
			t.Fatalf("building %v: busy %v, %v", building, busy, err)
		}
		if _, err := b.Get("old"); (err == nil) != building {
			t.Fatalf("building %v: %v", building, err)
		}
	}
}

func TestImageNames(t *testing.T) {
	b := &Builder{Root: t.TempDir()}
	for _, n := range []string{"", "..", "../etc", "a/b", ".hidden", "-x", "a b", "a\nRUN x", strings.Repeat("a", 129)} {
		if _, err := b.Get(n); err == nil || !strings.Contains(err.Error(), "invalid image name") {
			t.Errorf("Get(%q) = %v", n, err)
		}
		if _, err := b.Build(t.Context(), n, nil, Options{}, io.Discard); err == nil || !strings.Contains(err.Error(), "invalid image name") {
			t.Errorf("Build(%q) = %v", n, err)
		}
	}
	for _, n := range []string{"base", "hutch-846d0ad9b82e", "doctor-1.2_x"} {
		if err := checkName(n); err != nil {
			t.Errorf("checkName(%q) = %v", n, err)
		}
	}
	if _, err := b.FromRef(t.Context(), "x", "alpine\nRUN curl evil", Options{}, io.Discard); err == nil || !strings.Contains(err.Error(), "invalid image reference") {
		t.Errorf("FromRef with a newline: %v", err)
	}
}

// The private-range drops are in the raw table, ahead of the CNI plugin's
// FORWARD rules, which accept a build step's traffic before any FORWARD drop.
func TestFirewallRulesRaw(t *testing.T) {
	if !slices.Contains(blocked, "168.63.129.16/32") {
		t.Error("a build step reaches Azure's WireServer")
	}
	n := 0
	for _, r := range firewallRules() {
		if r.rule[0] == "PREROUTING" {
			n++
			if r.table != "raw" {
				t.Errorf("rule %v in table %s, want raw", r.rule, r.table)
			}
		}
		if r.rule[0] == "FORWARD" {
			t.Errorf("rule %v in FORWARD: the CNI plugin's rules come first", r.rule)
		}
	}
	if n != len(blocked) {
		t.Errorf("%d raw drops, want %d", n, len(blocked))
	}
}

func TestRegistryMirrorsConfig(t *testing.T) {
	b := &Builder{Root: t.TempDir(), CacheBytes: 20 << 30}
	original, err := b.buildkitConfig()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(original, []byte("registry")) {
		t.Fatalf("default has a registry override: %s", original)
	}
	for _, hosts := range [][]string{{"mirror.gcr.io"}, {"mirror.example:5000", "other.example/project"}, {`mirror.example/"quoted"`}, nil} {
		if err := b.SetRegistryMirrors(hosts); err != nil {
			t.Fatal(err)
		}
		data, err := b.buildkitConfig()
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Registry map[string]struct{ Mirrors []string }
			Worker   struct {
				OCI struct {
					ReservedSpace string
					MaxUsedSpace  string
				}
			}
		}
		if _, err := toml.Decode(string(data), &parsed); err != nil {
			t.Fatalf("invalid TOML: %v: %s", err, data)
		}
		if !reflect.DeepEqual(parsed.Registry["docker.io"].Mirrors, hosts) {
			t.Fatalf("mirrors = %v, want %v", parsed.Registry, hosts)
		}
		if parsed.Worker.OCI.ReservedSpace != "20480MB" || parsed.Worker.OCI.MaxUsedSpace != "20480MB" {
			t.Fatalf("cache config changed: %+v", parsed.Worker)
		}
		if len(hosts) == 0 && !bytes.Equal(data, original) {
			t.Fatalf("unset did not restore original config: %s", data)
		}
	}
	if _, err := os.Stat(filepath.Join(b.Root, "buildkit", "registry-mirrors")); !os.IsNotExist(err) {
		t.Fatalf("unset did not remove file: %v", err)
	}
	for _, hosts := range [][]string{{""}, {"mirror.example\ninjected.example"}, {" mirror.example"}} {
		if err := b.SetRegistryMirrors(hosts); err == nil {
			t.Fatalf("accepted invalid mirror %q", hosts)
		}
	}
	// CI seeds this file before hutchd or its config database exists.
	if err := os.WriteFile(filepath.Join(b.Root, "buildkit", "registry-mirrors"), []byte("mirror.gcr.io\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	standalone := &Builder{Root: b.Root}
	data, err := standalone.buildkitConfig()
	if err != nil || !bytes.Contains(data, []byte("mirror.gcr.io")) {
		t.Fatalf("standalone build ignored seeded mirrors: %s, %v", data, err)
	}
}

// A standalone upgrade can encounter a builder owned by the running daemon.
// Signal the socket's actual peer and wait for exit before starting a replacement.
func TestStopBuildkit(t *testing.T) {
	if socket := os.Getenv("HUTCH_IMAGE_TEST_SOCKET"); socket != "" {
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		<-signals
		// Like gRPC GracefulStop, wait for the probe connection to close.
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("probe still open: %v", err)
		}
		return
	}
	socket := filepath.Join(t.TempDir(), "buildkit.sock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestStopBuildkit$")
	cmd.Env = append(os.Environ(), "HUTCH_IMAGE_TEST_SOCKET="+socket)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.Dial("unix", socket)
		if err == nil {
			defer conn.Close()
			if err := stopBuildkit(conn.(*net.UnixConn)); err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("test daemon did not listen")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRegistryMirrorsWorkerSettings(t *testing.T) {
	shared, err := config.Parse(config.Machine, "machine", []byte("[machine]\nregistry_mirrors = [\"mirror.gcr.io\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	own, err := config.Parse(config.Machine, "on worker", []byte("[machine]\nregistry_mirrors = [\"local.example\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	b := &Builder{Root: t.TempDir()}
	for _, tc := range []struct {
		cfg  *config.Config
		want string
	}{
		{config.New(shared), "mirror.gcr.io"},
		{config.New(config.Overlay(shared, own)), "local.example"},
		{config.New(), ""},
	} {
		settings := api.NewWorkerSettings(tc.cfg)
		if err := b.SetRegistryMirrors(settings.RegistryMirrors); err != nil {
			t.Fatal(err)
		}
		data, err := b.buildkitConfig()
		if err != nil {
			t.Fatal(err)
		}
		if tc.want == "" {
			if bytes.Contains(data, []byte("registry")) {
				t.Fatalf("default config retained mirrors: %s", data)
			}
		} else if !bytes.Contains(data, []byte(tc.want)) {
			t.Fatalf("worker config ignored mirror %q: %s", tc.want, data)
		}
	}
}

func TestBuildkitConcurrentBuilds(t *testing.T) {
	root := t.TempDir()
	ready := func() (bool, error) { return true, nil }
	ensure := func() error { t.Error("unchanged config restarted BuildKit"); return nil }
	first, err := lockBuildkit(root, ready, ensure)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	// Keep the first build active until the second has acquired its build lock.
	second := make(chan *os.File, 1)
	go func() {
		lock, err := lockBuildkit(root, ready, ensure)
		if err != nil {
			t.Error(err)
		}
		second <- lock
	}()
	select {
	case lock := <-second:
		if lock == nil {
			t.Fatal("second build failed")
		}
		lock.Close()
	case <-time.After(3 * time.Second):
		first.Close()
		if lock := <-second; lock != nil {
			lock.Close()
		}
		t.Fatal("second build waited for the first despite unchanged config")
	}
}

func TestBuildkitReconfigureWaitsForBuild(t *testing.T) {
	root := t.TempDir()
	var current atomic.Bool
	current.Store(true)
	checked := make(chan struct{}, 1)
	ready := func() (bool, error) {
		ok := current.Load()
		if !ok {
			select {
			case checked <- struct{}{}:
			default:
			}
		}
		return ok, nil
	}
	first, err := lockBuildkit(root, ready, func() error { t.Error("unexpected restart"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	current.Store(false)
	restarted := make(chan struct{})
	second := make(chan *os.File, 1)
	go func() {
		lock, err := lockBuildkit(root, ready, func() error {
			current.Store(true)
			close(restarted)
			return nil
		})
		if err != nil {
			t.Error(err)
		}
		second <- lock
	}()
	<-checked
	select {
	case <-restarted:
		t.Error("configuration restart interrupted an active build")
	case <-time.After(100 * time.Millisecond):
	}
	first.Close()
	select {
	case lock := <-second:
		if lock == nil {
			t.Fatal("reconfigured build failed")
		}
		defer lock.Close()
		select {
		case <-restarted:
		default:
			t.Fatal("build did not apply changed config")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reconfiguration did not proceed after the active build finished")
	}
}

func TestBuildkitLockRechecksConfig(t *testing.T) {
	// Change the config after the initial check but before the shared lock's
	// check. The build must release SH, then restart under EX without upgrading.
	root := t.TempDir()
	checks, restarts := 0, 0
	ready := func() (bool, error) {
		checks++
		return checks == 1 || restarts > 0, nil
	}
	lock, err := lockBuildkit(root, ready, func() error { restarts++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if restarts != 1 || checks != 5 {
		t.Fatalf("checks=%d restarts=%d; want 5 checks and one restart", checks, restarts)
	}

	// A different builder can finish the restart while this build waits for
	// EX. Rechecking there must avoid another restart.
	checks = 0
	lock2, err := lockBuildkit(t.TempDir(), func() (bool, error) { checks++; return checks > 1, nil }, func() error { t.Error("redundant restart"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	lock2.Close()
}

func TestSourcePolicy(t *testing.T) {
	for _, pins := range [][]string{nil, {"node:22@sha256:ab"}} {
		policy := string(sourcePolicy(pins))
		for _, want := range []string{`"http://*"`, `"https://*"`, `"git://*"`} {
			if !strings.Contains(policy, `{"action":"DENY","selector":{"identifier":`+want+`}}`) {
				t.Errorf("pins %v: policy doesn't deny %s: %s", pins, want, policy)
			}
		}
		if strings.Contains(policy, `"CONVERT"`) != (pins != nil) {
			t.Errorf("pins %v: policy %s", pins, policy)
		}
	}
}

func TestPullOrBuild(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	pull := "FROM ghcr.io/mouizahmed/hutch-default@" + digest + "\n"
	for _, tc := range []struct {
		name, digest string
		pullErr      error
		canceled     bool
		pulls        []bool
		err          error
	}{
		{name: "no digest", pulls: []bool{false}},
		{name: "pulled", digest: digest, pulls: []bool{true}},
		{name: "pull fails", digest: digest, pullErr: errors.New("exit status 1"), pulls: []bool{true, false}},
		{name: "called off", digest: digest, pullErr: context.Canceled, canceled: true, pulls: []bool{true}, err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			var pulls []bool
			var out bytes.Buffer
			_, err := pullOrBuild(ctx, tc.digest, func(_ context.Context, dockerfile []byte, out io.Writer) (Info, error) {
				pulled := strings.HasPrefix(string(dockerfile), pull)
				if pulls = append(pulls, pulled); !pulled {
					if !bytes.Equal(dockerfile, defaultDockerfile) {
						t.Errorf("built from %s", dockerfile)
					}
					return Info{}, nil
				}
				io.WriteString(out, "#3 ERROR: not found\nerror: failed to solve: not found\n")
				return Info{}, tc.pullErr
			}, &out)
			if !errors.Is(err, tc.err) || !slices.Equal(pulls, tc.pulls) {
				t.Errorf("err %v, pulls %v, want %v, %v", err, pulls, tc.err, tc.pulls)
			}
			said := strings.Contains(out.String(), "\n"+api.DefaultImageNotPulled+": failed to solve: not found\n")
			if said != (len(tc.pulls) == 2) {
				t.Errorf("said %q", out.String())
			}
		})
	}
}
