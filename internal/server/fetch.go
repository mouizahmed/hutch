package server

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"regexp"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// What Hutch reads from a box it's fetching for, at most: the box may be hostile.
const (
	maxBoxOutput = 16 << 20
	maxMessage   = 64 << 10
)

// refusedFetch is what Git says when a repository is refused, which the user
// has to fix: a login, the box's network or network.allow. Other failures may
// pass on their own.
var refusedFetch = regexp.MustCompile(`could not read (Username|Password)|terminal prompts disabled|Authentication failed|[Rr]epository .*not found|returned error: 40[134]|response 403|code 403 from proxy|transport '[a-z+]+' not allowed|[Pp]rotocol .*(disabled|not allowed)`)

// refused gives err the kind of a refused fetch when what Git said is one.
func refused(err error, said string) error {
	if refusedFetch.MatchString(said) {
		return rpc.Errorf(rpc.Unreachable, "%w", err)
	}
	return err
}

// fetchOrigin brings origin's branches and tags, as the box's checkout of r
// sees them, up to date. A box whose network reaches the repository's host
// fetches them itself. For any other the lead does and hands them in, so the
// box, and whatever was already running in it, never goes online.
func (s *Server) fetchOrigin(ctx context.Context, w *workerConn, box string, r api.EnvironmentRepo) error {
	// The lead's fetch has these limits too (fetchMirror).
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	var err error
	if s.boxReaches(box, r.Repo) {
		out, msg := &capped{max: maxMessage}, &capped{max: maxMessage}
		var code int
		code, err = s.exec(ctx, w, api.ExecParams{ID: box, Dir: repoDir(r.Path), Argv: []string{"git",
			"-c", "http.lowSpeedLimit=1000", "-c", fmt.Sprintf("http.lowSpeedTime=%d", leadStall),
			"fetch", "-q", "origin"}}, nil, out, msg)
		if err == nil && code != 0 {
			err = refused(withOutput(fmt.Errorf("exit %d", code), msg.String()), msg.String())
		}
	} else {
		err = s.sendOrigin(ctx, w, box, r)
	}
	if err != nil {
		return fmt.Errorf("git fetch origin of %s: %w", r.Repo, err)
	}
	return nil
}

// fetchOrigins is fetchOrigin for each of repos, at once. The first to fail
// ends the others.
func (s *Server) fetchOrigins(ctx context.Context, w *workerConn, box string, repos []api.EnvironmentRepo) error {
	g, ctx := errgroup.WithContext(ctx)
	for _, r := range repos {
		g.Go(func() error { return s.fetchOrigin(ctx, w, box, r) })
	}
	return g.Wait()
}

// withOutput adds what a command said to its error.
func withOutput(err error, output string) error {
	if output = strings.TrimSpace(output); output != "" {
		return fmt.Errorf("%w: %s", err, output)
	}
	return err
}

// repoHost is the host and port a repository is fetched from over HTTPS.
func repoHost(repo string) (host, port string) {
	host, _, _ = strings.Cut(repo, "/")
	if h, p, err := net.SplitHostPort(host); err == nil {
		return h, p
	}
	return host, "443"
}

// boxReaches reports whether the box's network lets it reach repo's host, as
// its keys proxy decides it.
func (s *Server) boxReaches(box, repo string) bool {
	egress, domains, _ := s.store.boxNetwork(box)
	host, port := repoHost(repo)
	account, granted, err := s.boxGitHub(box)
	login := err == nil && account != nil && granted && host == "github.com" && port == "443"
	return keys.EgressPolicy{Mode: egress, Domains: domains}.AllowsHost(host, port, s.store.boxAllow(box), login)
}

// objectName is a commit or tag as Git names it.
var objectName = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// sendOrigin does the fetch of a box that can't: into the lead's mirror, then
// the objects the box lacks into its checkout, then its origin refs.
func (s *Server) sendOrigin(ctx context.Context, w *workerConn, box string, r api.EnvironmentRepo) error {
	b, err := s.store.box(box)
	if err != nil {
		return err
	}
	mirror := s.mirrorPath(b.Environment, r.Repo)
	ours, err := s.fetchMirror(ctx, mirror, r.Repo)
	if err != nil {
		egress, _, _ := s.store.boxNetwork(box)
		host, port := repoHost(r.Repo)
		err = fmt.Errorf("the box's network (network.egress = %s) blocks %s, so Hutch fetched outside the box, without a login, and failed (a private repository needs the box to have the environment's GitHub account; a host on a private network needs %s in network.allow): %w", egress, host, net.JoinHostPort(host, port), err)
		log.Printf("fetch for %s: %v", box, err)
		return err
	}

	// boxGit runs git in the box's checkout with input.
	boxGit := func(input io.Reader, args ...string) (string, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		out, msg := &capped{max: maxBoxOutput, full: cancel}, &capped{max: maxMessage}
		code, err := s.exec(ctx, w, api.ExecParams{ID: box, Dir: repoDir(r.Path), Argv: append([]string{"git"}, args...)}, input, out, msg)
		switch {
		case out.over:
			err = fmt.Errorf("git %s in the box wrote more than %d MiB", args[0], maxBoxOutput>>20)
		case err == nil && code != 0:
			err = withOutput(fmt.Errorf("git %s exited %d", args[0], code), msg.String())
		}
		return out.String(), err
	}
	theirs, err := boxGit(strings.NewReader(""), "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return err
	}
	has := map[string]string{} // the box's refs
	var held strings.Builder
	for line := range strings.Lines(theirs) {
		// Anything else would be Git's to work out, at the box's asking.
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), " "); ok && objectName.MatchString(sha) {
			has[ref] = sha
			held.WriteString(sha + "\n")
		}
	}
	// Those of the box's commits the mirror has too are what needn't be sent.
	known, err := s.readMirror(ctx, mirror, held.String(), "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return err
	}
	var want, updates strings.Builder
	for line := range strings.Lines(ours) {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		// As git fetch does: origin's branches move, and a tag the box has stays.
		if name, branch := strings.CutPrefix(ref, "refs/heads/"); branch {
			ref = "refs/remotes/origin/" + name
		} else if has[ref] != "" {
			continue
		}
		if has[ref] != sha {
			want.WriteString(sha + "\n")
			fmt.Fprintf(&updates, "update %s %s\n", ref, sha)
		}
	}
	if updates.Len() == 0 {
		return nil
	}
	for line := range strings.Lines(known) {
		if line = strings.TrimSpace(line); objectName.MatchString(line) {
			want.WriteString("^" + line + "\n")
		}
	}
	// Without the mirror's lock, so a slow box holds up no other: nothing
	// removes objects from a mirror.
	pack, msg := s.mirrorGit(ctx, mirror, "pack-objects", "-q", "--revs", "--thin", "--stdout")
	pack.Stdin = strings.NewReader(want.String())
	objects, err := pack.StdoutPipe()
	if err != nil {
		return err
	}
	if err := pack.Start(); err != nil {
		return err
	}
	_, err = boxGit(objects, "index-pack", "--stdin", "--fix-thin")
	// Unread, pack-objects would wait on a full pipe for ever.
	io.Copy(io.Discard, objects)
	if werr := pack.Wait(); werr != nil {
		return withOutput(werr, msg.String())
	}
	if err != nil {
		return err
	}
	_, err = boxGit(strings.NewReader(updates.String()), "update-ref", "--stdin")
	return err
}
