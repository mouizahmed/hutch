package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const (
	batchInterrupted = "not made: hutchd stopped first"
	batchCanceled    = "not made: the batch was canceled"
)

type batchRecord struct {
	Started time.Time `json:"started"`
	api.BoxBatch
}

type batchCreate struct {
	tok    *api.APIToken // nil over the CLI's socket, which may do anything
	key    string
	req    any // what the key stands for
	count  int
	prefix string
	// source is the box each is a copy of, for the names of unnamed ones.
	source string
	create func(ctx context.Context, name string, out *rpc.Out) (api.BatchedBox, error)
}

// createBatch runs b as an operation and returns what became of each box. An
// error, with its HTTP status when it isn't its kind's, means none was made.
// With follow, the CLI is sent the operation's output.
func (s *Server) createBatch(ctx context.Context, b batchCreate, follow *rpc.Out) (none api.BoxBatch, status int, replayed bool, _ error) {
	if b.count < 1 || b.count > api.MaxBoxBatch {
		return none, http.StatusBadRequest, false, rpc.Errorf(rpc.Invalid, "count is 1 to %d", api.MaxBoxBatch)
	}
	var again bool
	op, joined, err := s.startKeyed(ctx, api.OpCreateBoxes, "", idemRequest{b.tok, idemCreateBoxes, b.key, b.req}, func(opCtx context.Context, out *rpc.Out) (any, error) {
		opCtx = keepLoginLimit(opCtx, ctx)
		rec, status, replayed, err := idempotentKept(s, b.tok, idemCreateBoxes, b.key, b.req, func(keep func(batchRecord)) (batchRecord, int, error) {
			return s.makeBatch(opCtx, b, out, keep)
		})
		if err != nil {
			return nil, statusError{status, err}
		}
		if again = replayed; again {
			s.findBatched(opCtx, &rec)
		}
		// Canceled, it still says what it made.
		return rec.BoxBatch, opCtx.Err()
	})
	var se statusError
	if errors.As(err, &se) {
		return none, se.status, false, se.err
	}
	if err != nil {
		return none, 0, false, err
	}
	var v any
	if detached(ctx) {
		err = op.started(ctx, joined)
		var started *opStarted
		if errors.As(err, &started) {
			select {
			case <-op.done:
				started.replayed = joined || again
			default:
			}
		}
	} else if follow != nil {
		v, err = op.await(ctx, follow)
	} else {
		select {
		case <-op.done:
			v, err = op.outcome()
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if made, ok := v.(api.BoxBatch); ok {
		return made, 0, again, nil
	}
	if errors.As(err, &se) {
		return none, se.status, false, se.err
	}
	return none, 0, false, err
}

func (s *Server) makeBatch(ctx context.Context, b batchCreate, out *rpc.Out, keep func(batchRecord)) (batchRecord, int, error) {
	rec := batchRecord{Started: time.Now().UTC()}
	// Every name, before the first box is made. One it chooses is held until it
	// has them all, so that no two are the same.
	var held []string
	release := func() {
		for _, name := range held {
			s.creatingNames.Delete(name)
		}
		held = nil
	}
	defer release()
	for i := range b.count {
		name := fmt.Sprintf("%s-%d", b.prefix, i+1)
		if b.prefix == "" {
			var err error
			if name, err = s.reserveName(b.source); err != nil {
				return rec, 0, err
			}
			held = append(held, name)
		}
		if b.tok != nil && !b.tok.AllowsBox(name) {
			return rec, http.StatusForbidden, errors.New("forbidden")
		}
		if b.prefix != "" {
			if _, creating := s.creatingNames.Load(name); creating {
				return rec, 0, rpc.Errorf(rpc.Conflict, "box %q is already being created", name)
			}
			if err := s.checkNewName(name); err != nil {
				return rec, 0, err
			}
		}
		rec.Boxes = append(rec.Boxes, api.BatchedBox{Name: name, Error: batchInterrupted})
	}
	// Each create holds its own.
	release()
	stdout, _ := out.Writers()
	made, failed := 0, 0
	for i := range rec.Boxes {
		keep(rec)
		name := rec.Boxes[i].Name
		if ctx.Err() != nil {
			rec.Boxes[i].Error = batchCanceled
			continue
		}
		step(stdout, "%s (%d of %d)", name, i+1, b.count)
		one, err := b.create(ctx, name, out)
		switch {
		case err == nil:
			made++
		case ctx.Err() != nil:
			one = api.BatchedBox{Error: batchCanceled}
		default:
			failed++
			one = api.BatchedBox{Error: rpc.Plain(err)}
		}
		one.Name = name
		rec.Boxes[i] = one
		progress := fmt.Sprintf("%d of %d boxes made", made, b.count)
		if failed > 0 {
			progress += fmt.Sprintf(", %d failed", failed)
		}
		s.setProgress(ctx, progress)
	}
	keep(rec)
	return rec, 0, nil
}

// findBatched fills in a box that was made just as hutchd stopped, before the
// batch could record it.
func (s *Server) findBatched(ctx context.Context, rec *batchRecord) {
	for i, one := range rec.Boxes {
		if one.Error != batchInterrupted {
			continue
		}
		if b, err := s.store.box(one.Name); err != nil || b.Creating != "" || b.Created.Before(rec.Started) {
			continue
		}
		if b, err := s.getBoxByID(ctx, one.Name); err == nil {
			rec.Boxes[i] = api.BatchedBox{Name: one.Name, Box: &b}
		}
	}
}

type createBoxesHTTPRequest struct {
	createBoxHTTPRequest
	Count int `json:"count" doc:"How many boxes to make, at most 20. With id they are named id-1, id-2 and so on"`
}

// createBoxes is POST /v1/boxes/batch: createBoxWithThread
// once per box, so each is held to what a single create is.
func (s *Server) createBoxes(ctx context.Context, tok *api.APIToken, key string, req createBoxesHTTPRequest) (api.BoxBatch, int, bool, error) {
	// What would fail every box alike refuses the batch.
	err := req.checkFields()
	if err == nil {
		_, err = parseTokenTTL(req.TTL)
	}
	if err == nil && req.DryRun {
		err = errors.New("dry_run plans one box: use POST /v1/boxes")
	}
	if err != nil {
		return api.BoxBatch{}, http.StatusBadRequest, false, err
	}
	return s.createBatch(ctx, batchCreate{
		tok: tok, key: key, req: req, count: req.Count, prefix: strings.TrimSpace(req.ID),
		source: strings.TrimSpace(req.From),
		create: func(ctx context.Context, name string, _ *rpc.Out) (api.BatchedBox, error) {
			one := req.createBoxHTTPRequest
			one.ID = name
			resp, _, err := s.createBoxWithThread(ctx, tok, one)
			return api.BatchedBox{Box: &resp.Box, Thread: resp.Thread, ThreadError: resp.ThreadError}, err
		},
	}, nil)
}

func (s *Server) httpCreateBoxes(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[createBoxesHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, status, replayed, err := s.createBoxes(detachable(r), tok, idempotencyKeyFromHeader(r), req)
	switch {
	case writeStarted(w, err):
	case errors.Is(err, errIdempotencyMismatch):
		writeJSONErrorCode(w, status, "idempotency_mismatch", err.Error())
	case err != nil && status != 0:
		writeJSONError(w, status, err.Error())
	case err != nil:
		writeErr(w, err)
	default:
		if replayed {
			w.Header().Set(idempotentReplayHeader, "true")
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func (s *Server) boxBatch(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.BoxBatchParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if (p.Boot == nil) == (p.Fork == nil) {
		return nil, rpc.Errorf(rpc.Invalid, "give one of boot and fork")
	}
	source := ""
	if p.Fork != nil {
		source = p.Fork.Source
	}
	b := batchCreate{
		count: p.Count, prefix: p.Name,
		source: source,
		create: func(ctx context.Context, name string, out *rpc.Out) (api.BatchedBox, error) {
			var create rpc.Handler
			var one any
			if p.Boot != nil {
				boot := *p.Boot
				boot.ID = name
				create, one = s.boxBoot, boot
			} else {
				fork := *p.Fork
				fork.ID = name
				create, one = s.boxFork, fork
				// A copy's own setup isn't shown, as for a single one.
				if fork.Source != "" {
					out = rpc.NewOutWriters(io.Discard, io.Discard)
				}
			}
			raw, err := json.Marshal(one)
			if err != nil {
				return api.BatchedBox{}, err
			}
			made, err := create(ctx, raw, out)
			if err != nil {
				return api.BatchedBox{}, err
			}
			box := made.(api.Box)
			res := api.BatchedBox{Box: &box}
			if p.Thread == nil {
				return res, nil
			}
			thread := *p.Thread
			thread.Box = box.ID
			if t, err := s.startThread(ctx, thread, false); err != nil {
				res.ThreadError = rpc.Plain(err)
			} else {
				res.Thread = &t
			}
			return res, nil
		},
	}
	if !p.Detach {
		res, _, _, err := s.createBatch(ctx, b, out)
		return res, err
	}
	var err error
	if ctx = detach(ctx); p.Count == 1 {
		// One box, named exactly, as POST /v1/boxes makes it.
		kind := api.OpBoot
		if p.Fork != nil {
			kind = api.OpFork
		}
		_, _, _, err = idempotentOp(ctx, s, kind, p.Name, idemRequest{}, func(ctx context.Context) (createBoxHTTPResponse, int, error) {
			one, err := b.create(ctx, p.Name, rpc.NewOutWriters(io.Discard, io.Discard))
			if err != nil {
				return createBoxHTTPResponse{}, 0, err
			}
			resp := createBoxHTTPResponse{Box: s.enrichBox(*one.Box), Thread: one.Thread, ThreadError: one.ThreadError}
			if one.Thread != nil {
				resp.Threads = append(resp.Threads, *one.Thread)
			}
			return resp, 0, nil
		})
	} else {
		_, _, _, err = s.createBatch(ctx, b, nil)
	}
	var started *opStarted
	if errors.As(err, &started) {
		return api.OperationStarted{Operation: started.id}, nil
	}
	return nil, err
}
