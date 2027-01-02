package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/webui"
)

const desktopMemMiB = 2048

func (s *Server) httpDesktopInstall(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if _, err := s.store.box(id); err != nil {
		writeErr(w, err)
		return
	}
	s.runOp(w, r, api.OpDesktop, id, http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		stdout, stderr := out.Writers()
		if err := s.addDesktop(ctx, id, stdout, stderr); err != nil {
			return opDoneHTTPResponse{}, err
		}
		b, err := s.getBoxByID(ctx, id)
		b = s.enrichBox(b)
		return opDoneHTTPResponse{Box: &b}, err
	})
}

// A sleep or a delete calls it off.
func (s *Server) addDesktop(ctx context.Context, id string, stdout, stderr io.Writer) error {
	if err := s.refuseCreating(ctx, id); err != nil {
		return err
	}
	ctx, release, err := s.hold(ctx, id, holdOpen, "getting a desktop", stderr)
	if err != nil {
		return err
	}
	defer release()
	b, err := s.store.box(id)
	if err != nil || b.Desktop {
		return err
	}
	switch {
	case notVersion(b) != nil:
		return notVersion(b)
	case b.Kind != api.BoxWork:
		return rpc.Errorf(rpc.Conflict, "%s is a template box: set desktop = true in its environment's hutch.toml and build the template", id)
	case b.MemMiB < desktopMemMiB:
		return rpc.Errorf(rpc.Conflict, "a desktop needs 2 GB of memory, and %s has %d MB: resize it first, which restarts its programs", id, b.MemMiB)
	}
	ctx, done := s.callable(ctx, id, false)
	defer done()
	w, err := s.awake(ctx, id)
	if err != nil {
		return err
	}
	// A wake can't be called off to its end, and what follows can.
	ctx, done = s.callable(ctx, id, false)
	defer done()
	if err := s.desktopReachable(ctx, w, id); err != nil {
		return err
	}
	err = s.installDesktop(ctx, w, id, stdout, stderr)
	if why := context.Cause(ctx); err != nil && why != nil {
		return fmt.Errorf("%s got no desktop, add it again: %w", id, why)
	}
	return err
}

func (s *Server) installDesktop(ctx context.Context, w *workerConn, box string, stdout, stderr io.Writer) error {
	if !s.hasCommand(ctx, w, box, "apt-get") {
		return errors.New("a desktop needs an image with apt-get, like the default image, Debian or Ubuntu, and this one has none")
	}
	step(stdout, "install the desktop")
	tail := &tailBuffer{max: 400}
	if err := s.runStep(ctx, w, box, api.ExecParams{User: "root", Argv: []string{"sh", "-ec", string(agents.Desktop), "sh", base64.StdEncoding.EncodeToString(webui.Icon())}},
		io.MultiWriter(stdout, tail), io.MultiWriter(stderr, tail)); err != nil {
		return fmt.Errorf("the desktop wasn't installed: %s (%w)", cmp.Or(lastLine(tail), "it said nothing"), err)
	}
	if err := s.runStep(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-ec", string(agents.Tools)}}, stdout, stderr); err != nil {
		return fmt.Errorf("give the agents the desktop's skill: %w", err)
	}
	if err := s.writeDesktopMCP(ctx, w, box); err != nil {
		return err
	}
	return s.store.setDesktop(box)
}

// It refuses rather than lift a limit, which is the owner's to do.
func (s *Server) desktopReachable(ctx context.Context, w *workerConn, id string) error {
	egress, _, _ := s.store.boxNetwork(id)
	if !egress.Restricted() {
		return nil
	}
	var mirrors, said strings.Builder
	if err := s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"apt-get", "update", "--print-uris"}}, &mirrors, &said); err != nil {
		return fmt.Errorf("read the package mirrors of %s: %w", id, withOutput(err, said.String()))
	}
	direct := keys.EgressPolicy{Mode: keys.EgressDeny} // the proxy carries no plain HTTP
	var blocked []string
	for _, from := range append(strings.Split(mirrors.String(), "\n"), "https://github.com", "https://release-assets.githubusercontent.com") {
		from, _, _ = strings.Cut(strings.TrimPrefix(from, "'"), "'")
		u, err := url.Parse(from)
		if err != nil || u.Host == "" {
			continue
		}
		host := rpc.Printable(u.Hostname())
		var reached bool
		if u.Scheme == "http" {
			reached = direct.AllowsHost(host, cmp.Or(u.Port(), "80"), s.store.boxAllow(id), false)
		} else {
			reached = s.boxReaches(id, net.JoinHostPort(host, cmp.Or(u.Port(), "443")))
		}
		if !reached && !slices.Contains(blocked, host) {
			blocked = append(blocked, host)
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return rpc.Errorf(rpc.Conflict, "the network of %s (network.egress = %s) blocks %s, where a desktop is downloaded from: open its network, add the desktop, then set the limit again",
		id, egress, strings.Join(blocked, ", "))
}
