package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// execBox is a worker that runs box commands as real processes here, in their
// own process group that it kills when the call ends early, as hutch-guest does.
type execBox struct {
	params chan api.ExecParams
	killed chan struct{} // closed when a call ended before its command did
}

func (e *execBox) run(ctx context.Context, p api.ExecParams, stdin []byte) (stdout, stderr []byte, code int, err error) {
	select {
	case e.params <- p:
	default:
	}
	c := exec.Command(p.Argv[0], p.Argv[1:]...)
	c.Env = append(os.Environ(), p.Env...)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	if err := c.Start(); err != nil {
		return nil, nil, 0, err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		code, err = exitOf(err)
		return out.Bytes(), errb.Bytes(), code, err
	case <-ctx.Done():
		syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		<-done
		close(e.killed)
		return out.Bytes(), errb.Bytes(), 0, ctx.Err()
	}
}

func (e *execBox) mux() (rpc.Mux, rpc.Streams) {
	return rpc.Mux{
		api.BoxExec: func(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			stdout, stderr, code, err := e.run(ctx, p, nil)
			if err != nil {
				return nil, err
			}
			_ = out.Stdout(stdout)
			_ = out.Stderr(stderr)
			return rpc.ExitCode(code), nil
		},
	}, rpc.Streams{
		api.BoxExecIn: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			var in []byte
			for {
				var msg guestproto.Input
				if err := wire.Read(conn, &msg); err != nil {
					return err
				}
				if msg.Type == guestproto.InputEOF {
					break
				}
				in = append(in, msg.Data...)
			}
			stdout, stderr, code, err := e.run(ctx, p, in)
			if err != nil {
				return err
			}
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: stdout})
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStderr, Data: stderr})
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: code})
		},
	}
}

func execBoxServer(t *testing.T) (*Server, *execBox, string, string) {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	eb := &execBox{params: make(chan api.ExecParams, 8), killed: make(chan struct{})}
	mux, streams := eb.mux()
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true}, mux, streams)
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	return s, eb, ts.URL, admin.Secret
}

func pollCommand(t *testing.T, url, token string) api.Command {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		c := readBody[api.Command](t, doHTTPJSON(t, http.MethodGet, url, token, nil))
		if c.Status != api.CommandRunning {
			return c
		}
	}
	t.Fatal("the command never finished")
	return api.Command{}
}

func TestUpgradeListsRunningCommands(t *testing.T) {
	s, worker, url, token := execBoxServer(t)
	check := func() []api.RunningCommand {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodGet, url+"/v1/upgrade", token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/upgrade = %d", resp.StatusCode)
		}
		return readBody[[]api.RunningCommand](t, resp)
	}
	if got := check(); len(got) != 0 {
		t.Fatalf("idle lead lists commands: %+v", got)
	}
	gate := filepath.Join(t.TempDir(), "finish")
	release := func() { _ = os.WriteFile(gate, nil, 0o600) }
	defer release()
	p := api.ExecParams{ID: "b1", Argv: []string{"sh", "-c", `while [ ! -f "$1" ]; do sleep 0.02; done`, "_", gate}}
	detached, err := s.startCommand(t.Context(), p, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-worker.params:
	case <-time.After(5 * time.Second):
		t.Fatal("detached exec didn't start")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.boxExec(t.Context(), raw, rpc.NewOutWriters(io.Discard, io.Discard))
		done <- err
	}()
	select {
	case <-worker.params:
	case err := <-done:
		t.Fatalf("foreground exec stopped before listing: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("foreground exec didn't start")
	}
	got := check()
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c := pollCommand(t, url+"/v1/boxes/b1/commands/"+detached.ID, token); c.Status != api.CommandExited || c.ExitCode != 0 {
		t.Fatalf("detached command did not exit normally: %+v", c)
	}
	if len(got) != 2 || got[0] != (api.RunningCommand{Box: "b1", Executable: "sh"}) ||
		got[1] != (api.RunningCommand{Box: "b1", Executable: "sh", ID: detached.ID}) {
		t.Fatalf("running commands = %+v, want foreground and detached execs", got)
	}
	if got := check(); len(got) != 0 {
		t.Fatalf("finished commands still listed: %+v", got)
	}
}

func TestExecTimeoutKillsAndReports(t *testing.T) {
	_, eb, url, token := execBoxServer(t)
	res := readBody[execHTTPResponse](t, doHTTPJSON(t, http.MethodPost, url+"/v1/boxes/b1/exec", token,
		map[string]any{"command": "echo partial; exec sleep 30", "timeout": 1}))
	if !res.TimedOut || res.ExitCode != 124 || res.Stdout != "" && res.Stdout != "partial\n" {
		t.Fatalf("timed out exec = %+v", res)
	}
	select {
	case <-eb.killed:
	case <-time.After(5 * time.Second):
		t.Fatal("the command was not killed when the timeout passed")
	}

	for _, bad := range []int{-1, execMaxTimeout + 1} {
		wantStatus(t, doHTTPJSON(t, http.MethodPost, url+"/v1/boxes/b1/exec", token,
			map[string]any{"command": "true", "timeout": bad}), http.StatusBadRequest, "timeout out of range")
	}
	ok := readBody[execHTTPResponse](t, doHTTPJSON(t, http.MethodPost, url+"/v1/boxes/b1/exec", token, map[string]any{"command": "true"}))
	if ok.TimedOut || ok.ExitCode != 0 {
		t.Fatalf("a command inside its timeout = %+v", ok)
	}
}

func TestExecEnvAndStdinReachTheCommandAndAreNeverLogged(t *testing.T) {
	s, eb, url, token := execBoxServer(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	const secretEnv, secretIn = "hunter2-env-secret", "hunter2-stdin-secret"
	check := `test "$TOKEN" = ` + secretEnv + ` && test "$(cat)" = ` + secretIn + ` && echo ok`
	body := map[string]any{"command": check, "env": map[string]string{"TOKEN": secretEnv}, "stdin": secretIn}

	res := readBody[execHTTPResponse](t, doHTTPJSON(t, http.MethodPost, url+"/v1/boxes/b1/exec", token, body))
	if res.ExitCode != 0 || res.Stdout != "ok\n" {
		t.Fatalf("env and stdin did not reach the command: %+v", res)
	}
	if p := <-eb.params; len(p.Env) != 1 || p.Env[0] != "TOKEN="+secretEnv {
		t.Fatalf("env sent to the box = %v", p.Env)
	}

	// A detached command is kept; env and stdin are not part of it.
	body["detach"] = true
	resp := doHTTPJSON(t, http.MethodPost, url+"/v1/boxes/b1/exec", token, body)
	started := readBody[api.Command](t, resp)
	if resp.StatusCode != http.StatusAccepted || started.ID == "" || started.Status != api.CommandRunning {
		t.Fatalf("detach = %d %+v", resp.StatusCode, started)
	}
	done := pollCommand(t, url+"/v1/boxes/b1/commands/"+started.ID, token)
	raw, _ := json.Marshal(done)
	if done.Status != api.CommandExited || done.Stdout != "ok\n" {
		t.Fatalf("detached command = %s", raw)
	}

	rows, err := s.store.readDB.Query(`SELECT kind || ' ' || message FROM events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := string(raw) + logs.String()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		seen += line
	}
	if strings.Contains(seen, secretEnv) || strings.Contains(seen, secretIn) {
		t.Fatalf("a secret reached an event, the log or the stored command: %s", seen)
	}
}

func TestDetachedCommandIsReadableAfterItEnds(t *testing.T) {
	s, _, url, token := execBoxServer(t)
	start := func(body map[string]any) api.Command {
		body["detach"] = true
		return readBody[api.Command](t, doHTTPJSON(t, http.MethodPost, url+"/v1/boxes/b1/exec", token, body))
	}

	c := start(map[string]any{"command": "echo out; echo err >&2; exit 3"})
	cmdURL := url + "/v1/boxes/b1/commands/" + c.ID
	done := pollCommand(t, cmdURL, token)
	if done.Status != api.CommandExited || done.ExitCode != 3 || done.Stdout != "out\n" || done.Stderr != "err\n" || done.Finished == nil {
		t.Fatalf("detached command = %+v", done)
	}
	if again := pollCommand(t, cmdURL, token); again.Stdout != "out\n" {
		t.Fatalf("read again = %+v", again)
	}

	// Another box's ID or an unknown one is not found.
	wantStatus(t, doHTTPJSON(t, http.MethodGet, url+"/v1/boxes/b2/commands/"+c.ID, token, nil), http.StatusNotFound, "other box")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, cmdURL+"x", token, nil), http.StatusNotFound, "unknown command")

	// A detached command past its timeout is killed and says so.
	late := start(map[string]any{"command": "exec sleep 30", "timeout": 1})
	if got := pollCommand(t, url+"/v1/boxes/b1/commands/"+late.ID, token); got.Status != api.CommandTimedOut || got.ExitCode != 124 {
		t.Fatalf("timed out detached command = %+v", got)
	}

	// Output is bounded.
	big := start(map[string]any{"command": "head -c 2000000 /dev/zero | tr '\\0' a"})
	if got := pollCommand(t, url+"/v1/boxes/b1/commands/"+big.ID, token); len(got.Stdout) != commandOutputBytes || !got.Truncated {
		t.Fatalf("big output: %d bytes, truncated %v", len(got.Stdout), got.Truncated)
	}

	// MCP reaches the same commands.
	tok := &api.APIToken{Scopes: []string{"exec"}, Boxes: []string{"b1"}}
	command := func(tool string, args map[string]any) (c api.Command, err error) {
		text, err := mcpTool(t, s, tok, tool, args)
		if err == nil {
			err = json.Unmarshal([]byte(text), &c)
		}
		return c, err
	}
	m, err := command("hutch_exec", map[string]any{"box": "b1", "command": "echo mcp", "env": map[string]string{"A": "b"}, "detach": true})
	if err != nil || m.Status != api.CommandRunning {
		t.Fatalf("hutch_exec, detached = %+v, %v", m, err)
	}
	if got := pollCommand(t, url+"/v1/boxes/b1/commands/"+m.ID, token); got.Stdout != "mcp\n" {
		t.Fatalf("MCP command = %+v", got)
	}
	if got, err := command("hutch_get_command", map[string]any{"box": "b1", "id": m.ID}); err != nil || got.Status != api.CommandExited {
		t.Fatalf("hutch_get_command = %+v, %v", got, err)
	}
	if _, err := command("hutch_get_command", map[string]any{"box": "b2", "id": m.ID}); err == nil {
		t.Fatal("a token limited to b1 read a command of b2")
	}
}

// A command line may hold a password, so the database keeps it sealed.
func TestCommandLinesAreSealed(t *testing.T) {
	s, _, _, _ := execBoxServer(t)
	const word = "made-up-argument"
	conn, client := net.Pipe()
	client.Close()
	raw, _ := json.Marshal(api.ExecParams{ID: "b1", Argv: []string{"deploy", word}})
	_ = s.boxExecIn(t.Context(), raw, conn)
	var stored []byte
	if err := s.store.readDB.QueryRow(`SELECT message FROM events WHERE box_id = 'b1' AND kind = ?`, api.BoxExec).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte(word)) {
		t.Fatalf("the command line is stored as it was given: %q", stored)
	}
	if line, err := s.store.userKey.Open("event/b1", stored); err != nil || string(line) != "deploy "+word {
		t.Fatalf("opened %q, %v", line, err)
	}
}
