package server

import (
	"context"
	"io"

	"github.com/mouizahmed/hutch/internal/api"
)

// forkEnvironment makes a box of p's environment as hutch new does, taking the
// Git work of src when there is one.
func (s *Server) forkEnvironment(ctx context.Context, p api.ForkParams, src api.Box, stdout, stderr io.Writer) (api.Box, error) {
	n := &newBox{ForkParams: p, source: src}
	n.FromBox = src.ID
	unpin, err := s.newFromTemplate(n)
	if err != nil {
		return api.Box{}, err
	}
	defer unpin()
	b, _, err := s.makeBox(ctx, n, stdout, stderr)
	return b, err
}

// forkEnvironmentBox copies the box p.Source, past the checks of its request.
func (s *Server) forkEnvironmentBox(ctx context.Context, _ *workerConn, _ api.Box, p api.ForkParams, stderr io.Writer) (api.Box, error) {
	// Its caller has already checked the logins; this one asks for none in particular.
	if p.Credentials == nil {
		p.Credentials = []string{"*"}
	}
	n := &newBox{ForkParams: p}
	if err := s.newCopy(n); err != nil {
		return api.Box{}, err
	}
	b, _, err := s.makeBox(ctx, n, io.Discard, stderr)
	return b, err
}
