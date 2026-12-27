//go:build linux

package worker

import (
	"context"
	"errors"
	"time"

	"github.com/mouizahmed/hutch/internal/rpc"
)

// What talks to a box's VM while holding its lock registers here (lockVM), so
// that ending the box (Remove, ForceStop) never waits for a VM that doesn't
// answer.

type operation struct{ cancel context.CancelCauseFunc }

var errEnding = errors.New("it is being removed or force-stopped")

// lockVM is lock for an operation that talks to the box's VM: the context
// returned ends when the box is ended.
func (w *Worker) lockVM(ctx context.Context, id string) (context.Context, func(), error) {
	unlock, err := w.lock(id)
	if err != nil {
		return nil, nil, err
	}
	ctx, done, err := w.begin(ctx, id)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return ctx, func() { done(); unlock() }, nil
}

// begin registers an operation on box id, whose lock the caller holds.
func (w *Worker) begin(ctx context.Context, id string) (context.Context, func(), error) {
	// Its caller may have given up as it waited for the lock.
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}
	w.opsMu.Lock()
	defer w.opsMu.Unlock()
	if w.ending[id] > 0 {
		return nil, nil, rpc.Errorf(rpc.Conflict, "box %q: %w", id, errEnding)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	if w.ops == nil {
		w.ops = map[string]map[*operation]bool{}
	}
	if w.ops[id] == nil {
		w.ops[id] = map[*operation]bool{}
	}
	op := &operation{cancel}
	w.ops[id][op] = true
	return ctx, func() {
		cancel(nil)
		w.opsMu.Lock()
		defer w.opsMu.Unlock()
		if delete(w.ops[id], op); len(w.ops[id]) == 0 {
			delete(w.ops, id)
		}
	}, nil
}

// end calls off the operations on box id, killing its VM until they have
// returned, and then takes its lock. No new one starts until release.
func (w *Worker) end(id string) (release func(), err error) {
	w.opsMu.Lock()
	if w.ending == nil {
		w.ending = map[string]int{}
	}
	w.ending[id]++
	for op := range w.ops[id] {
		op.cancel(errEnding)
	}
	w.opsMu.Unlock()
	allow := func() {
		w.opsMu.Lock()
		defer w.opsMu.Unlock()
		if w.ending[id]--; w.ending[id] == 0 {
			delete(w.ending, id)
		}
	}
	// Again and again: an operation may start a process after the last kill.
	for w.busy(id) {
		w.kill(id)
		time.Sleep(10 * time.Millisecond)
	}
	unlock, err := w.lock(id)
	if err != nil {
		allow()
		return nil, err
	}
	return func() { unlock(); allow() }, nil
}

func (w *Worker) busy(id string) bool {
	w.opsMu.Lock()
	defer w.opsMu.Unlock()
	return len(w.ops[id]) > 0
}

// kill ends what runs of box id, leaving its files and network to whoever holds
// its lock.
func (w *Worker) kill(id string) {
	b := &Box{ID: id, GVisor: w.GVisor}
	// A box being started has no record naming its process yet.
	if r, err := w.load(id); err == nil {
		b.PID = r.PID
	}
	w.runtime(b).kill(b)
}
