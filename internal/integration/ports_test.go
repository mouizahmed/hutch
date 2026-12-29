//go:build runtime && linux

package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mouizahmed/hutch/internal/api"
)

const (
	chunks = 200 // MiB each way
	// A chunk's time, so that a transfer is still going through three saves and a fork.
	pace = 100 * time.Millisecond
)

// chunk is the i'th MiB of what the box sends and is sent.
func chunk(i int) []byte {
	b := bytes.Repeat([]byte{byte(i)}, 1<<20)
	copy(b, fmt.Sprintf("chunk %d", i))
	return b
}

func chunksSum() string {
	h := sha256.New()
	for i := range chunks {
		h.Write(chunk(i))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// portsServer listens on the box's loopback only: /big sends the chunks, /sum
// answers with the hash of what it is sent, and a websocket echoes.
const portsServer = `
const http = require("http"), crypto = require("crypto");
const s = http.createServer((q, r) => {
  if (q.url === "/sum") {
    const h = crypto.createHash("sha256");
    q.on("data", d => h.update(d));
    q.on("end", () => r.end(h.digest("hex")));
    return;
  }
  if (q.url !== "/big") return r.end("here");
  let i = 0;
  const next = () => {
    if (i === 200) return r.end();
    const b = Buffer.alloc(1 << 20, i & 255);
    b.write("chunk " + i++);
    r.write(b, () => setTimeout(next, 100));
  };
  next();
});
s.requestTimeout = 0;
s.on("upgrade", (q, sock) => {
  const accept = crypto.createHash("sha1").update(q.headers["sec-websocket-key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest("base64");
  sock.write("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n");
  sock.on("error", () => {});
  let have = Buffer.alloc(0);
  sock.on("data", d => {
    have = Buffer.concat([have, d]);
    // Messages are under 126 bytes, and a client's are masked.
    while (have.length >= 6 && have.length >= 6 + (have[1] & 127)) {
      const n = have[1] & 127, mask = have.subarray(2, 6), text = Buffer.from(have.subarray(6, 6 + n));
      for (let i = 0; i < n; i++) text[i] ^= mask[i % 4];
      if ((have[0] & 15) === 8) return sock.end();
      sock.write(Buffer.concat([Buffer.from([0x81, n]), text]));
      have = have.subarray(6 + n);
    }
  });
});
s.listen(8000, "127.0.0.1");
`

// way is one way to a port in a box.
type portWay struct {
	name, base, token string
	client            *http.Client
}

func (p portWay) request(method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, p.base+path, body)
	if err != nil {
		return nil, err
	}
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	res, err := p.client.Do(req)
	if err == nil && res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		err = fmt.Errorf("%s %s: %s: %s", method, path, res.Status, b)
	}
	return res, err
}

func (p portWay) download() error {
	res, err := p.request("GET", "big", nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	h := sha256.New()
	n, err := io.Copy(h, res.Body)
	if got := fmt.Sprintf("%x", h.Sum(nil)); err != nil || got != chunksSum() {
		return fmt.Errorf("download: %d bytes, %v", n, err)
	}
	return nil
}

func (p portWay) upload() error {
	r, w := io.Pipe()
	go func() {
		for i := range chunks {
			if _, err := w.Write(chunk(i)); err != nil {
				return
			}
			time.Sleep(pace)
		}
		w.Close()
	}()
	res, err := p.request("POST", "sum", r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil || string(got) != chunksSum() {
		return fmt.Errorf("upload: the box got %q, %v", got, err)
	}
	return nil
}

func (p portWay) websocket(ctx context.Context) (*websocket.Conn, error) {
	h := http.Header{}
	if p.token != "" {
		h.Set("Authorization", "Bearer "+p.token)
	}
	c, _, err := websocket.Dial(ctx, p.base+"ws", &websocket.DialOptions{HTTPClient: p.client, HTTPHeader: h})
	return c, err
}

func echo(ctx context.Context, c *websocket.Conn, n int) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	want := fmt.Sprintf("message %d", n)
	if err := c.Write(ctx, websocket.MessageText, []byte(want)); err != nil {
		return err
	}
	_, got, err := c.Read(ctx)
	if err != nil || string(got) != want {
		return fmt.Errorf("sent %q, got %q, %v", want, got, err)
	}
	return nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// shell is an SSH session with a shell that keeps what it is told.
type shell struct {
	in     io.WriteCloser
	out    *bufio.Reader
	errout *syncBuffer
	exited chan error
}

func startShell(t *testing.T, args ...string) *shell {
	t.Helper()
	cmd := exec.Command("ssh", append(args, "bash")...)
	s := &shell{errout: &syncBuffer{}, exited: make(chan error, 1)}
	cmd.Stderr = s.errout
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	s.in, s.out = in, bufio.NewReader(out)
	go func() {
		cmd.Process.Wait()
		s.exited <- nil
	}()
	return s
}

func (s *shell) say(t *testing.T, line, want string) {
	t.Helper()
	got := make(chan string, 1)
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		t.Fatalf("ssh: %v: %s", err, s.errout)
	}
	go func() {
		out, _ := s.out.ReadString('\n')
		got <- out
	}()
	select {
	case out := <-got:
		if out != want+"\n" {
			t.Fatalf("ssh %q: %q, want %q: %s", line, out, want, s.errout)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("ssh %q: no answer: %s", line, s.errout)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// A connection to a port lives through saves and a fork, by every way there is
// to a port, and closes when its box sleeps (HUTCH-341).
func TestPorts(t *testing.T) {
	s := newSuite(t)
	id := fmt.Sprintf("ports-%s", s.nonce)
	fork := id + "-fork"
	cleanupBox(t, id)
	cleanupBox(t, fork)
	s.must("POST", "/v1/boxes", map[string]any{"id": id, "image": "base", "vcpus": 2, "mem_mib": 1024}, nil)
	inBox(t, id, `printf '%s' "$1" > /tmp/ports.js
nohup node /tmp/ports.js >/tmp/ports.log 2>&1 </dev/null &
i=0; until ss -ltn | grep -q ':8000 '; do i=$((i+1)); test "$i" -lt 100 || exit 1; sleep 0.1; done`, portsServer)

	// ssh, with a key of its own, over a forward and as `hutch ssh-config` has it.
	key := filepath.Join(s.home, "hutch", "ssh", "id_ed25519")
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	inBox(t, id, `d=/home/dev/.ssh; mkdir -p $d; echo "$1" >> $d/authorized_keys; chown -R dev: $d; chmod 700 $d`, strings.TrimSpace(string(pub)))

	web, sshd := freePort(t), freePort(t)
	forwardSaid := &syncBuffer{}
	forward := exec.Command(filepath.Join(os.Getenv("HUTCH_TEST_FILES"), "hutch"), "forward", id,
		fmt.Sprintf("8000:%d", web), fmt.Sprintf("22:%d", sshd))
	forward.Env = append(os.Environ(), "HOME="+s.home, "XDG_CONFIG_HOME="+s.home)
	forward.Stdout, forward.Stderr = forwardSaid, forwardSaid
	if err := forward.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forward.Process.Kill(); forward.Wait() })
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", sshd)); err == nil {
			c.Close()
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("forward: %v: %s", err, forwardSaid)
		}
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	var share api.ShareCreateResult
	s.must("POST", "/v1/boxes/"+id+"/ports/8000/shares", nil, &share)
	visitor := &http.Client{Jar: jar}
	opened, err := visitor.Get(share.URL)
	if err != nil || opened.StatusCode != http.StatusOK {
		t.Fatalf("share link: %v %+v", err, opened)
	}
	opened.Body.Close()
	ways := []portWay{
		{name: "hutch forward", base: fmt.Sprintf("http://127.0.0.1:%d/", web), client: &http.Client{}},
		// The console's port links are these.
		{name: "/v1 ports", base: "http://127.0.0.1:7420/v1/boxes/" + id + "/ports/8000/", token: s.token, client: &http.Client{}},
		{name: "shared link", base: opened.Request.URL.String(), client: visitor},
	}

	ssh := []string{"-i", key, "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "-o", "BatchMode=yes"}
	shells := map[string]*shell{
		"ssh over hutch forward": startShell(t, append(ssh, "-p", fmt.Sprint(sshd), "dev@127.0.0.1")...),
		"ssh over ssh-proxy": startShell(t, append(ssh, "-o", fmt.Sprintf("ProxyCommand=env HOME=%[1]s XDG_CONFIG_HOME=%[1]s %[2]s ssh-proxy %%h",
			s.home, filepath.Join(os.Getenv("HUTCH_TEST_FILES"), "hutch")), "dev@"+id+".hutch")...),
	}
	for _, sh := range shells {
		sh.say(t, "kept=$$-kept; echo ready", "ready")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	sockets := map[string]*websocket.Conn{}
	var transfers sync.WaitGroup
	var finished atomic.Int32
	for _, w := range ways {
		c, err := w.websocket(ctx)
		if err != nil {
			t.Fatalf("%s: websocket: %v", w.name, err)
		}
		defer c.CloseNow()
		sockets[w.name] = c
		for _, move := range []func() error{w.download, w.upload} {
			transfers.Go(func() {
				if err := move(); err != nil {
					t.Errorf("%s: %v", w.name, err)
				}
				finished.Add(1)
			})
		}
	}
	sent := 0
	exchange := func() {
		t.Helper()
		sent++
		for name, c := range sockets {
			if err := echo(ctx, c, sent); err != nil {
				t.Fatalf("%s: websocket: %v", name, err)
			}
		}
	}
	exchange()
	// A blocked box is still reached every way, open or new.
	s.must("PATCH", "/v1/boxes/"+id+"/network", map[string]any{"egress": "deny"}, nil)
	for range 3 {
		time.Sleep(2 * time.Second)
		remote(t, "hutchd", "box", "checkpoint", id)
		exchange()
		for _, sh := range shells {
			sh.say(t, `echo "${kept#*-}"`, "kept")
		}
	}
	s.must("POST", "/v1/boxes/"+id+"/fork", map[string]any{"name": fork}, nil)
	exchange()
	for _, sh := range shells {
		sh.say(t, `echo "${kept#*-}"`, "kept")
	}
	if n := finished.Load(); n != 0 {
		t.Errorf("%d transfers ended before the saves did: they prove nothing", n)
	}
	// The copy answers for itself, over a connection of its own.
	forked := portWay{name: "the fork", base: "http://127.0.0.1:7420/v1/boxes/" + fork + "/ports/8000/", token: s.token, client: &http.Client{}}
	if c, err := forked.websocket(ctx); err != nil {
		t.Errorf("fork: websocket: %v", err)
	} else {
		if err := echo(ctx, c, 1); err != nil {
			t.Errorf("fork: websocket: %v", err)
		}
		c.CloseNow()
	}
	moved := make(chan struct{})
	go func() { transfers.Wait(); close(moved) }()
	select {
	case <-moved:
	case <-ctx.Done():
		t.Fatal("transfers still run")
	}
	exchange()

	// A sleep closes what is open, at once.
	long, err := ways[0].request("GET", "big", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer long.Body.Close()
	ended := make(chan string, len(sockets)+1)
	for name, c := range sockets {
		go func() {
			c.Read(ctx)
			ended <- name + " websocket"
		}()
	}
	go func() {
		io.Copy(io.Discard, long.Body)
		ended <- "download"
	}()
	s.must("POST", "/v1/boxes/"+id+"/sleep", nil, nil)
	slept := time.After(5 * time.Second)
	for range cap(ended) {
		select {
		case <-ended:
		case <-slept:
			t.Fatal("a connection is still open 5 s after its box went to sleep")
		}
	}
	for name, sh := range shells {
		select {
		case <-sh.exited:
		case <-slept:
			t.Errorf("%s is still open 5 s after its box went to sleep", name)
		}
	}
	why := id + " went to sleep, which closed the connection"
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(forwardSaid.String(), why); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("hutch forward didn't say why: %q", forwardSaid)
		}
	}
	if said := shells["ssh over ssh-proxy"].errout.String(); !strings.Contains(said, why) {
		t.Logf("ssh left before ssh-proxy could say why: %q", said)
	}

	// A locked box's ports stay shut to the API and to shared links.
	s.must("PATCH", "/v1/boxes/"+fork+"/network", map[string]any{"inbound": "locked"}, nil)
	if status, reply, err := s.request("GET", "/v1/boxes/"+fork+"/ports/8000/", nil); err != nil || status != http.StatusForbidden {
		t.Errorf("a locked box's port: %d %s %v", status, reply, err)
	}
	s.must("PATCH", "/v1/boxes/"+id+"/network", map[string]any{"inbound": "locked"}, nil)
	if _, err := ways[2].request("GET", "", nil); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a locked box's shared link: %v", err)
	}
}
