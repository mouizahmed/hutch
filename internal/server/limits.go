package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/mouizahmed/hutch/internal/config"
)

// limitError means a limit stops a box from starting now; it waits.
type limitError struct {
	key   string
	value int64
}

func (e *limitError) Error() string { return fmt.Sprintf("%s (%d) reached", e.key, e.value) }

// limits resolves a limits.* key: yours, capped by the machine's when it sets one.
func (s *Server) limits(key string) (any, error) {
	cfg, err := s.settings()
	if err != nil {
		return nil, err
	}
	v, err := cfg.Get(key)
	if err != nil {
		return nil, err
	}
	if v.Layer != config.User {
		return v.Value, nil
	}
	mcfg, err := s.machineSettings()
	if err != nil {
		return nil, err
	}
	sv, err := mcfg.Get(key)
	if err != nil || sv.Layer != config.Machine {
		return v.Value, err
	}
	switch a := v.Value.(type) {
	case int64:
		return min(a, sv.Value.(int64)), nil
	case time.Duration:
		return min(a, sv.Value.(time.Duration)), nil
	}
	return v.Value, nil
}

func (s *Server) limitInt(key string) (int64, error) {
	v, err := s.limits(key)
	if err != nil {
		return 0, err
	}
	return v.(int64), nil
}

// roomPoll is how often a box waiting for room tries again.
var roomPoll = 10 * time.Second

// placeWait places a box, waiting (queued, with a notification) while a limit is
// reached or the workers (or the one requested) are full. It returns when the box can start, or ctx ends.
func (s *Server) placeWait(ctx context.Context, n need, requested, box string, out io.Writer) (worker *workerConn, reservation func(), err error) {
	if requested != "" {
		if err := s.checkFits(n, requested); err != nil {
			return nil, nil, err
		}
	}
	o, _ := ctx.Value(opKey{}).(*operation)
	reason := ""
	defer func() {
		if reason != "" {
			s.setOpWaiting(o, "", false)
			s.queued.Add(-1)
		}
		// A cancel accepted before the wait cleared wins over the reservation.
		if err == nil && ctx.Err() != nil {
			reservation()
			worker, reservation, err = nil, nil, ctx.Err()
		}
	}()
	for {
		w, release, err := s.place(n, requested)
		if err == nil {
			return w, release, nil
		}
		var lim *limitError
		if !errors.Is(err, errNoRoom) && !errors.As(err, &lim) {
			return nil, nil, err
		}
		if err.Error() != reason {
			if reason == "" {
				s.queued.Add(1)
				s.notify("queued", box, "Box queued", fmt.Sprintf("%s is queued: %v", box, err))
			}
			reason = err.Error()
			line := fmt.Sprintf("Queued: %v. %s starts when there's room.\n", err, box)
			s.setOpWaiting(o, "waiting for room: "+reason, n.creating)
			if o != nil && out == io.Discard {
				o.append(true, []byte(line))
			} else {
				fmt.Fprint(out, line)
			}
			s.store.event(box, "queued", reason)
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(roomPoll):
		}
	}
}

var errNoRoom = errors.New("no room")
