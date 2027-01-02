package server

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// fakeAgent is Claude Code in box b1: each run says what lines holds and exits
// with code, or goes on until it's let go or its caller leaves.
type fakeAgent struct {
	mu    sync.Mutex
	lines []string
	code  int
	hold  chan struct{} // nil: it ends at once
	gone  chan struct{} // gets one for each run cut off
	argv  []string      // of the last run
}

func (a *fakeAgent) say(code int, hold chan struct{}, lines ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lines, a.code, a.hold = lines, code, hold
}

func runServer(t *testing.T) (*Server, *fakeAgent, func(method, path string, body any) (int, string)) {
	t.Helper()
	s := newTestServer(t)
	a := &fakeAgent{gone: make(chan struct{}, 8)}
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxExec: rpc.Typed(func(ctx context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			if !slices.Contains(p.Argv, attachedScript) {
				return rpc.ExitCode(0), nil
			}
			said, err := exec.CommandContext(ctx, p.Argv[0], p.Argv[1:]...).Output()
			if err != nil {
				return rpc.ExitCode(1), out.Stdout(said)
			}
			return rpc.ExitCode(0), nil
		}),
	}, rpc.Streams{
		api.BoxExecIn: func(ctx context.Context, raw json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var p api.ExecParams
			if err := rpc.Decode(raw, &p); err != nil {
				return err
			}
			var in guestproto.Input
			_ = wire.Read(conn, &in)
			if !strings.Contains(strings.Join(p.Argv, " "), "claude") {
				return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit})
			}
			a.mu.Lock()
			a.argv = p.Argv
			lines, code, hold := a.lines, a.code, a.hold
			a.mu.Unlock()
			for _, l := range lines {
				if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte(l + "\n")}); err != nil {
					return err
				}
			}
			if hold != nil {
				left := make(chan struct{})
				go func() {
					_, _ = io.Copy(io.Discard, conn)
					close(left)
				}()
				select {
				case <-hold:
				case <-left:
					a.gone <- struct{}{}
					return nil
				}
			}
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: code})
		},
	})
	testBox(t, s)
	tok, err := s.createToken(api.TokenCreateParams{Name: "t", Scopes: []string{"run"}, Boxes: []string{"b1"}})
	if err != nil {
		t.Fatal(err)
	}
	h := s.HTTPHandler()
	return s, a, func(method, path string, body any) (int, string) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequestWithContext(t.Context(), method, "http://localhost"+path, strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+tok.Secret)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
}

const (
	sayHi  = `{"type":"assistant","session_id":"s1","message":{"content":[{"type":"text","text":"hi"}]}}`
	useLs  = `{"type":"assistant","session_id":"s1","message":{"content":[{"type":"tool_use","id":"1","name":"Bash","input":{"command":"ls"}}]}}`
	saidHi = `{"type":"result","session_id":"s1","result":"hi","usage":{"input_tokens":3,"output_tokens":1}}`
)

func decodeRun(t *testing.T, body string) (r api.Run) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return r
}

// endedRun waits for a run to end.
func endedRun(t *testing.T, call func(method, path string, body any) (int, string), id string) api.Run {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		_, body := call("GET", "/v1/boxes/b1/runs/"+id, nil)
		if r := decodeRun(t, body); r.State != api.RunRunning {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatal("the run never ended")
		}
	}
}

func TestRunsAreKeptAsConversations(t *testing.T) {
	s, a, call := runServer(t)
	a.say(0, nil, sayHi, useLs, saidHi)
	if code, body := call("POST", "/v1/boxes/b1/run", map[string]any{"prompt": "first", "agent": "claude"}); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	code, body := call("POST", "/v1/boxes/b1/run", api.DetachedRun{RunParams: api.RunParams{Prompt: "second", Agent: "claude", SessionID: "s1"}, Detach: true})
	if code != http.StatusAccepted {
		t.Fatalf("detached: %d %s", code, body)
	}
	second := endedRun(t, call, decodeRun(t, body).ID)

	_, body = call("GET", "/v1/boxes/b1/runs", nil)
	var runs []api.Run
	if err := json.Unmarshal([]byte(body), &runs); err != nil || len(runs) != 2 {
		t.Fatalf("%v: %s", err, body)
	}
	first := runs[1]
	if first.Prompt != "first" || runs[0].ID != second.ID || first.Conversation != first.ID || second.Conversation != first.ID {
		t.Errorf("the reply isn't in the conversation it continues: %s", body)
	}
	if runs[0].Events != nil {
		t.Error("the list has the events")
	}
	if second.State != api.RunDone || second.Text != "hi" || second.SessionID != "s1" || second.ExitCode == nil || second.Ended == nil {
		t.Errorf("the run: %+v", second)
	}
	for _, ev := range second.Events {
		if ev.Raw != nil {
			t.Errorf("kept what the agent sent %s as", ev.Type)
		}
	}
	if code, _ := call("GET", "/v1/boxes/b1/runs/run_nope", nil); code != http.StatusNotFound {
		t.Errorf("a run that isn't there: %d", code)
	}

	// Asked and answered may hold secrets: neither is in the database as it is.
	var prompt, events []byte
	if err := s.store.readDB.QueryRow(`SELECT prompt, events FROM runs WHERE id = ?`, second.ID).Scan(&prompt, &events); err != nil || strings.Contains(string(prompt), "second") {
		t.Errorf("the prompt is stored in the clear (%v)", err)
	}
	if err := s.store.deleteBox("b1", "test"); err != nil {
		t.Fatal(err)
	}
	if left, err := s.store.boxRuns("b1"); err != nil || len(left) != 0 {
		t.Errorf("a removed box left %d runs (%v)", len(left), err)
	}
}

func TestAttachedFilesReachTheAgentByPath(t *testing.T) {
	_, a, call := runServer(t)
	a.say(0, nil, sayHi, saidHi)
	dir := t.TempDir()
	shot := filepath.Join(dir, "my shot.png")
	if err := os.WriteFile(shot, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, body := call("POST", "/v1/boxes/b1/run", map[string]any{"prompt": "fix this", "agent": "claude", "detach": true, "attachments": []string{shot}})
	r := endedRun(t, call, decodeRun(t, body).ID)
	if r.Prompt != "fix this" || !slices.Equal(r.Attachments, []string{shot}) {
		t.Errorf("kept as %q with %q", r.Prompt, r.Attachments)
	}
	if got := a.argv[len(a.argv)-1]; !strings.HasPrefix(got, "fix this\n") || !strings.Contains(got, "\n- "+shot) {
		t.Errorf("the agent got %q", got)
	}

	a.argv = nil
	for want, files := range map[string][]string{
		"/workspace/no-such-shot.png is not in the box": {shot, "no-such-shot.png"},
		dir + " is not a file":                          {dir},
		"at most 10":                                    slices.Repeat([]string{shot}, 11),
	} {
		for _, how := range []string{"", "detach", "stream"} {
			code, body := call("POST", "/v1/boxes/b1/run", map[string]any{"prompt": "go", "agent": "claude", "attachments": files, cmp.Or(how, "stream"): how != ""})
			if code != http.StatusBadRequest || !strings.Contains(body, want) {
				t.Errorf("%s: %d %s, want a refusal with %q", how, code, body, want)
			}
		}
	}
	if _, body := call("GET", "/v1/boxes/b1/runs", nil); a.argv != nil || strings.Count(body, `"id"`) != 1 {
		t.Errorf("a refused run began: %q %s", a.argv, body)
	}
}

func TestADetachedRunIsFollowedAndStopped(t *testing.T) {
	_, a, call := runServer(t)
	hold := make(chan struct{})
	a.say(0, hold, sayHi)
	_, body := call("POST", "/v1/boxes/b1/run", map[string]any{"prompt": "go", "agent": "claude", "detach": true})
	id := decodeRun(t, body).ID

	// Following it goes on until it ends, with what came before.
	followed := make(chan string, 1)
	go func() {
		_, body := call("GET", "/v1/boxes/b1/runs/"+id+"?stream=1", nil)
		followed <- body
	}()
	select {
	case body := <-followed:
		t.Fatalf("stopped following a run under way: %s", body)
	case <-time.After(200 * time.Millisecond):
	}
	code, body := call("POST", "/v1/boxes/b1/runs/"+id+"/stop", nil)
	if r := decodeRun(t, body); code != http.StatusOK || r.State != api.RunStopped {
		t.Errorf("stopped: %d %s", code, body)
	}
	select {
	case <-a.gone:
	case <-time.After(5 * time.Second):
		t.Error("the agent wasn't stopped")
	}
	if body := <-followed; !strings.Contains(body, `"text":"hi"`) {
		t.Errorf("followed: %q", body)
	}
	if _, body := call("POST", "/v1/boxes/b1/runs/"+id+"/stop", nil); decodeRun(t, body).State != api.RunStopped {
		t.Errorf("stopped again: %s", body)
	}

	a.say(2, nil)
	_, body = call("POST", "/v1/boxes/b1/run", map[string]any{"prompt": "go", "agent": "claude", "detach": true})
	if r := endedRun(t, call, decodeRun(t, body).ID); r.State != api.RunFailed || r.ExitCode == nil || *r.ExitCode != 2 {
		t.Errorf("a run whose agent failed: %+v", r)
	}
}

func TestAnAttachedRunEndsWithItsCaller(t *testing.T) {
	s, a, call := runServer(t)
	a.say(0, make(chan struct{}), sayHi)
	ctx, cancel := context.WithCancel(t.Context())
	done := background(func() error {
		return s.runKept(ctx, api.RunParams{ID: "b1", Agent: "claude", Prompt: "go"}, func(headless.Event) error { cancel(); return nil })
	})
	if err := ends(t, done); err == nil {
		t.Error("the run went on without its caller")
	}
	runs, err := s.store.boxRuns("b1")
	if err != nil || len(runs) != 1 {
		t.Fatalf("%v %v", runs, err)
	}
	if r := endedRun(t, call, runs[0].ID); r.State != api.RunStopped || r.Error == "" {
		t.Errorf("kept as %+v", r)
	}
}

func TestARestartEndsTheRunsUnderWay(t *testing.T) {
	s := newTestServer(t)
	if err := s.store.addRun(api.Run{ID: "run_1", Box: "b1", Conversation: "run_1", State: api.RunRunning, Started: time.Now(), Prompt: "go"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.interruptRuns(time.Now()); err != nil {
		t.Fatal(err)
	}
	if r, err := s.store.run("run_1"); err != nil || r.State != api.RunFailed || !strings.Contains(r.Error, "restarted") || r.Prompt != "go" {
		t.Errorf("%+v %v", r, err)
	}
}

func TestRunsHaveLimits(t *testing.T) {
	s := newTestServer(t)
	start := time.Now()
	for i := range runsKept + 5 {
		id := "run_" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		if err := s.store.addRun(api.Run{ID: id, Box: "b1", Conversation: id, State: api.RunDone, Started: start.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if runs, err := s.store.boxRuns("b1"); err != nil || len(runs) != runsKept || runs[len(runs)-1].ID != "run_Af" {
		t.Errorf("kept %d runs (%v)", len(runs), err)
	}

	r := &agentRun{info: api.Run{ID: "run_x", State: api.RunRunning}, changed: make(chan struct{}), unsaved: true}
	big := strings.Repeat("x", runToolBytes+1)
	for range 2 * runBytes / runToolBytes {
		s.addRunEvent(r, headless.Event{Type: headless.EventToolResult, ToolOutput: big})
	}
	s.addRunEvent(r, headless.Event{Type: headless.EventResult, Text: "done"})
	got, size := r.snapshot(), 0
	for _, ev := range got.Events {
		size += len(ev.ToolOutput)
	}
	if last := got.Events[len(got.Events)-1]; !got.Truncated || size > runBytes || last.Text != "done" {
		t.Errorf("kept %d bytes of %d events, truncated %t, ending in %s", size, len(got.Events), got.Truncated, last.Type)
	}
}
