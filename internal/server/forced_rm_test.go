package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A forced delete doesn't wait for a sleep, a wake or a save its machine never
// answers; one without force waits as for any.
func TestForcedDeleteCallsOffAHungMachine(t *testing.T) {
	for name, test := range map[string]struct {
		state api.BoxState
		run   func(context.Context, *movingFixture) error
	}{
		"sleep": {api.BoxRunning, func(_ context.Context, f *movingFixture) error {
			return f.call(f.s.boxSleep, api.IDParams{ID: "x"})
		}},
		"wake": {api.BoxAsleep, func(_ context.Context, f *movingFixture) error {
			return f.call(f.s.boxWake, api.IDParams{ID: "x"})
		}},
		"save": {api.BoxRunning, func(ctx context.Context, f *movingFixture) error {
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/boxes/x/snapshots", nil)
			r.SetPathValue("id", "x")
			f.s.httpSnapshotBox(w, r, nil)
			if w.Code >= 300 {
				return errors.New(w.Body.String())
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMovingFixture(t)
			b, err := f.s.store.box("x")
			if err != nil {
				t.Fatal(err)
			}
			b.State = test.state
			if err := f.s.store.putBox(b); err != nil {
				t.Fatal(err)
			}
			asked := make(chan struct{}, 8)
			hang := func(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
				asked <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			done := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
			serveWorker(t, f.s, "w-src", api.Worker{Name: "src", Class: "intel", CPUs: 8, MemMiB: 16384}, rpc.Mux{
				api.BoxSleep: hang, api.BoxWake: hang, api.BoxSnapshot: hang, api.BoxRm: done, api.BoxNetwork: done,
			})
			op := background(func() error { return test.run(t.Context(), f) })
			<-asked
			// One more in the queue, which may have the box before the delete does.
			queued := background(func() error { return test.run(t.Context(), f) })
			waits(t, queued)
			plain := background(func() error { return f.call(f.s.boxRm, api.RmParams{ID: "x"}) })
			waits(t, plain)
			forced := background(func() error { return f.call(f.s.boxRm, api.RmParams{ID: "x", Force: true}) })
			// Whichever of the two deletes gets the box first removes it.
			for _, done := range []<-chan error{forced, plain} {
				if err := ends(t, done); err != nil && rpc.KindOf(err) != rpc.NotFound {
					t.Fatal(err)
				}
			}
			if err := ends(t, op); err == nil || !strings.Contains(err.Error(), "removed by force") {
				t.Fatalf("the %s: %v", name, err)
			}
			ends(t, queued)
			holdsNothing(t, f.s)
		})
	}
}

// A forced delete also overtakes a copy that waits for the machine, which only
// shares the box, and what was waiting for the box before it.
func TestForcedDeleteOvertakesACopyAndTheQueue(t *testing.T) {
	for range 20 { // whichever of the two gets the box first
		s := newTestServer(t)
		cctx, release, err := s.share(t.Context(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
		copying, done := s.overtakable(cctx, "x")
		asks := func(ctx context.Context) error {
			ctx, release, err := s.holdBox(ctx, "x", errSlept, holdOpen, "being put to sleep", nil)
			if err != nil {
				return err
			}
			defer release()
			ctx, done := s.overtakable(ctx, "x")
			defer done()
			<-ctx.Done() // the machine never answers
			return context.Cause(ctx)
		}
		ctx, giveUp := context.WithCancel(t.Context())
		queued := background(func() error { return asks(ctx) })
		waits(t, queued)
		forced := background(func() error {
			_, release, err := s.holdBox(t.Context(), "x", errForced, holdRemove, "being deleted", nil)
			release()
			giveUp() // it had the box first
			return err
		})
		if err := ends(t, background(func() error { <-copying.Done(); return context.Cause(copying) })); !errors.Is(err, errForced) {
			t.Fatalf("the copy: %v", err)
		}
		done()
		release()
		if err := ends(t, forced); err != nil {
			t.Fatal(err)
		}
		ends(t, queued)
		holdsNothing(t, s)
	}
}
