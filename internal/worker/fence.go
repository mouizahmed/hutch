//go:build linux

package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// A fence sleeps fenceAtOnce boxes at a time, starting another when one takes
// longer than fenceTurn, and force-stops those not asleep after fenceWait.
var fenceTurn, fenceWait = 20 * time.Second, 5 * time.Minute

const fenceAtOnce = 4

// Fence puts every running box to sleep, force-stopping one that can't be, or
// not in time: another machine may run it now. The error names every box
// force-stopped, or still running.
func (w *Worker) Fence(ctx context.Context) error {
	boxes, err := w.List()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, fenceWait)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		errs  []error
		turns = make(chan struct{}, fenceAtOnce)
	)
	for _, b := range boxes {
		if b.State != Running {
			continue
		}
		wg.Go(func() {
			select {
			case turns <- struct{}{}:
				next := sync.OnceFunc(func() { <-turns })
				defer next()
				defer time.AfterFunc(fenceTurn, next).Stop()
			case <-ctx.Done():
			}
			if err := w.fence(ctx, b.ID); err != nil {
				mu.Lock()
				defer mu.Unlock()
				errs = append(errs, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// fence puts one box to sleep before ctx ends, else force-stops it.
func (w *Worker) fence(ctx context.Context, id string) error {
	slept := make(chan error, 1)
	if ctx.Err() == nil {
		go func() {
			_, err := w.Sleep(ctx, id)
			slept <- err
		}()
	}
	// The sleep may wait for the box's lock or its VM whatever ctx says: the
	// force-stop is what ends it.
	var err error
	select {
	case err = <-slept:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil {
		log.Printf("fenced: %s asleep", id)
		return nil
	}
	log.Printf("fenced: sleep %s: %v; force-stopping", id, err)
	if ferr := w.ForceStop(id); ferr != nil {
		return fmt.Errorf("box %s may still be running: sleep: %w; force-stop: %w", id, err, ferr)
	}
	return fmt.Errorf("box %s: sleep failed (force-stopped): %w", id, err)
}
