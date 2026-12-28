//go:build runtime && linux

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func quoteRemote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func remotePython(t *testing.T, script string, args ...string) string {
	t.Helper()
	argv := []string{"python3", "-c", quoteRemote(script)}
	for _, arg := range args {
		argv = append(argv, quoteRemote(arg))
	}
	out := remote(t, argv...)
	if out != "" {
		t.Log(out)
	}
	return out
}

func TestCheckpointRecovery(t *testing.T) {
	disposableRuntime(t)
	id := fmt.Sprintf("checkpoint-%d", time.Now().Unix())
	cleanupRuntimeBox(t, id)
	var box api.Box
	mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 1, MemMiB: 1024}, &box)
	if box.ReachIP == "" {
		t.Fatal("checkpoint fixture needs a worker-local box address")
	}
	counterService(t, id)
	if port(t, id) != "1" {
		t.Fatal("counter did not start")
	}
	remote(t, "hutchd", "box", "checkpoint", id)
	inBox(t, id, "printf live > /workspace/after-checkpoint")
	if port(t, id) != "2" {
		t.Fatal("counter did not advance after its checkpoint")
	}
	remotePython(t, `import hashlib,http.client,json,pathlib,socket,subprocess,sys
name=sys.argv[1]
root=pathlib.Path('/var/lib/hutch')
box=json.loads((root/'boxes'/name/'box.json').read_text())
partial=root/'boxes'/name/'snapshots'/('.%d.tmp'%(box['generation']+1))
partial.mkdir(exist_ok=True)
(partial/('pages.img' if box.get('gvisor') else 'mem')).write_bytes(b'incomplete checkpoint')
if box.get('gvisor'):
 cmd=[str(root/'gvisor'/box['gvisor']/'runsc'),'--root','/run/hutch/runsc','--overlay2=none','--net-raw','--allow-suid','--allow-connected-on-save','--host-settings=ignore','pause','H'+hashlib.sha256(name.encode()).hexdigest()]
 subprocess.run(cmd,check=True)
else:
 c=http.client.HTTPConnection('localhost')
 c.sock=socket.socket(socket.AF_UNIX)
 c.sock.connect(str(root/'jail'/'firecracker'/name/'root'/'run'/'firecracker.socket'))
 c.request('PATCH','/vm',json.dumps({'state':'Paused'}),{'Content-Type':'application/json'})
 r=c.getresponse()
 assert 200<=r.status<300, (r.status,r.read())
 c.close()
r=subprocess.run(['/usr/local/bin/hutchd','box','checkpoint',name],capture_output=True,text=True,timeout=40)
assert r.returncode!=0 and 'disk is nearly full' in r.stderr, ('checkpoint of a frozen box',r.returncode,r.stderr)
print('Paused with an uncommitted partial save; persisted generation',box['generation'])`, id)
	remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
	daemonReady(t)
	if port(t, id) != "3" {
		t.Fatal("restart failed to resume paused process memory")
	}
	if inBox(t, id, "cat /workspace/after-checkpoint") != "live" {
		t.Fatal("recovery rolled back live disk writes")
	}
	remote(t, "hutchd", "box", "checkpoint", id)
	t.Log("daemon restart resumed a paused box; subsequent checkpoint replaced the incomplete generation")
	if port(t, id) != "4" {
		t.Fatal("counter did not dirty memory after the checkpoint")
	}

	output := remotePython(t, `import errno,json,os,pathlib,socket,subprocess,sys
name=sys.argv[1]
root=pathlib.Path('/var/lib/hutch')
meta=root/'boxes'/name/'box.json'
filler=root/('.checkpoint-fill-'+name)
counter=4
try:
 with open(filler,'xb',buffering=0) as f:
  offset=0
  for attempt in range(4):
   frozen=False
   if attempt:
    try:
     with socket.create_connection((sys.argv[2],19555),timeout=5) as sock:
      sock.sendall(b'ping')
      observed=int(sock.recv(16))
      assert observed==counter+1, 'counter lost memory during space pressure'
      counter=observed
    except TimeoutError:
     frozen=True
   os.sync()
   step=16<<20
   while step>=4096:
    try:
     os.posix_fallocate(f.fileno(),offset,step)
     offset+=step
    except OSError as e:
     if e.errno!=errno.ENOSPC: raise
     step//=2
   os.fsync(f.fileno())
   fs=os.statvfs(root)
   print('Attempt:',attempt+1,'available bytes:',fs.f_bavail*fs.f_frsize,flush=True)
   before=json.loads(meta.read_text())['generation']
   r=subprocess.run(['/usr/local/bin/hutchd','box','checkpoint',name],capture_output=True,text=True,timeout=40)
   after=json.loads(meta.read_text())['generation']
   if r.returncode!=0:
    assert 'no space left' in r.stderr.lower() or 'disk is nearly full' in r.stderr, ('checkpoint failed for another reason',r.stderr)
    assert before==after, ('failed checkpoint replaced the persisted generation',before,after)
    print('Full-disk checkpoint refused; prior generation preserved:',before,flush=True)
    break
   assert not frozen, 'the box answered nothing, yet its checkpoint succeeded'
   assert after==before+1, 'successful checkpoint did not publish a generation'
   # XFS may reclaim space during allocation and a new generation frees the
   # old one's extents. Consume that space and dirty memory again before retrying.
   os.sync()
   print('Checkpoint fit after reclaim; available bytes:',os.statvfs(root).f_bavail*fs.f_frsize,flush=True)
  else:
   raise AssertionError('could not force a full-disk checkpoint failure')
finally:
 filler.unlink(missing_ok=True)
print(json.dumps({'counter':counter}))`, id, box.ReachIP)
	var result struct{ Counter int }
	if err := json.Unmarshal([]byte(output[strings.LastIndex(output, "\n")+1:]), &result); err != nil || result.Counter < 4 || result.Counter > 7 {
		t.Fatalf("invalid checkpoint pressure result: %v", err)
	}
	waitFor(t, 20*time.Second, "the box running again once the disk has room", func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
		if err != nil {
			return false
		}
		defer sess.Close()
		code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: id, Argv: []string{"true"}}, io.Discard, io.Discard)
		return err == nil && code == 0
	})
	if port(t, id) != strconv.Itoa(result.Counter+1) {
		t.Fatal("failed full-disk checkpoint left the box paused or lost memory")
	}
	remote(t, "hutchd", "box", "checkpoint", id)
	mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
	if port(t, id) != strconv.Itoa(result.Counter+2) {
		t.Fatal("checkpoint retry did not preserve process memory")
	}
	t.Log("full-disk checkpoint failure resumed the box, retained the prior save, and recovered after space was freed")

	// A wake killed while mounting the box's disk leaves it mounted, and the next
	// wake replaces the file under it: the box must not run on the old one.
	if os.Getenv("HUTCH_TEST_BACKEND") == "gvisor" {
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		dir := "/var/lib/hutch/boxes/" + id
		remote(t, "mount", "-o", "loop,noatime", dir+"/rootfs.ext4", dir+"/root")
		inBox(t, id, "printf kept > /workspace/after-cut-wake")
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		if got := inBox(t, id, "cat /workspace/after-cut-wake"); got != "kept" {
			t.Fatalf("a write after a cut wake came back as %q", got)
		}
	}

	remotePython(t, `import json,os,pathlib,signal,sys
os.kill(json.loads(pathlib.Path('/var/lib/hutch/boxes',sys.argv[1],'box.json').read_text())['pid'],signal.SIGSTOP)`, id)
	remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
	daemonReady(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	if err := callV1(ctx, "DELETE", "/v1/boxes/"+id+"?force=true", nil, nil); err != nil {
		t.Fatalf("remove a box whose VM is stuck: %v", err)
	}
}

func TestUpgrade(t *testing.T) {
	if os.Getenv("HUTCH_TEST_UPGRADE") != "1" {
		t.Skip("requires previous-daemon setup")
	}
	disposableRuntime(t)
	files := os.Getenv("HUTCH_TEST_FILES")
	if !filepath.IsAbs(files) {
		t.Fatal("HUTCH_TEST_FILES must name absolute runtime artifacts")
	}
	cli := filepath.Join(files, "hutch")
	versionText, err := exec.Command(cli, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(versionText))
	if len(fields) == 0 {
		t.Fatal("CLI did not report its version")
	}
	want := fields[len(fields)-1]
	var before api.Handshake
	mustCall(t, api.Hello, api.Handshake{Protocol: api.Protocol, Version: "upgrade test"}, &before)
	if before.Version == want {
		t.Fatal("upgrade test did not start from the previous daemon")
	}
	id := fmt.Sprintf("upgrade-%d", time.Now().Unix())
	cleanupRuntimeBox(t, id)
	mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 1, MemMiB: 1024}, nil)
	counterService(t, id)
	if port(t, id) != "1" {
		t.Fatal("counter did not start")
	}
	pid := remote(t, "systemctl", "show", "--property=MainPID", "--value", "hutchd")
	boxPID := inBox(t, id, "cat /tmp/counter.pid")
	// Where any user can run it, as they can hutchd.
	candidate := "/usr/local/bin/hutchd.test-candidate-" + id
	remotePython(t, `import pathlib,shutil,sys
shutil.copyfile(sys.argv[1],sys.argv[2])
pathlib.Path(sys.argv[2]).chmod(0o755)`, filepath.Join(files, "hutchd"), candidate)
	t.Cleanup(func() {
		remotePython(t, `import pathlib,sys
pathlib.Path(sys.argv[1]).unlink(missing_ok=True)`, candidate)
	})
	t.Cleanup(func() {
		if t.Failed() {
			remotePython(t, `import os,pathlib,shutil,sys
tmp='/usr/local/bin/hutchd.test-repair'
shutil.copyfile(sys.argv[1],tmp)
pathlib.Path(tmp).chmod(0o755)
os.replace(tmp,'/usr/local/bin/hutchd')`, filepath.Join(files, "hutchd"))
		}
	})
	shim := filepath.Join(t.TempDir(), "hutchd-failing-checkpoint")
	if err := os.Symlink(filepath.Join(files, "hutch-guest"), filepath.Join(filepath.Dir(shim), "hutch-guest")); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"${1:-}\" = box ] && [ \"${2:-}\" = checkpoint ]; then echo 'injected checkpoint failure' >&2; exit 74; fi\nexec " + quoteRemote(candidate) + " \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	upgrade := func(binary string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, cli, "machine", "upgrade", "--yes", "--hutchd", binary, "--images", files)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}
	output, err := upgrade(shim)
	if err == nil || !strings.Contains(output, "injected checkpoint failure") {
		t.Fatalf("injected upgrade did not fail at checkpoint: %v\n%s", err, output)
	}
	if got := remote(t, "systemctl", "show", "--property=MainPID", "--value", "hutchd"); got != pid {
		t.Fatal("failed checkpoint restarted the old daemon")
	}
	var interrupted api.Handshake
	mustCall(t, api.Hello, api.Handshake{Protocol: api.Protocol, Version: "upgrade test"}, &interrupted)
	if interrupted.Version != before.Version || !strings.HasSuffix(remote(t, "hutchd", "version"), want) {
		t.Fatal("did not reproduce a new installed binary with an old running daemon")
	}
	if port(t, id) != "2" {
		t.Fatal("aborted upgrade lost running work")
	}
	t.Log("checkpoint failure prevented restart; installed binary reports the new version while the old daemon and box remain running")
	output, err = upgrade(filepath.Join(files, "hutchd")) // No --force: the running version must prevent a false no-op.
	if err != nil {
		t.Fatalf("upgrade retry failed: %v\n%s", err, output)
	}
	var after api.Handshake
	mustCall(t, api.Hello, api.Handshake{Protocol: api.Protocol, Version: "upgrade test"}, &after)
	if after.Version != want || remote(t, "systemctl", "show", "--property=MainPID", "--value", "hutchd") == pid {
		t.Fatal("retry did not start the new daemon")
	}
	if port(t, id) != "3" || inBox(t, id, "cat /tmp/counter.pid") != boxPID {
		t.Fatal("successful upgrade lost the live box's process state")
	}
	t.Logf("actual previous daemon %s upgraded to %s; retry detected the interrupted install and retained the live process", before.Version, after.Version)
}

func TestReinstallSameBuild(t *testing.T) {
	s := newSuite(t)
	setConfig(t, "user", noAgents)
	e := s.environment("reinstall", map[string]string{"hutch.toml": oneRepoSize})
	e.mustPublish("")
	e.recipe("verify.sh", "true\n")
	e.mustPublish("")
	id := "reinstall-" + s.nonce
	cleanupBox(t, id)
	s.must("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID}, nil)
	pid := inBox(t, id, `echo retained > ~/work
nohup sleep 600 </dev/null >/dev/null 2>&1 & echo $! | tee /dev/shm/reinstall.pid`)
	state := func() string {
		t.Helper()
		path := "/v1/environments/" + e.ID
		var detail struct{ Templates []api.Template }
		var history []json.RawMessage
		s.must("GET", path, nil, &detail)
		s.must("GET", path+"/recipe/revisions", nil, &history)
		if len(detail.Templates) != 2 || len(history) != 2 {
			t.Fatalf("expected two templates and revisions, got %d and %d", len(detail.Templates), len(history))
		}
		data, _ := json.Marshal([]any{detail.Templates, history})
		return string(data)
	}
	before := state()
	daemonPID := remote(t, "systemctl", "show", "-p", "MainPID", "--value", "hutchd")
	files := os.Getenv("HUTCH_TEST_FILES")
	if out, err := s.cli("machine", "upgrade", "--yes", "--force", "--hutchd", filepath.Join(files, "hutchd"), "--images", files); err != nil {
		t.Fatalf("reinstall: %v\n%s", err, out)
	}
	if remote(t, "systemctl", "show", "-p", "MainPID", "--value", "hutchd") == daemonPID || state() != before {
		t.Fatal("reinstall did not restart hutchd or changed the templates or recipe history")
	}
	if inBox(t, id, `kill -0 "$(cat /dev/shm/reinstall.pid)"; cat /dev/shm/reinstall.pid ~/work`) != pid+"\nretained" {
		t.Fatal("reinstall lost live process state or the box file")
	}
}

// bufferProgram holds 64 MB in 64 KB blocks in its memory: /w?a=&b=&s= stamps
// blocks a to b, and /c?a=&b=&s= counts those not stamped s.
const bufferProgram = `const m = new Uint32Array(1024 * 16384);
const block = i => m.subarray(i * 16384, (i + 1) * 16384);
const val = (i, s) => (Math.imul(i + 1, 2654435761) ^ s) >>> 0;
require("http").createServer((q, r) => {
  const u = new URL(q.url, "http://x"), a = +u.searchParams.get("a"), b = +u.searchParams.get("b"), s = +u.searchParams.get("s");
  let bad = 0;
  for (let i = a; i < b; i++) {
    if (u.pathname === "/w") block(i).fill(val(i, s));
    else if (!block(i).every(x => x === val(i, s))) bad++;
  }
  r.end(String(bad));
}).listen(19556, "127.0.0.1");`

// A save interrupted at any step, of a checkpoint or a sleep, leaves the next
// warm wake with the memory the box had (HUTCH-325). strace stops the normal
// build at a step: at its first system call of a kind on a file of that save.
func TestKillDuringSave(t *testing.T) {
	disposableRuntime(t)
	if os.Getenv("HUTCH_TEST_BACKEND") != "firecracker" {
		t.Skip("gVisor writes its whole memory at every save")
	}
	id := fmt.Sprintf("killsave-%d", time.Now().Unix())
	cleanupRuntimeBox(t, id)
	mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 1, MemMiB: 1024}, &api.Box{})
	inBox(t, id, `printf %s "$1" >buf.js; nohup node buf.js >/tmp/buf.log 2>&1 </dev/null &
i=0; until curl -fs 'localhost:19556/c?a=0&b=0&s=0' >/dev/null; do i=$((i+1)); test "$i" -lt 100 || exit 1; sleep 0.1; done`, bufferProgram)
	buffer := func(op string, from, to, stamp int) string {
		t.Helper()
		return inBox(t, id, fmt.Sprintf("curl -fsS 'localhost:19556/%s?a=%d&b=%d&s=%d'", op, from, to, stamp))
	}
	boxDir := "/var/lib/hutch/boxes/" + id

	steps := []struct {
		name, file, calls, action string
		sleeping                  bool // interrupt a sleep rather than a checkpoint
	}{
		// The first of these is the box's first save since it booted (HUTCH-351).
		{name: "first save", file: "/mem", calls: "openat", action: "signal=KILL"},
		{name: "save written", file: "", calls: "mkdirat", action: "signal=KILL"},
		{name: "before the memory is merged", file: "/mem", calls: "openat", action: "signal=KILL"},
		{name: "merging the memory", file: "/mem", calls: "pwrite64,fallocate", action: "signal=KILL"},
		{name: "before the VM state is kept", file: "/vmstate", calls: "renameat,renameat2", action: "signal=KILL"},
		{name: "before the disk is copied", file: "/rootfs.ext4", calls: "openat", action: "signal=KILL"},
		{name: "full disk", file: "/mem", calls: "openat", action: "error=ENOSPC"},
		{name: "sleeping", file: "/vmstate", calls: "renameat,renameat2", action: "signal=KILL", sleeping: true},
		// The save is complete and the VM stopped: the box sleeps with it (HUTCH-375).
		{name: "slept, not recorded", file: "../console.in", calls: "unlinkat", action: "signal=KILL", sleeping: true},
	}
	for i, step := range steps {
		stamp := 10 * (i + 1)
		buffer("w", 0, 1024, stamp)
		if i > 0 {
			mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		}
		buffer("w", 0, 1024, stamp+1) // wakes it: the sleep's memory is the next diff's base
		var record struct{ Generation int }
		if err := json.Unmarshal([]byte(remote(t, "cat", boxDir+"/box.json")), &record); err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("%s/snapshots/.%d.tmp%s", boxDir, record.Generation+1, step.file)
		if rest, ok := strings.CutPrefix(step.file, "../"); ok {
			path = boxDir + "/" + rest
		}
		strace := []string{"strace", "-f", "-qq", "-o", "/dev/null", "-P", path, "-e", "trace=" + step.calls, "-e", "inject=" + step.calls + ":" + step.action}
		if step.sleeping {
			pid := remote(t, "systemctl", "show", "-p", "MainPID", "--value", "hutchd")
			traced := make(chan error, 1)
			argv := append([]string{"-o", "BatchMode=yes", os.Getenv("HUTCH_MACHINE"), "sudo", "-n"}, strace...)
			cmd := exec.CommandContext(t.Context(), "ssh", append(argv, "-p", pid)...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			go func() { traced <- cmd.Wait() }()
			remote(t, "timeout", "20", "sh", "-c", quoteRemote("until grep -q '^TracerPid:[[:space:]]*[1-9]' /proc/"+pid+"/status; do sleep 0.1; done"))
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			err := call(ctx, api.BoxSleep, api.IDParams{ID: id}, nil)
			cancel()
			if err == nil {
				t.Fatalf("%s: the sleep wasn't interrupted", step.name)
			}
			select {
			case <-traced:
			case <-time.After(30 * time.Second):
				t.Fatalf("%s: hutchd wasn't killed", step.name)
			}
		} else {
			remotePython(t, `import subprocess,sys
r=subprocess.run(sys.argv[1:],capture_output=True,text=True,timeout=40)
assert r.returncode!=0, 'the checkpoint was not interrupted'`, append(strace, "/usr/local/bin/hutchd", "box", "checkpoint", id)...)
			// A killed checkpoint leaves the VM paused, for the next hutchd to resume.
			remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
		}
		daemonReady(t)
		buffer("w", 0, 16, stamp+2)
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		if changed, rest := buffer("c", 0, 16, stamp+2), buffer("c", 16, 1024, stamp+1); changed != "0" || rest != "0" {
			t.Fatalf("%s: after a warm wake %s rewritten and %s other blocks are wrong", step.name, changed, rest)
		}
		t.Logf("%s: the memory survived", step.name)
	}
}

// A save writes in proportion to what changed, however many saves came before
// it: none copies the whole memory file to defragment it (HUTCH-331).
func TestSaveWritesWhatChanged(t *testing.T) {
	disposableRuntime(t)
	if os.Getenv("HUTCH_TEST_BACKEND") != "firecracker" {
		t.Skip("gVisor writes its whole memory at every save")
	}
	id := fmt.Sprintf("savebytes-%d", time.Now().Unix())
	cleanupRuntimeBox(t, id)
	mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 1, MemMiB: 3072}, &api.Box{})
	// 512 MB in memory, and on request a new value in every 4th page of 64 MB of
	// it: 16 MB of changes, scattered into thousands of extents.
	inBox(t, id, `printf %s "$1" >held.js; nohup node held.js >/tmp/held.log 2>&1 </dev/null &
i=0; until curl -fs 'localhost:19557/?s=0' >/dev/null; do i=$((i+1)); test "$i" -lt 100 || exit 1; sleep 0.2; done`,
		`const m = Buffer.alloc(512 << 20, 7);
require("http").createServer((q, r) => {
  const s = +new URL(q.url, "http://x").searchParams.get("s");
  for (let o = 0; o < 64 << 20; o += 4 * 4096) m.writeUInt32LE(s, o);
  r.end(String(m.readUInt32LE((64 << 20) - 4 * 4096)));
}).listen(19557, "127.0.0.1");`)
	written := func() (n int64) {
		t.Helper()
		pid := remote(t, "systemctl", "show", "-p", "MainPID", "--value", "hutchd")
		for _, line := range strings.Split(remote(t, "cat", "/proc/"+pid+"/io"), "\n") {
			if v, ok := strings.CutPrefix(line, "write_bytes: "); ok {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
		}
		t.Fatal("no write_bytes for hutchd")
		return 0
	}
	// The first save after a boot writes what the box has used of its memory, not
	// all of it (HUTCH-351), nor blank tables for its bigger disk (HUTCH-370).
	before := written()
	mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
	n := written() - before
	t.Logf("first save: hutchd wrote %d MB", n>>20)
	if n > 1024<<20 {
		t.Fatalf("the first save wrote %d MB of a 3072 MB box that holds 512", n>>20)
	}
	for save := 1; save <= 4; save++ {
		stamp := strconv.Itoa(save)
		if got := inBox(t, id, "curl -fsS 'localhost:19557/?s="+stamp+"'"); got != stamp {
			t.Fatalf("save %d: the box's memory holds %s", save, got)
		}
		before = written()
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		n = written() - before
		t.Logf("save %d: hutchd wrote %d MB", save, n>>20)
		// The 64 MB holding the changes, and room for what else the guest did.
		if n > 256<<20 {
			t.Fatalf("save %d wrote %d MB for 16 MB of changes", save, n>>20)
		}
	}
}

// A box holding nearly all its memory is checkpointed, forked, slept and woken
// with all of it, several at once too, and a save that fails leaves it running
// (HUTCH-345).
func TestSaveNearlyFull(t *testing.T) {
	disposableRuntime(t)
	name := fmt.Sprintf("full-%d", time.Now().Unix())
	a, b, fork := name+"-a", name+"-b", name+"-fork"
	for _, id := range []string{a, b, fork} {
		cleanupRuntimeBox(t, id)
	}
	sums := map[string]string{}
	for _, id := range []string{a, b} {
		mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 1, MemMiB: 1024}, nil)
		// Random, so no save gets to leave any of it out.
		sums[id] = inBox(t, id, `nohup perl -MDigest::MD5=md5_hex -e 'open F, "<", "/dev/urandom" or die; read(F, $x, 800 << 20) == 800 << 20 or die;
while (1) { if (!-e "/var/tmp/sum") { open O, ">", "/var/tmp/sum.new"; print O md5_hex($x); close O; rename "/var/tmp/sum.new", "/var/tmp/sum" } select undef, undef, undef, 0.1 }' >/dev/null 2>&1 </dev/null &
i=0; until test -e /var/tmp/sum; do i=$((i+1)); test "$i" -lt 250; sleep 0.1; done; cat /var/tmp/sum`)
	}
	whole := func(id, after string) {
		t.Helper()
		if got := inBox(t, id, `rm /var/tmp/sum; i=0; until test -e /var/tmp/sum; do i=$((i+1)); test "$i" -lt 250; sleep 0.1; done; cat /var/tmp/sum`); got != sums[id] {
			t.Fatalf("after %s, %s's memory sums to %s, not %s", after, id, got, sums[id])
		}
	}

	remote(t, "hutchd", "box", "checkpoint", a)
	whole(a, "a checkpoint")
	mustCall(t, api.BoxFork, api.ForkParams{Source: a, ID: fork}, nil)
	sums[fork] = sums[a]
	whole(a, "a fork")
	whole(fork, "a fork")

	all := []string{a, b, fork}
	for _, method := range []string{api.BoxSleep, api.BoxWake} {
		errs := make(chan error, len(all))
		for _, id := range all {
			go func() {
				ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
				defer cancel()
				errs <- call(ctx, method, api.IDParams{ID: id}, nil)
			}()
		}
		for range all {
			if err := <-errs; err != nil {
				t.Errorf("%s: %v", method, err)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	for _, id := range all {
		whole(id, "sleeping and waking at once")
	}

	// No room for the save: nothing is written where the next save goes.
	saves := "/var/lib/hutch/boxes/" + a + "/snapshots"
	remote(t, "mount", "-t", "tmpfs", "-o", "size=1m", "none", saves)
	t.Cleanup(func() { remote(t, "sh", "-c", quoteRemote("! mountpoint -q "+saves+" || umount -l "+saves)) })
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := call(ctx, api.BoxSleep, api.IDParams{ID: a}, nil); err == nil {
		t.Fatal("slept with nowhere to save to")
	}
	whole(a, "a failed sleep")
	// gVisor keeps the failed image open until the box stops.
	remote(t, "umount", "-l", saves)
}

// A box whose VM dies as soon as it has the environment's current secret files
// keeps them, and not the ones they replaced (HUTCH-374).
func TestSecretsOutliveTheVM(t *testing.T) {
	s := newSuite(t)
	setConfig(t, "user", `agents = ["claude"]`)
	e := s.environment("secrets", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
	e.secret("replaced.env", "old")
	e.secret("removed.env", "old")
	e.mustPublish("")
	applied, created := "applied-"+s.nonce, "created-"+s.nonce
	cleanupBox(t, applied)
	cleanupBox(t, created)
	s.must("POST", "/v1/boxes", map[string]any{"id": applied, "environment": e.ID}, nil)
	e.secret("replaced.env", "new")
	s.must("DELETE", "/v1/environments/"+e.ID+"/secrets/file?path=removed.env", nil, nil)

	kill := func(id string) {
		remote(t, "sh", "-c", quoteRemote(`kill -9 $(sed -n 's/.*"pid": *\([0-9]*\).*/\1/p' `+boxesDir+id+`/box.json)`))
	}
	s.must("POST", "/v1/environments/"+e.ID+"/apply-config", map[string]any{"boxes": []string{applied}}, nil)
	kill(applied)
	s.must("POST", "/v1/boxes", map[string]any{"id": created, "environment": e.ID}, nil)
	kill(created)
	for _, id := range []string{applied, created} {
		waitFor(t, 2*time.Minute, id+"'s return", func() bool {
			b, err := s.box(id)
			return err == nil && b.Generation > 0 && b.State == api.BoxRunning
		})
		if got, err := sh(id, "cd /workspace; cat replaced.env; ls removed.env 2>/dev/null || true"); err != nil || got != "new" {
			t.Errorf("%s came back with %q, %v", id, got, err)
		}
	}
}

// A box that sleeps while its disk is busy has a working disk after a warm wake
// (HUTCH-334). The more requests finish during the save, the likelier one is
// caught by it: with Firecracker's Async engine this load hung within 5 rounds.
func TestSleepUnderDiskLoad(t *testing.T) {
	disposableRuntime(t)
	id := fmt.Sprintf("diskload-%d", time.Now().Unix())
	cleanupRuntimeBox(t, id)
	mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 2, MemMiB: 1024}, nil)
	sum := inBox(t, id, `dd if=/dev/urandom of="$HOME/data" bs=1M count=256 oflag=direct 2>/dev/null; sha256sum <"$HOME/data"
cat >"$HOME/load.sh" <<'L'
while :; do
	for i in 1 2 3 4 5 6 7 8 9 10 11 12; do dd if="$HOME/data" of=/dev/null bs=4k skip=$((RANDOM % 25000)) count=40000 iflag=direct & done
	for i in 1 2; do dd if=/dev/zero of="$HOME/written$i" bs=4k count=10000 oflag=direct conv=notrunc & done
	wait
done
L
nohup bash "$HOME/load.sh" >/dev/null 2>&1 </dev/null &`)
	for round := range 40 {
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		mustCall(t, api.BoxWake, api.IDParams{ID: id}, nil)
		// Fails by its time limit when the disk doesn't answer.
		inBox(t, id, `dd if="$HOME/data" of=/dev/null bs=1M count=4 iflag=direct 2>/dev/null; dd if=/dev/zero of="$HOME/probe" bs=1M count=1 oflag=direct 2>/dev/null`)
		if round%10 == 9 {
			t.Logf("%d wakes, and the disk answers", round+1)
		}
	}
	if got := inBox(t, id, `sha256sum <"$HOME/data"`); got != sum {
		t.Fatalf("the file's checksum changed from %s to %s", sum, got)
	}
}
