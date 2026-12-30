package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// An open request's access is checked again at every change and every accessEvery.
const (
	accessEvery = 5 * time.Second
	// accessGrace is how long checks may fail to answer before the request ends.
	accessGrace = 30 * time.Second
)

// accessWatch is closed at the next write that can end someone's access.
func (s *store) accessWatch() <-chan struct{} {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	if s.access == nil {
		s.access = make(chan struct{})
	}
	return s.access
}

func (s *store) accessChanged() {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	if s.access != nil {
		close(s.access)
		s.access = nil
	}
}

type accessSinceKey struct{}

// signIn is requireAuth for a request that may stay open: the returned
// request's context is canceled when its access ends.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request, query bool) (*api.APIToken, *http.Request, context.CancelFunc) {
	// Watched from before the check, so a change during it is seen.
	changed, ok := r.Context().Value(accessSinceKey{}).(<-chan struct{})
	if !ok {
		changed = s.store.accessWatch()
	}
	tok := s.requireAuth(w, r, query)
	if tok == nil {
		return nil, nil, nil
	}
	if r.Context().Value(cliCaller{}) != nil {
		return tok, r, func() {}
	}
	secret, _ := s.requestSecret(r, query)
	byIdentity := strings.HasPrefix(tok.ID, tailscaleTokenPrefix)
	ctx, end := context.WithCancel(r.Context())
	go s.watchAccess(ctx, end, changed, func() (bool, error) { return s.checkAccess(ctx, r, secret, byIdentity) })
	return tok, r.WithContext(ctx), end
}

func (s *Server) watchAccess(ctx context.Context, end context.CancelFunc, changed <-chan struct{}, check func() (final bool, err error)) {
	tick := time.NewTicker(s.accessEvery)
	defer tick.Stop()
	var failing time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-tick.C:
		}
		changed = s.store.accessWatch()
		final, err := check()
		switch {
		case err == nil:
			failing = time.Time{}
			continue
		case !final && failing.IsZero():
			failing = time.Now()
			continue
		case !final && time.Since(failing) < s.accessGrace:
			continue
		}
		end()
		return
	}
}

// checkAccess is tailscaleGate and requireAuth again, for a request already let
// in. final is a definite no, not something a later check might answer.
func (s *Server) checkAccess(ctx context.Context, r *http.Request, secret string, byIdentity bool) (final bool, err error) {
	var id *tailscaleIdentity
	var own bool
	if viaNode, peer := tailnetPeer(r); peer {
		var no *accessRefusal
		if id, own, no = s.tailnetAccess(ctx, viaNode, r.RemoteAddr); no != nil {
			return no.final, no
		}
	}
	if !byIdentity {
		_, err = s.authenticateToken(secret)
		return errors.Is(err, errTokenInvalid) || errors.Is(err, errTokenExpired), err
	}
	switch {
	case id == nil:
		return true, errors.New("api.tailscale_allow was emptied")
	case own: // also how whoIs says it couldn't tell
		return false, errors.New("the caller may be this machine")
	}
	return false, nil
}
