package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Long box operations (a move, a resize, a template build) run on hutchd's own
// lifetime, never their caller's: a caller that goes away stops following one,
// and it carries on. Each is recorded, so any client can find out what became
// of it, and hutchd's stop waits for them (Drain).

const (
	// opOutputMax is how much of an operation's output is kept, the tail of it,
	// for a client that follows it from the start.
	opOutputMax = 256 << 10
	// opKeep is how long a finished operation is kept, and opKeepEnvironment how
	// many of an environment's are, with their output, however old.
	opKeep            = 24 * time.Hour
	opKeepEnvironment = 20
	// opUnwind is how long Drain gives the operations it cancels to stop.
	opUnwind = 30 * time.Second
	// opCancelWait is how long a cancel waits for the operation to stop before answering.
	opCancelWait = 5 * time.Second

	opInterrupted = "hutchd stopped before it finished"
)

// opFunc is the work of an operation: ctx is the operation's own, canceled by
// a cancel or a stop that gives up waiting, and out takes its output.
type opFunc func(ctx context.Context, out *rpc.Out) (any, error)

type opChunk struct {
	Stderr bool
	Data   []byte
	At     time.Time
}

// setProgress records how far the operation ctx is of has got, in memory.
func (s *Server) setProgress(ctx context.Context, progress string) {
	o, _ := ctx.Value(opKey{}).(*operation)
	if o == nil {
		return
	}
	o.mu.Lock()
	o.info.Progress = progress
	info := o.info
	o.mu.Unlock()
	s.publishOp(info)
}

// An operation is running or finished work. Its metadata is in the database;
// its output and typed result are kept here, until it is pruned or hutchd stops.
// The output of an environment's is saved as it ends.
type operation struct {
	cancel context.CancelFunc
	done   chan struct{} // closed once it has ended

	// waitingForRoom allows give-up only before initial placement. Guarded by mu.
	waitingForRoom bool

	mu      sync.Mutex
	info    api.Operation
	err     error // what ended it, as fn returned it: its rpc.Kind survives
	result  any
	chunks  []opChunk // the newest output, at most opOutputMax bytes
	base    int       // how many chunks were dropped before chunks[0]
	size    int
	changed chan struct{} // closed and replaced when output arrives or the operation ends
}

type opKey struct{}

// setWaiting records what the operation ctx is of waits for, "" once it goes
// on. It's kept in memory: a restart ends the wait with the operation.
func (s *Server) setWaiting(ctx context.Context, what string) {
	o, _ := ctx.Value(opKey{}).(*operation)
	s.setOpWaiting(o, what, false)
}

// setOpBox records the name a create chose on the operation it runs in.
func (s *Server) setOpBox(ctx context.Context, box string) {
	o, _ := ctx.Value(opKey{}).(*operation)
	if o == nil {
		return
	}
	o.mu.Lock()
	o.info.Box = box
	info := o.info
	o.mu.Unlock()
	if err := s.store.putOp(info); err != nil {
		log.Printf("operations: record %s of %s: %v", info.ID, box, err)
	}
	s.publishOp(info)
}

func (s *Server) setOpWaiting(o *operation, what string, waitingForRoom bool) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.info.Waiting = what
	o.waitingForRoom = waitingForRoom
	info := o.info
	o.mu.Unlock()
	s.publishOp(info)
}

type opRegistry struct {
	mu       sync.Mutex
	ctx      context.Context // the operations' parent, canceled only when a stop gives up waiting
	cancel   context.CancelFunc
	draining bool
	ops      map[string]*operation
	running  sync.WaitGroup
}

func newOpRegistry() *opRegistry {
	ctx, cancel := context.WithCancel(context.Background())
	return &opRegistry{ctx: ctx, cancel: cancel, ops: map[string]*operation{}}
}

func newOpID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "op-" + hex.EncodeToString(b)
}

// startOp runs fn as an operation of kind (on box, if it has one) and returns
// at once. It is refused while hutchd is stopping.
func (s *Server) startOp(kind, box string, fn opFunc) (*operation, error) {
	r := s.ops
	// A stop doesn't wait for what is started again later by itself.
	waitedFor := kind != api.OpDefaultTemplate && kind != api.OpGC
	r.mu.Lock()
	if r.draining && waitedFor {
		r.mu.Unlock()
		return nil, rpc.Errorf(rpc.Unavailable, "hutchd is restarting; try again in a moment")
	}
	if err := s.templateBusy(kind, box); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	// A handover waits for the operations under way, as for any changing call.
	if !s.gate.enter() {
		r.mu.Unlock()
		return nil, errors.New("this machine is handing the lead to another: try again in a minute")
	}
	ctx, cancel := context.WithCancel(r.ctx)
	o := &operation{cancel: cancel, done: make(chan struct{}), changed: make(chan struct{}),
		info: api.Operation{ID: newOpID(), Kind: kind, Box: box, Environment: s.templateWorkOf(kind, box), State: api.OperationRunning, Started: time.Now().UTC()}}
	ctx, err := s.live.begin(ctx, o.info.ID, fmt.Sprintf("operation %s (%s)", o.info.ID, kind), o.info.Environment)
	if err == nil {
		err = s.store.putOp(o.info)
	}
	if err != nil {
		s.live.end(o.info.ID)
		cancel()
		s.gate.leave()
		r.mu.Unlock()
		return nil, err
	}
	r.ops[o.info.ID] = o
	if waitedFor {
		r.running.Add(1)
	}
	r.mu.Unlock()
	s.publishOp(o.info)
	s.pruneOps()

	out := rpc.NewOutWriters(opWriter{o, false}, opWriter{o, true})
	go func() {
		if waitedFor {
			defer r.running.Done()
		}
		defer s.gate.leave()
		defer cancel()
		defer s.live.end(o.info.ID)
		res, err := fn(context.WithValue(ctx, opKey{}, o), out)
		s.finishOp(o, ctx, res, stopped(ctx, err))
	}()
	return o, nil
}

// templateWork is the operations that set up a template box, which only one at a
// time can.
var templateWork = map[string]string{
	api.OpEnvironmentCreate: "setup",
	api.OpTemplateBox:       "boot",
	api.OpTemplateBuild:     "build",
	api.OpTemplatePublish:   "publish",
}

// templateWorkOf is the environment whose template an operation works on, "" for other work.
func (s *Server) templateWorkOf(kind, box string) string {
	if templateWork[kind] == "" && kind != api.OpTemplateDoctor {
		return ""
	}
	e, err := s.lookupEnvironment(strings.TrimSuffix(box, "-template"))
	if err != nil {
		return ""
	}
	return e.ID
}

// templateBusy refuses template work on a box that has some running. Opening a
// box that's up is fine: it's how to look into a build. s.ops.mu is held.
func (s *Server) templateBusy(kind, box string) error {
	if templateWork[kind] == "" {
		return nil
	}
	if b, err := s.store.box(box); kind == api.OpTemplateBox && err == nil && b.State == api.BoxRunning {
		return nil
	}
	for _, o := range s.ops.ops {
		if was := o.snapshot(); was.Box == box && was.State == api.OperationRunning && templateWork[was.Kind] != "" {
			return rpc.Errorf(rpc.Conflict, "a %s of %s is already running: wait for it, or cancel operation %s",
				templateWork[was.Kind], strings.TrimSuffix(box, "-template"), was.ID)
		}
	}
	return nil
}

type opWriter struct {
	o      *operation
	stderr bool
}

func (w opWriter) Write(b []byte) (int, error) {
	w.o.append(w.stderr, b)
	return len(b), nil
}

// append keeps b as output, dropping the oldest output beyond opOutputMax.
func (o *operation) append(stderr bool, b []byte) {
	if len(b) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(b) > opOutputMax {
		b = b[len(b)-opOutputMax:]
	}
	o.chunks = append(o.chunks, opChunk{stderr, slices.Clone(b), time.Now().UTC()})
	o.size += len(b)
	for o.size > opOutputMax && len(o.chunks) > 1 {
		o.size -= len(o.chunks[0].Data)
		o.chunks = o.chunks[1:]
		o.base++
	}
	o.wakeLocked()
}

func (o *operation) wakeLocked() {
	close(o.changed)
	o.changed = make(chan struct{})
}

// finishOp records how an operation ended: canceled if its context ended, else
// done or failed.
func (s *Server) finishOp(o *operation, ctx context.Context, res any, err error) {
	now := time.Now().UTC()
	o.mu.Lock()
	o.info.Ended, o.info.Waiting, o.info.Progress = &now, "", ""
	o.err, o.result = err, res
	// A batch that was canceled says what it had made.
	if _, batch := res.(api.BoxBatch); batch || err == nil && res != nil {
		if b, merr := json.Marshal(res); merr != nil {
			log.Printf("operation %s: result: %v", o.info.ID, merr)
		} else {
			o.info.Result = b
		}
	}
	switch {
	case err == nil:
		o.info.State = api.OperationDone
	case ctx.Err() != nil:
		o.info.State = api.OperationCanceled
		o.info.Error = rpc.Plain(err)
	default:
		o.info.State = api.OperationFailed
		o.info.Error = rpc.Plain(err)
		log.Printf("operation %s (%s %s): failed (kind=%q): %v", o.info.ID, o.info.Kind, o.info.Box, rpc.KindOf(err), err)
	}
	info := o.info
	if perr := s.store.putOp(info); perr != nil {
		log.Printf("operation %s: record its end: %v", info.ID, perr)
	}
	if info.Environment != "" {
		if perr := s.store.putOpOutput(info.ID, o.chunks); perr != nil {
			log.Printf("operation %s: save its output: %v", info.ID, perr)
		}
	}
	close(o.done)
	o.wakeLocked()
	o.mu.Unlock()
	s.publishOp(info)
}

func (s *Server) publishOp(info api.Operation) {
	s.events.send(api.Event{Type: api.EventOperation, Operation: &info})
}

// snapshot is the operation as clients see it.
func (o *operation) snapshot() api.Operation {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.info
}

// follow passes emit the operation's output, from the oldest kept, until it has
// ended. If ctx ends first, follow stops and the operation goes on.
func (o *operation) follow(ctx context.Context, emit func(opChunk) error) error {
	next := 0
	for {
		o.mu.Lock()
		next = max(next, o.base)
		batch := slices.Clone(o.chunks[next-o.base:])
		next += len(batch)
		ended := o.info.State != api.OperationRunning
		wait := o.changed
		o.mu.Unlock()
		for _, c := range batch {
			if err := emit(c); err != nil {
				return err
			}
		}
		if len(batch) > 0 {
			continue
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

// outcome is what an ended operation returned: its result, or its error with
// the kind it had.
func (o *operation) outcome() (any, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.result, o.err
}

// await follows op for an RPC call: its ID, then its output, then its result.
// A caller that goes away leaves the operation running.
func (o *operation) await(ctx context.Context, out *rpc.Out) (any, error) {
	if err := out.Operation(o.info.ID); err != nil {
		return nil, err
	}
	stdout, stderr := out.Writers()
	err := o.follow(ctx, func(c opChunk) error {
		w := stdout
		if c.Stderr {
			w = stderr
		}
		_, err := w.Write(c.Data)
		return err
	})
	if err != nil {
		return nil, err
	}
	return o.outcome()
}

// asOp runs a handler as an operation of kind, on the box boxOf names in its
// params, and follows it for the RPC caller.
func (s *Server) asOp(kind string, boxOf func(json.RawMessage) string, h rpc.Handler) rpc.Handler {
	return func(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
		box := ""
		if boxOf != nil {
			box = boxOf(params)
		}
		op, err := s.startOp(kind, box, func(ctx context.Context, out *rpc.Out) (any, error) { return h(ctx, params, out) })
		if err != nil {
			return nil, err
		}
		return op.await(ctx, out)
	}
}

// idempotentOp runs an idempotent create as an operation of kind on box, for
// callers that answer with a result rather than a stream (POST /v1/boxes, MCP).
// A caller that goes away gets ctx's error and leaves the operation running; its
// result is still recorded under the idempotency key.
func idempotentOp[T any](ctx context.Context, s *Server, kind, box string, do func(context.Context) (T, int, bool, error)) (T, int, bool, error) {
	type outcome struct {
		res      T
		status   int
		replayed bool
	}
	var zero T
	op, err := s.startOp(kind, box, func(opCtx context.Context, _ *rpc.Out) (any, error) {
		res, status, replayed, err := do(keepLoginLimit(opCtx, ctx))
		if err != nil {
			return nil, statusError{status, err}
		}
		return outcome{res, status, replayed}, nil
	})
	if err != nil {
		return zero, 0, false, err
	}
	select {
	case <-op.done:
	case <-ctx.Done():
		return zero, 0, false, ctx.Err()
	}
	v, err := op.outcome()
	if err != nil {
		var se statusError
		if errors.As(err, &se) {
			return zero, se.status, false, se.err
		}
		return zero, 0, false, err
	}
	o := v.(outcome)
	return o.res, o.status, o.replayed, nil
}

// statusError carries an error's HTTP status, when it isn't its kind's, out of
// an operation.
type statusError struct {
	status int
	err    error
}

func (e statusError) Error() string { return e.err.Error() }
func (e statusError) Unwrap() error { return e.err }

// boxIDParam is the "id" in a call's params.
func boxIDParam(params json.RawMessage) string {
	var p api.IDParams
	_ = json.Unmarshal(params, &p)
	return p.ID
}

// templateBoxParam is the template box of the "environment" in a call's params.
func (s *Server) templateBoxParam(params json.RawMessage) string {
	var p api.TemplateParams
	_ = json.Unmarshal(params, &p)
	if environment, err := s.lookupEnvironment(p.Environment); err == nil {
		return templateBoxID(environment)
	}
	return ""
}

// findOp is the operation id, from memory with its output, or else as recorded.
func (s *Server) findOp(id string) (*operation, api.Operation, error) {
	s.ops.mu.Lock()
	o := s.ops.ops[id]
	s.ops.mu.Unlock()
	if o != nil {
		return o, o.snapshot(), nil
	}
	info, err := s.store.op(id)
	return nil, info, err
}

// listOps is the running operations, or with all, the ended ones still kept too.
// An environment, by ID, slug or root repository, limits it to that one's.
func (s *Server) listOps(all bool, environment string) ([]api.Operation, error) {
	if environment != "" {
		id, err := s.resolveEnvironmentRef(environment)
		if err != nil {
			return nil, err
		}
		environment = id
	}
	ops, err := s.store.ops(all, environment)
	if err != nil {
		return nil, err
	}
	if ops == nil {
		ops = []api.Operation{}
	}
	s.ops.mu.Lock()
	defer s.ops.mu.Unlock()
	for i := range ops {
		if o := s.ops.ops[ops[i].ID]; o != nil {
			ops[i] = o.snapshot()
		}
	}
	return ops, nil
}

// cancelOp stops a running operation through its context, as its own cancel
// path does, and waits briefly for it to end.
func (s *Server) cancelOp(ctx context.Context, id string, waitingOnly bool) (api.Operation, error) {
	o, info, err := s.findOp(id)
	if err != nil {
		return info, err
	}
	if o == nil {
		return info, rpc.Errorf(rpc.Conflict, "operation %s is %s", id, info.State)
	}
	o.mu.Lock()
	info = o.info
	switch {
	case info.State != api.OperationRunning:
		err = rpc.Errorf(rpc.Conflict, "operation %s is %s", id, info.State)
	case waitingOnly && !o.waitingForRoom:
		err = rpc.Errorf(rpc.Conflict, "operation %s is no longer waiting for room to create a box", id)
	default:
		o.cancel()
	}
	o.mu.Unlock()
	if err != nil {
		return info, err
	}
	select {
	case <-o.done:
	case <-time.After(opCancelWait):
	case <-ctx.Done():
	}
	return o.snapshot(), nil
}

// pruneOps forgets operations that ended more than a day ago, but for each
// environment's newest.
func (s *Server) pruneOps() {
	cutoff := time.Now().Add(-opKeep)
	s.ops.mu.Lock()
	for id, o := range s.ops.ops {
		if i := o.snapshot(); i.Ended != nil && i.Ended.Before(cutoff) {
			delete(s.ops.ops, id)
		}
	}
	s.ops.mu.Unlock()
	if err := s.store.pruneOps(cutoff); err != nil {
		log.Printf("operations: prune: %v", err)
	}
}

// Drain is hutchd's stop: new operations are refused, those running get grace
// to finish, and the rest are canceled and get opUnwind to stop. It returns when
// none is running; the caller stops hutchd's other work after.
func (s *Server) Drain(grace time.Duration) {
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), opUnwind)
		defer cancel()
		if err := errors.Join(s.keyProxy.Drain(ctx), s.saveMCPRefreshes(ctx)); err != nil {
			log.Printf("stopping: refreshed logins may be lost: %v", err)
		}
	}()
	r := s.ops
	r.mu.Lock()
	r.draining = true
	r.mu.Unlock()
	idle := make(chan struct{})
	go func() {
		r.running.Wait()
		close(idle)
	}()
	select {
	case <-idle:
		return
	default:
	}
	if running, err := s.store.ops(false, ""); err == nil {
		log.Printf("stopping: waiting up to %s for %d running operations", grace, len(running))
	}
	select {
	case <-idle:
		return
	case <-time.After(grace):
	}
	log.Printf("stopping: canceling the operations still running")
	r.cancel()
	select {
	case <-idle:
	case <-time.After(opUnwind):
		log.Printf("stopping: operations still running after %s; stopping anyway", opUnwind)
	}
}

// --- store

func (s *store) putOp(o api.Operation) error {
	var ended any
	if o.Ended != nil {
		ended = o.Ended.UTC()
	}
	_, err := s.writeDB.Exec(`INSERT INTO operations (id, kind, box, environment_id, state, started, ended, error, result) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET state = excluded.state, ended = excluded.ended, error = excluded.error, result = excluded.result`,
		o.ID, o.Kind, o.Box, o.Environment, o.State, o.Started.UTC(), ended, o.Error, string(o.Result))
	return err
}

const opColumns = `id, kind, box, environment_id, state, started, ended, error, result`

func scanOp(r interface{ Scan(...any) error }) (api.Operation, error) {
	var o api.Operation
	var ended sql.NullTime
	var result string
	if err := r.Scan(&o.ID, &o.Kind, &o.Box, &o.Environment, &o.State, &o.Started, &ended, &o.Error, &result); err != nil {
		return o, err
	}
	if ended.Valid {
		o.Ended = &ended.Time
	}
	if result != "" {
		o.Result = json.RawMessage(result)
	}
	return o, nil
}

func (s *store) op(id string) (api.Operation, error) {
	o, err := scanOp(s.readDB.QueryRow(`SELECT `+opColumns+` FROM operations WHERE id = ?
		AND id NOT IN (SELECT id FROM operations WHERE `+forgottenOps+`)`, id, time.Now().Add(-opKeep).UTC(), opKeepEnvironment))
	if errors.Is(err, sql.ErrNoRows) {
		return o, rpc.Errorf(rpc.NotFound, "no operation %q", id)
	}
	return o, err
}

// ops lists operations, newest first: the running ones, or with all, every one
// kept; of one environment, or "" for any.
func (s *store) ops(all bool, environment string) ([]api.Operation, error) {
	return queryAll(s.readDB, `SELECT `+opColumns+` FROM operations WHERE (? OR state = ?) AND (? = '' OR environment_id = ?)
		AND id NOT IN (SELECT id FROM operations WHERE `+forgottenOps+`) ORDER BY started DESC, id`,
		func(r *sql.Rows) (api.Operation, error) { return scanOp(r) }, all, api.OperationRunning, environment, environment,
		time.Now().Add(-opKeep).UTC(), opKeepEnvironment)
}

const forgottenOps = `ended IS NOT NULL AND (environment_id = '' AND ended < ? OR id IN
	(SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY environment_id ORDER BY started DESC) AS n FROM operations WHERE environment_id <> '') WHERE n > ?))`

// putOpOutput saves an ended operation's output, sealed: a build may print secrets.
func (s *store) putOpOutput(id string, chunks []opChunk) error {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if err := errors.Join(gob.NewEncoder(z).Encode(chunks), z.Close()); err != nil {
		return err
	}
	_, err := s.writeDB.Exec(`UPDATE operations SET output = ? WHERE id = ?`, s.userKey.Seal("operation/"+id, buf.Bytes()), id)
	return err
}

// opOutput is the output saved of an operation, nil for none.
func (s *store) opOutput(id string) (chunks []opChunk, err error) {
	var sealed []byte
	if err := s.readDB.QueryRow(`SELECT output FROM operations WHERE id = ?`, id).Scan(&sealed); err != nil || len(sealed) == 0 {
		return nil, err
	}
	data, err := s.userKey.Open("operation/"+id, sealed)
	if err != nil {
		return nil, err
	}
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return chunks, gob.NewDecoder(z).Decode(&chunks)
}

func (s *store) pruneOps(before time.Time) error {
	_, err := s.writeDB.Exec(`DELETE FROM operations WHERE `+forgottenOps, before.UTC(), opKeepEnvironment)
	return err
}

// interruptOps marks every operation still running, which no hutchd is running,
// interrupted.
func (s *store) interruptOps(now time.Time) error {
	_, err := s.writeDB.Exec(`UPDATE operations SET state = ?, ended = ?, error = ? WHERE state = ?`,
		api.OperationInterrupted, now, opInterrupted, api.OperationRunning)
	return err
}

// --- RPC

func (s *Server) operationList(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.OperationListParams
	if len(params) > 0 {
		if err := rpc.Decode(params, &p); err != nil {
			return nil, err
		}
	}
	return s.listOps(p.All, p.Environment)
}

func (s *Server) operationGet(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	_, info, err := s.findOp(p.ID)
	return info, err
}

func (s *Server) operationCancel(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.cancelOp(ctx, p.ID, false)
}

func (s *Server) operationGiveUp(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.cancelOp(ctx, p.ID, true)
}
