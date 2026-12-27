//go:build runtime && linux

// Package integration exercises real boxes on an explicitly disposable machine.
package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

func call(ctx context.Context, method string, params, result any) error {
	sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
	if err != nil {
		return err
	}
	defer sess.Close()
	return rpc.Call(ctx, sess, method, params, result)
}

func mustCall(t *testing.T, method string, params, result any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := call(ctx, method, params, result); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

// callV1 is call for a /v1 route, over the same connection.
func callV1(ctx context.Context, method, path string, body, result any) error {
	sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
	if err != nil {
		return err
	}
	defer sess.Close()
	return client.V1(sess).Do(ctx, method, path, body, result)
}

func mustV1(t *testing.T, method, path string, body, result any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := callV1(ctx, method, path, body, result); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

func inBox(t *testing.T, id, script string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var out, errout bytes.Buffer
	argv := append([]string{"sh", "-c", "set -eu\n" + script, "sh"}, args...)
	code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: id, Argv: argv}, &out, &errout)
	if err != nil || code != 0 {
		t.Fatalf("exec %s: code=%d err=%v stdout=%s stderr=%s", id, code, err, out.String(), errout.String())
	}
	return strings.TrimSpace(out.String())
}

func port(t *testing.T, id string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	conn, err := rpc.OpenStream(ctx, sess, api.BoxDial, api.DialParams{ID: id, Port: 19555})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	var ready guestproto.Response
	if err := wire.Read(conn, &ready); err != nil || ready.Type != guestproto.RespOK {
		t.Fatalf("port handshake: %+v, %v", ready, err)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	return string(buf)
}

func remote(t *testing.T, args ...string) string {
	t.Helper()
	// Cleanup runs after testing has canceled t.Context(). It still needs to
	// remove its own fixtures and repair a deliberately interrupted install.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	argv := append([]string{"-o", "BatchMode=yes", os.Getenv("HUTCH_MACHINE"), "sudo", "-n"}, args...)
	out, err := exec.CommandContext(ctx, "ssh", argv...).CombinedOutput()
	if err != nil {
		t.Fatalf("remote %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// emptyAtStart is whether the machine had no boxes when the first test began:
// these tests fill its disk and kill hutchd, so they never run beside real work.
var emptyAtStart = sync.OnceValue(func() error {
	var boxes []api.Box
	if err := call(context.Background(), api.BoxList, struct{}{}, &boxes); err != nil {
		return err
	}
	if len(boxes) > 0 {
		return fmt.Errorf("the machine has %d boxes; these tests need a fresh, disposable one", len(boxes))
	}
	return nil
})

func disposableRuntime(t *testing.T) {
	t.Helper()
	if os.Getenv("HUTCH_TEST_DISPOSABLE") != "1" || os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("requires an explicitly disposable CI machine")
	}
	if err := emptyAtStart(); err != nil {
		t.Fatal(err)
	}
	backend := os.Getenv("HUTCH_TEST_BACKEND")
	if backend != "firecracker" && backend != "gvisor" {
		t.Fatal("set HUTCH_TEST_BACKEND to firecracker or gvisor")
	}
	var workers []api.Worker
	mustV1(t, "GET", "/v1/workers", nil, &workers)
	if len(workers) != 1 || !strings.Contains(workers[0].Class, map[string]string{"firecracker": "/fc-", "gvisor": "/gvisor-"}[backend]) {
		t.Fatalf("expected actual %s backend, got %+v", backend, workers)
	}
}

func counterService(t *testing.T, id string) {
	t.Helper()
	inBox(t, id, `nohup node -e 'let n=0;const mem=Buffer.alloc(32*1024*1024);require("fs").writeFileSync("/tmp/counter.pid",String(process.pid));require("net").createServer(s=>{s.on("error",()=>{});s.on("data",()=>{mem.fill(++n);s.write(String(n))})}).listen(19555,"0.0.0.0")' >/tmp/counter.log 2>&1 </dev/null &
i=0; until ss -ltn | grep -q ':19555'; do i=$((i+1)); test "$i" -lt 100 || exit 1; sleep 0.1; done`)
}

func daemonReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		var workers []api.Worker
		err := callV1(ctx, "GET", "/v1/workers", nil, &workers)
		cancel()
		if err == nil && len(workers) == 1 && workers[0].Online {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not recover after being killed")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func cleanupRuntimeBox(t *testing.T, id string) {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			for _, path := range []string{"/var/lib/hutch/boxes/" + id + "/console.log", "/sys/fs/cgroup/hutch/" + id + "/memory.events"} {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				out, _ := exec.CommandContext(ctx, "ssh", os.Getenv("HUTCH_MACHINE"), "sudo", "tail", "-n", "60", path).CombinedOutput()
				cancel()
				t.Logf("%s: %s", path, out)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := callV1(ctx, "DELETE", "/v1/boxes/"+id, nil, nil); err != nil {
			exec.CommandContext(ctx, "ssh", os.Getenv("HUTCH_MACHINE"), "sudo", "-n", "hutchd", "box", "rm", id).Run()
		}
	})
}

func TestRuntime(t *testing.T) {
	disposableRuntime(t)
	parent := fmt.Sprintf("runtime-%d", time.Now().Unix())
	child := parent + "-child"
	for _, id := range []string{parent, child} {
		cleanupRuntimeBox(t, id)
	}
	var original api.Box
	mustCall(t, api.BoxBoot, api.BootParams{ID: parent, Image: "base", VCPUs: 1, MemMiB: 1024}, &original)
	inBox(t, parent, "printf original > /workspace/marker")
	counterService(t, parent)
	if got := port(t, parent); got != "1" {
		t.Fatalf("initial counter=%q", got)
	}
	mustCall(t, api.BoxSleep, api.IDParams{ID: parent}, nil)
	var clone api.Box
	mustCall(t, api.BoxFork, api.ForkParams{Source: parent, ID: child, Credentials: []string{"*"}}, &clone)
	if got := port(t, child); got != "2" {
		t.Fatalf("clone lost its process memory: %q", got)
	}
	inBox(t, child, `printf child > /workspace/marker`)
	mustCall(t, api.BoxWake, api.IDParams{ID: parent}, &original)
	if got := port(t, parent); got != "2" {
		t.Fatalf("parent lost its process memory: %q", got)
	}
	if got := inBox(t, parent, "cat /workspace/marker"); got != "original" {
		t.Fatalf("clone wrote into parent: %q", got)
	}
	parentID := inBox(t, parent, "cat /etc/machine-id")
	childID := inBox(t, child, "cat /etc/machine-id")
	if parentID == "" || childID == "" || parentID == childID {
		t.Fatal("fork did not assign an independent machine identity")
	}
	t.Log("cold boot, warm sleep/wake, fork memory, separate disks, and identity passed")

	// A terminal is its user's, so a process of theirs with no terminal (a
	// Claude Code hook, in its own session) can ring the bell on it by path.
	var term api.Thread
	mustV1(t, "POST", "/v1/boxes/"+parent+"/threads", api.ThreadParams{Cmd: `stat -c %U "$(tty)" > /tmp/tty-owner
setsid -w sh -c 'printf "\a" > "$(readlink /proc/$PPID/fd/1)"' && echo rang > /tmp/tty-rang
sleep 600`}, &term)
	if got := inBox(t, parent, `for i in $(seq 50); do test -s /tmp/tty-rang && break; sleep 0.2; done; cat /tmp/tty-owner /tmp/tty-rang`); got != "dev\nrang" {
		t.Fatalf("terminal owner and bell by path: %q", got)
	}
	t.Log("a terminal belongs to its user, who can ring its bell without one")

	sentinel := filepath.Join("/tmp", parent+"-host-only")
	remote(t, "touch", sentinel)
	t.Cleanup(func() { exec.Command("ssh", os.Getenv("HUTCH_MACHINE"), "sudo", "rm", "-f", sentinel).Run() })
	hostIP := strings.Fields(remote(t, "hostname", "-I"))[0]
	inBox(t, child, `test ! -e "$1"
node -e 'const net=require("net"); (async()=>{for(const target of process.argv.slice(1)){const [host,port]=target.split(":");await new Promise((resolve,reject)=>{const s=net.connect({host,port:Number(port)});s.setTimeout(1200);s.on("error",()=>resolve());s.on("timeout",()=>{s.destroy();resolve()});s.on("connect",()=>{s.destroy();reject(Error("reachable: "+target))})})}})().catch(e=>{console.error(e.message);process.exit(12)})' 169.254.169.254:80 169.254.0.21:22 10.0.0.1:22 "$2" "$3"
test -n "$HTTPS_PROXY"
status=$(curl --proxy "$HTTPS_PROXY" --noproxy '' -sS --connect-timeout 1 --max-time 2 -o /tmp/proxy-denied -w '%{http_connect}' https://127.0.0.1:22 2>/dev/null || true)
test "$status" = 502 || { echo "expected proxy refusal, got $status" >&2; exit 1; }`, sentinel, net.JoinHostPort(original.ReachIP, "19555"), net.JoinHostPort(hostIP, "22"))
	t.Log("host files, metadata, gateway SSH, private network, lateral access, and proxy loopback refused")

	remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
	daemonReady(t)
	if got := port(t, parent); got != "3" {
		t.Fatalf("daemon restart lost warm process state: %q", got)
	}
	t.Log("daemon crash/restart preserved the box's process memory")

	mustCall(t, api.BoxSleep, api.IDParams{ID: child}, nil)
	remote(t, "hutchd", "box", "archive", child)
	mustCall(t, api.BoxWake, api.IDParams{ID: child}, nil)
	if got := inBox(t, child, "cat /workspace/marker"); got != "child" {
		t.Fatalf("cold archive/wake lost disk writes: %q", got)
	}
	if got := inBox(t, child, "cat /etc/machine-id"); got != childID {
		t.Fatal("cold boot changed this box's identity")
	}
	t.Log("archive and cold boot preserved files and box identity")

	// Another user of the machine opens nothing of any box, template or image,
	// however the data directory was left before hutchd started.
	remote(t, "chmod", "755", "/var/lib/hutch")
	remote(t, "sh", "-c", quoteRemote("test ! -e /var/lib/hutch.img || chmod 644 /var/lib/hutch.img"))
	restartDaemon(t)
	if got := remote(t, "setpriv", "--reuid=65534", "--regid=65534", "--clear-groups", "sh", "-c",
		quoteRemote("cd / && find /var/lib/hutch /var/lib/hutch.img ! -type d -readable 2>/dev/null || true")); got != "" {
		t.Fatalf("another user can read:\n%s", got)
	}

	t.Run("refused memory notifies", func(t *testing.T) {
		if os.Getenv("HUTCH_TEST_BACKEND") != "firecracker" {
			t.Skip("Firecracker memory refusal")
		}
		out := "/tmp/" + child + "-cold-wake"
		var before api.Configs
		mustV1(t, "GET", "/v1/config", nil, &before)
		var written api.ConfigDoc
		mustV1(t, "PUT", "/v1/config", api.ConfigPutParams{Name: "user", BaseVersion: before.User.Version,
			Content: "version = 1\nnotify.command = 'echo \"$HUTCH_EVENT $HUTCH_BOX $HUTCH_MESSAGE\" >> " + out + "'\n"}, &written)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := callV1(ctx, "PUT", "/v1/config", api.ConfigPutParams{Name: "user", BaseVersion: written.Version, Content: before.User.Content}, nil); err != nil {
				t.Errorf("restore notify config: %v", err)
			}
			remote(t, "rm", "-f", out)
		})
		// A real Firecracker 400 exercises Worker.Wake, the agent's next Report,
		// and the lead's notify.command, including wakes triggered by a stream.
		mustCall(t, api.BoxSleep, api.IDParams{ID: child}, &clone)
		vmstate := fmt.Sprintf("/var/lib/hutch/boxes/%s/snapshots/%d/vmstate", child, clone.Generation)
		remote(t, "sh", "-c", "'printf refused > "+vmstate+"'")
		if got := inBox(t, child, "cat /workspace/marker"); got != "child" {
			t.Fatalf("refused memory lost its disk: %q", got)
		}
		deadline := time.Now().Add(45 * time.Second)
		for {
			line := remote(t, "sh", "-c", "'cat "+out+" 2>/dev/null || true'")
			if strings.Contains(line, "woke-cold "+child+" ") {
				if strings.Count(line, "woke-cold ") != 1 || !strings.Contains(line, "processes restarted from its disk") ||
					!strings.Contains(line, "firecracker PUT /snapshot/load: 400") {
					t.Fatalf("cold wake notification: %q", line)
				}
				t.Log(line)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no cold wake notification: %q", line)
			}
			time.Sleep(500 * time.Millisecond)
		}
	})
}
