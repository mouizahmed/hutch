package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A box's headless runs are kept with their events, however they were started,
// until the box is removed: its newest runsKept, each up to runBytes of events.
const (
	runsKept     = 100
	runBytes     = 1 << 20
	runToolBytes = 16 << 10
	// runsAtOnce bounds the ones nobody waits for.
	runsAtOnce = 64
	// runSaveAfter is how much of a run a hutchd that dies may lose.
	runSaveAfter = 5 * time.Second
)

var errRunStopped = errors.New("the run was stopped")

// agentRun is a headless run under way.
type agentRun struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	info    api.Run // with its events
	size    int
	stopped bool
	unsaved bool
	changed chan struct{}
}

type runTable struct {
	mu sync.Mutex
	m  map[string]*agentRun
}

func (t *runTable) get(id string) *agentRun {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[id]
}

func (r *agentRun) snapshot() api.Run {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.info
	out.Events = slices.Clone(out.Events)
	return out
}

// keptEvent is ev as it's kept: without what the agent sent it as, and with a
// tool's input and output cut short. It says whether anything was dropped, and
// ok is false for an event with nothing to show.
func keptEvent(ev headless.Event) (_ headless.Event, cut, ok bool) {
	ev.Raw = nil
	switch ev.Type {
	case headless.EventText, headless.EventThinking, headless.EventStderr:
		if ev.Text == "" {
			return ev, false, false
		}
	case headless.EventToolUse:
		if len(ev.ToolInput) > runToolBytes {
			ev.ToolInput, _ = json.Marshal(strings.ToValidUTF8(string(ev.ToolInput[:runToolBytes]), "") + "…")
			cut = true
		}
	case headless.EventToolResult:
		if len(ev.ToolOutput) > runToolBytes {
			ev.ToolOutput = strings.ToValidUTF8(ev.ToolOutput[:runToolBytes], "") + "…"
			cut = true
		}
	case headless.EventSession, headless.EventResult, headless.EventError, headless.EventExit:
	}
	return ev, cut, true
}

func (s *Server) addRunEvent(r *agentRun, ev headless.Event) {
	kept, cut, ok := keptEvent(ev)
	r.mu.Lock()
	defer r.mu.Unlock()
	if ev.SessionID != "" {
		r.info.SessionID = ev.SessionID
	}
	if ev.Type == headless.EventExit {
		r.info.ExitCode = ev.ExitCode
	}
	if !ok {
		return
	}
	size := len(kept.Text) + len(kept.ToolInput) + len(kept.ToolOutput)
	ends := ev.Type == headless.EventResult || ev.Type == headless.EventError || ev.Type == headless.EventExit
	if r.size+size > runBytes && !ends {
		r.info.Truncated = true
		return
	}
	r.size += size
	r.info.Truncated = r.info.Truncated || cut
	r.info.Events = append(r.info.Events, kept)
	close(r.changed)
	r.changed = make(chan struct{})
	if !r.unsaved {
		r.unsaved = true
		time.AfterFunc(runSaveAfter, func() { s.saveRun(r) })
	}
}

// saveRun writes a run still under way; finishRun writes how it ended.
func (s *Server) saveRun(r *agentRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsaved = false
	if r.info.State != api.RunRunning {
		return
	}
	if err := s.store.updateRun(r.info); err != nil {
		log.Printf("run %s: save it: %v", r.info.ID, err)
	}
}

// beginRun records a run of p, whose defaults are filled in, and returns the
// context it lives in.
func (s *Server) beginRun(ctx context.Context, p api.RunParams, detached bool) (context.Context, *agentRun, error) {
	s.runs.mu.Lock()
	defer s.runs.mu.Unlock()
	if detached && len(s.runs.m) >= runsAtOnce {
		return nil, nil, rpc.Errorf(rpc.Conflict, "%d agent runs are already under way", runsAtOnce)
	}
	id := "run_" + randomHex(8)
	conversation, err := s.store.conversationOf(p.ID, p.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if conversation == "" {
		conversation = id
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &agentRun{cancel: cancel, done: make(chan struct{}), changed: make(chan struct{}), info: api.Run{ID: id, Box: p.ID, Conversation: conversation,
		Agent: p.Agent, SessionID: p.SessionID, Prompt: p.Prompt, Attachments: p.Attachments, State: api.RunRunning, Started: time.Now().UTC(), Events: []headless.Event{}}}
	if err := s.store.addRun(r.info); err != nil {
		cancel()
		return nil, nil, fmt.Errorf("record the run: %w", err)
	}
	if s.runs.m == nil {
		s.runs.m = map[string]*agentRun{}
	}
	s.runs.m[id] = r
	return ctx, r, nil
}

func (s *Server) finishRun(ctx context.Context, r *agentRun, err error) error {
	now := time.Now().UTC()
	r.mu.Lock()
	r.info.Ended = &now
	switch {
	case r.stopped:
		err = errRunStopped
		r.info.State = api.RunStopped
	case ctx.Err() != nil:
		r.info.State, r.info.Error = api.RunStopped, "whoever ran it went away"
	case err != nil:
		r.info.State, r.info.Error = api.RunFailed, rpc.Plain(err)
	case r.info.ExitCode != nil && *r.info.ExitCode != 0:
		r.info.State = api.RunFailed
	default:
		r.info.State = api.RunDone
	}
	if serr := s.store.updateRun(r.info); serr != nil {
		log.Printf("run %s: record its end: %v", r.info.ID, serr)
	}
	close(r.changed)
	r.changed = make(chan struct{})
	r.mu.Unlock()
	r.cancel()
	s.runs.mu.Lock()
	delete(s.runs.m, r.info.ID)
	s.runs.mu.Unlock()
	close(r.done)
	return err
}

// runKept is runHeadless with the run kept. It ends with ctx.
func (s *Server) runKept(ctx context.Context, p api.RunParams, emit func(headless.Event) error) error {
	p, err := s.prepareRun(ctx, p)
	if err != nil {
		return err
	}
	ctx, r, err := s.beginRun(ctx, p, false)
	if err != nil {
		return err
	}
	return s.finishRun(ctx, r, s.runHeadless(ctx, p, func(ev headless.Event) error {
		s.addRunEvent(r, ev)
		return emit(ev)
	}))
}

// startRun starts a run that nobody has to wait for.
func (s *Server) startRun(ctx context.Context, p api.RunParams) (api.Run, error) {
	p, err := s.prepareRun(ctx, p)
	if err != nil {
		return api.Run{}, err
	}
	ctx, r, err := s.beginRun(context.WithoutCancel(ctx), p, true)
	if err != nil {
		return api.Run{}, err
	}
	started := r.snapshot()
	go func() {
		_ = s.finishRun(ctx, r, s.runHeadless(ctx, p, func(ev headless.Event) error {
			s.addRunEvent(r, ev)
			return nil
		}))
	}()
	return started, nil
}

// keptRun is a run of box with its events, as far as it is.
func (s *Server) keptRun(box, id string) (api.Run, error) {
	var got api.Run
	var err error
	if r := s.runs.get(id); r != nil {
		got = r.snapshot()
	} else {
		got, err = s.store.run(id)
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && got.Box != box {
		return api.Run{}, rpc.Errorf(rpc.NotFound, "no run %q in box %q", id, box)
	}
	got.Text = headlessResult(got.Events).Text
	return got, err
}

// followRun passes emit a run's events from the first, until it has ended.
func (s *Server) followRun(ctx context.Context, box, id string, emit func(headless.Event) error) error {
	r := s.runs.get(id)
	if r == nil {
		got, err := s.keptRun(box, id)
		for i := 0; err == nil && i < len(got.Events); i++ {
			err = emit(got.Events[i])
		}
		return err
	}
	for next := 0; ; {
		r.mu.Lock()
		batch := slices.Clone(r.info.Events[next:])
		ended, wait := r.info.State != api.RunRunning, r.changed
		r.mu.Unlock()
		next += len(batch)
		for _, ev := range batch {
			if err := emit(ev); err != nil {
				return err
			}
		}
		if ended {
			return nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// stopRun ends a run and what its agent was running. One that has ended stays
// as it is.
func (s *Server) stopRun(ctx context.Context, box, id string) (api.Run, error) {
	if _, err := s.keptRun(box, id); err != nil {
		return api.Run{}, err
	}
	if r := s.runs.get(id); r != nil {
		r.mu.Lock()
		r.stopped = r.stopped || r.info.State == api.RunRunning
		r.mu.Unlock()
		r.cancel()
		select {
		case <-r.done:
		case <-time.After(opCancelWait):
		case <-ctx.Done():
		}
	}
	return s.keptRun(box, id)
}

func (s *Server) httpListRuns(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	box := r.PathValue("id")
	if _, err := s.store.box(box); err != nil {
		writeErr(w, err)
		return
	}
	runs, err := s.store.boxRuns(box)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) httpGetRun(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	got, err := s.keptRun(r.PathValue("id"), r.PathValue("run"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !wantsSSE(r) {
		writeJSON(w, http.StatusOK, got)
		return
	}
	_ = s.followRun(r.Context(), got.Box, got.ID, headlessSSE(w))
}

func (s *Server) httpStopRun(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	got, err := s.stopRun(r.Context(), r.PathValue("id"), r.PathValue("run"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// headlessSSE starts an event stream and returns what writes an event to it.
func headlessSSE(w http.ResponseWriter) func(headless.Event) error {
	flush := startSSE(w)
	return func(ev headless.Event) error {
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b); err != nil {
			return err
		}
		flush()
		return nil
	}
}

// addRun records a run that starts, and forgets the box's oldest over runsKept.
func (s *store) addRun(r api.Run) error {
	attached, err := json.Marshal(r.Attachments)
	if err != nil {
		return err
	}
	if _, err := s.writeDB.Exec(`INSERT INTO runs (id, box_id, conversation, agent, session_id, state, started, prompt, attachments) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Box, r.Conversation, r.Agent, r.SessionID, r.State, r.Started, s.userKey.Seal("run-prompt/"+r.ID, []byte(r.Prompt)),
		s.userKey.Seal("run-attachments/"+r.ID, attached)); err != nil {
		return err
	}
	_, err = s.writeDB.Exec(`DELETE FROM runs WHERE box_id = ? AND state <> ? AND id NOT IN (SELECT id FROM runs WHERE box_id = ? ORDER BY started DESC LIMIT ?)`,
		r.Box, api.RunRunning, r.Box, runsKept)
	return err
}

// updateRun writes a run as it is now: nothing if its box has been removed.
func (s *store) updateRun(r api.Run) error {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if err := errors.Join(json.NewEncoder(z).Encode(r.Events), z.Close()); err != nil {
		return err
	}
	_, err := s.writeDB.Exec(`UPDATE runs SET session_id = ?, state = ?, exit_code = ?, error = ?, truncated = ?, ended = ?, events = ? WHERE id = ?`,
		r.SessionID, r.State, r.ExitCode, r.Error, r.Truncated, r.Ended, s.userKey.Seal("run-events/"+r.ID, buf.Bytes()), r.ID)
	return err
}

const runColumns = `id, box_id, conversation, agent, session_id, state, exit_code, error, truncated, started, ended, prompt, attachments`

func (s *store) scanRun(row interface{ Scan(...any) error }, more ...any) (api.Run, error) {
	var r api.Run
	var prompt, attached []byte
	if err := row.Scan(append([]any{&r.ID, &r.Box, &r.Conversation, &r.Agent, &r.SessionID, &r.State, &r.ExitCode, &r.Error, &r.Truncated, &r.Started, &r.Ended, &prompt, &attached}, more...)...); err != nil {
		return r, err
	}
	b, err := s.userKey.Open("run-prompt/"+r.ID, prompt)
	if err != nil {
		return r, err
	}
	r.Prompt = string(b)
	if b, err = s.userKey.Open("run-attachments/"+r.ID, attached); err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r.Attachments)
}

// boxRuns is a box's runs, newest first, without their events.
func (s *store) boxRuns(box string) ([]api.Run, error) {
	runs, err := queryAll(s.readDB, `SELECT `+runColumns+` FROM runs WHERE box_id = ? ORDER BY started DESC, id`,
		func(rows *sql.Rows) (api.Run, error) { return s.scanRun(rows) }, box)
	if runs == nil {
		runs = []api.Run{}
	}
	return runs, err
}

func (s *store) run(id string) (api.Run, error) {
	var sealed []byte
	r, err := s.scanRun(s.readDB.QueryRow(`SELECT `+runColumns+`, events FROM runs WHERE id = ?`, id), &sealed)
	r.Events = []headless.Event{}
	if err != nil || len(sealed) == 0 {
		return r, err
	}
	data, err := s.userKey.Open("run-events/"+id, sealed)
	if err != nil {
		return r, err
	}
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return r, err
	}
	if data, err = io.ReadAll(z); err != nil {
		return r, err
	}
	return r, json.Unmarshal(data, &r.Events)
}

// conversationOf is the conversation in box that has an agent's session, or "".
func (s *store) conversationOf(box, session string) (id string, err error) {
	if session == "" {
		return "", nil
	}
	err = s.writeDB.QueryRow(`SELECT conversation FROM runs WHERE box_id = ? AND session_id = ? ORDER BY started DESC LIMIT 1`, box, session).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// interruptRuns ends the runs of a hutchd that stopped: their agents ended with it.
func (s *store) interruptRuns(now time.Time) error {
	_, err := s.writeDB.Exec(`UPDATE runs SET state = ?, ended = ?, error = ? WHERE state = ?`,
		api.RunFailed, now, "hutchd restarted while it ran", api.RunRunning)
	return err
}
