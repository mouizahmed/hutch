//go:build runtime && linux

package integration

// Speed: what creating, forking, sleeping, waking and publishing cost, repeated
// on one box, since some slowdowns only come with repetition. Bytes written
// have limits that fail. Times are printed and fail only when wildly off, since
// CI's machines vary.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

const repeats = 10

// heldProgram holds some hundreds of MB in memory. /?s=N on port 19557 writes N into every
// 4th page of 64 MB of it, 16 MB of changes in thousands of places, and port
// 19558 echoes for the pause watcher.
const heldProgram = `# holds %d MB
use IO::Socket::INET;
my %%listen = (ReuseAddr => 1, Listen => 9, LocalAddr => "0.0.0.0");
my $echo = IO::Socket::INET->new(%%listen, LocalPort => 19558) or die;
unless (fork) { while (my $c = $echo->accept) { print $c $b while sysread($c, $b, 1) } exit }
my $m = "\x07" x (%d << 20);
my $http = IO::Socket::INET->new(%%listen, LocalPort => 19557) or die;
while (1) {
  my $c = $http->accept or next;
  my ($s) = <$c> =~ /s=(\d+)/;
  substr($m, $_ * 16384, 4) = pack("V", $s) for 0 .. 4095;
  print $c "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n", unpack("V", substr($m, 4095 * 16384, 4));
  close $c;
}`

// pauseProgram asks the box for an echo every 5 ms and, once its input closes,
// prints the longest it waited between two answers, in milliseconds.
const pauseProgram = `import select,socket,sys,time
s=socket.create_connection((sys.argv[1],19558),timeout=120)
def echo():
    s.sendall(b'x'); assert s.recv(1)==b'x'
    return time.monotonic()
last=echo(); worst=0
print('ready',flush=True)
while not select.select([sys.stdin],[],[],0.005)[0]:
    now=echo(); worst=max(worst,now-last); last=now
print(int(worst*1000),flush=True)`

// watchPause watches the box at ip until the returned function is called, which
// says the longest the box didn't answer.
func watchPause(t *testing.T, ip string) func() time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	cmd := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", os.Getenv("HUTCH_MACHINE"), "python3", "-c", quoteRemote(pauseProgram), ip)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out := bufio.NewReader(pipe)
	if line, err := out.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("watching the box: %q %v %s", line, err, &stderr)
	}
	return func() time.Duration {
		t.Helper()
		defer cancel()
		in.Close()
		rest, _ := io.ReadAll(out)
		ms, err := strconv.Atoi(strings.TrimSpace(string(rest)))
		if werr := cmd.Wait(); err != nil || werr != nil {
			t.Fatalf("watching the box: %v %v %s", err, werr, &stderr)
		}
		return time.Duration(ms) * time.Millisecond
	}
}

// written is what has been written so far: by hutchd itself, and by everything
// to the disk that holds the boxes.
func written(t *testing.T) (hutchd, disk int64) {
	t.Helper()
	out, err := onMachine(`sync
awk '/^write_bytes:/{print $2}' /proc/$(systemctl show -p MainPID --value hutchd)/io
dev=$(findmnt -n -o MAJ:MIN -T /var/lib/hutch)
awk -v maj="${dev%:*}" -v min="${dev#*:}" '$1==maj && $2==min {printf "%.0f\n", $10*512}' /proc/diskstats`)
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		t.Fatalf("bytes written: %q", out)
	}
	hutchd, err1 := strconv.ParseInt(f[0], 10, 64)
	disk, err2 := strconv.ParseInt(f[1], 10, 64)
	if err1 != nil || err2 != nil {
		t.Fatalf("bytes written: %q", out)
	}
	return hutchd, disk
}

// cost is the most an operation may take. A time is far above what a slow
// machine takes; the bytes are a few times what it writes.
type cost struct {
	time             time.Duration
	hutchdMB, diskMB int64
}

type measured struct {
	times, pauses []time.Duration
	hutchd, disk  []int64
}

func spread[T interface{ ~int64 }](v []T) (median, most T) {
	if len(v) == 0 {
		return 0, 0
	}
	s := slices.Sorted(slices.Values(v))
	return s[len(s)/2], s[len(s)-1]
}

func TestSpeed(t *testing.T) {
	s := newSuite(t)
	backend := os.Getenv("HUTCH_TEST_BACKEND")
	setConfig(t, "user", noAgents)
	e := s.environment("speed", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n[disk]\nsize = \"10G\"\n"})
	e.mustPublish("")

	// gVisor writes a box's whole memory at every save; Firecracker writes what
	// changed, 16 MB of it here.
	save, held := int64(256), 384
	if backend == "gvisor" {
		// Holding more, a 1 GB box can't be saved at all (TestInputs has that).
		save, held = 1024, 192
	}
	limits := map[string]cost{
		"create":       {time: 2 * time.Minute, hutchdMB: 128, diskMB: 512},
		"fork-running": {time: 2 * time.Minute, hutchdMB: save, diskMB: save + 512},
		"fork-asleep":  {time: 2 * time.Minute, hutchdMB: 128, diskMB: 512},
		"sleep":        {time: 2 * time.Minute, hutchdMB: save, diskMB: save + 256},
		"wake":         {time: 2 * time.Minute, hutchdMB: 64, diskMB: 256},
		"publish":      {time: 5 * time.Minute, hutchdMB: 768, diskMB: 1024},
		// The first save after a cold boot: what the box has used, not its size.
		"first-sleep": {time: 2 * time.Minute, hutchdMB: 640, diskMB: 896},
	}
	order := []string{"create", "fork-running", "fork-asleep", "sleep", "wake", "publish", "first-sleep"}
	all := map[string]*measured{}
	for _, op := range order {
		all[op] = &measured{}
	}
	// measure runs one repeat of op and holds it to its limits.
	measure := func(op string, repeat int, pausedAt string, run func()) {
		t.Helper()
		m, limit := all[op], limits[op]
		var resumed func() time.Duration
		if pausedAt != "" {
			resumed = watchPause(t, pausedAt)
		}
		hutchd, disk := written(t)
		started := time.Now()
		run()
		took := time.Since(started)
		var paused time.Duration
		if resumed != nil {
			paused = resumed()
			m.pauses = append(m.pauses, paused)
		}
		hutchd2, disk2 := written(t)
		hutchd, disk = (hutchd2-hutchd)>>20, (disk2-disk)>>20
		m.times, m.hutchd, m.disk = append(m.times, took), append(m.hutchd, hutchd), append(m.disk, disk)
		t.Logf("SPEED %s %s #%d: %s, hutchd wrote %d MB, the disk %d MB, paused %s", backend, op, repeat, took.Round(time.Millisecond), hutchd, disk, paused)
		if took > limit.time {
			t.Errorf("%s #%d took %s, over %s", op, repeat, took, limit.time)
		}
		if hutchd > limit.hutchdMB || disk > limit.diskMB {
			t.Errorf("%s #%d: hutchd wrote %d MB and the disk %d MB, over %d and %d", op, repeat, hutchd, disk, limit.hutchdMB, limit.diskMB)
		}
		if paused > 30*time.Second {
			t.Errorf("%s #%d paused the box for %s", op, repeat, paused)
		}
	}

	box := "speed-" + s.nonce
	cleanupBox(t, box)
	s.must("POST", "/v1/boxes", map[string]any{"id": box, "environment": e.ID}, nil)
	if _, err := sh(box, `printf %s `+quoteRemote(fmt.Sprintf(heldProgram, held, held))+` > held.pl; nohup perl held.pl >/tmp/held.log 2>&1 </dev/null &
i=0; until curl -fs 'localhost:19557/?s=0' >/dev/null; do i=$((i+1)); test "$i" -lt 100 || exit 1; sleep 0.2; done`); err != nil {
		t.Fatal(err)
	}
	dirty := func(n int) {
		t.Helper()
		if got, err := sh(box, fmt.Sprintf("curl -fsS 'localhost:19557/?s=%d'", n)); err != nil || got != fmt.Sprint(n) {
			t.Fatalf("the box's memory holds %q: %v", got, err)
		}
	}
	ip := func() string {
		t.Helper()
		var boxes []api.Box
		mustCall(t, api.BoxList, struct{}{}, &boxes)
		i := slices.IndexFunc(boxes, func(b api.Box) bool { return b.ID == box })
		if i < 0 || boxes[i].ReachIP == "" {
			t.Fatalf("no address for %s", box)
		}
		return boxes[i].ReachIP
	}
	// Its next save writes all that the program holds.
	s.must("POST", "/v1/boxes/"+box+"/sleep", nil, nil)
	s.must("POST", "/v1/boxes/"+box+"/wake", nil, nil)

	fork := func(op string, n int, pausedAt string) {
		id := fmt.Sprintf("%s-%d-%s", op, n, s.nonce)
		cleanupBox(t, id)
		measure(op, n, pausedAt, func() { s.must("POST", "/v1/boxes/"+box+"/fork", map[string]any{"name": id}, nil) })
		removeBox(t, id)
	}
	for n := 1; n <= repeats; n++ {
		id := fmt.Sprintf("new-%d-%s", n, s.nonce)
		cleanupBox(t, id)
		measure("create", n, "", func() { s.must("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID}, nil) })
		removeBox(t, id)

		dirty(2*n - 1)
		fork("fork-running", n, ip())
		dirty(2 * n)
		measure("sleep", n, "", func() { s.must("POST", "/v1/boxes/"+box+"/sleep", nil, nil) })
		fork("fork-asleep", n, "")
		measure("wake", n, "", func() { s.must("POST", "/v1/boxes/"+box+"/wake", nil, nil) })
	}
	for n := 1; n <= repeats; n++ {
		measure("publish", n, "", func() { s.must("POST", "/v1/environments/"+e.ID+"/template-snapshot", map[string]any{}, nil) })
	}
	s.must("POST", "/v1/boxes/"+box+"/sleep", nil, nil)
	for n := 1; n <= 3; n++ {
		remote(t, "hutchd", "box", "archive", box)
		s.must("POST", "/v1/boxes/"+box+"/wake", nil, nil)
		if _, err := sh(box, "true"); err != nil {
			t.Fatal(err)
		}
		measure("first-sleep", n, "", func() { s.must("POST", "/v1/boxes/"+box+"/sleep", nil, nil) })
	}

	t.Logf("TABLE %s | operation | time median/max | hutchd MB median/max | disk MB median/max | paused median/max", backend)
	for _, op := range order {
		m := all[op]
		t1, t2 := spread(m.times)
		h1, h2 := spread(m.hutchd)
		d1, d2 := spread(m.disk)
		p1, p2 := spread(m.pauses)
		t.Logf("TABLE %s | %s | %s / %s | %d / %d | %d / %d | %s / %s", backend, op,
			t1.Round(time.Millisecond), t2.Round(time.Millisecond), h1, h2, d1, d2, p1, p2)
	}
}
