package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
)

// remoteURL is where a repository is fetched from outside a box.
var remoteURL = func(repo string) string { return "https://" + repo + ".git" }

// fetchOrigin brings origin's branches and tags, as the box's checkout of r
// sees them, up to date. A box whose network reaches the repository's host
// fetches them itself. For any other the lead does and hands them in, so the
// box, and whatever was already running in it, never goes online.
func (s *Server) fetchOrigin(ctx context.Context, w *workerConn, box string, r api.EnvironmentRepo) error {
	var err error
	if s.boxReaches(box, r.Repo) {
		var msg string
		var code int
		_, msg, code, err = s.execCaptureInBox(ctx, w, box, repoDir(r.Path), []string{"git", "fetch", "-q", "origin"})
		if err == nil && code != 0 {
			err = withOutput(fmt.Errorf("exit %d", code), msg)
		}
	} else {
		err = s.sendOrigin(ctx, w, box, r)
	}
	if err != nil {
		return fmt.Errorf("git fetch origin of %s: %w", r.Repo, err)
	}
	return nil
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

// mirrorDir holds the lead's bare copies of an environment's repositories.
func (s *Server) mirrorDir(environment string) string {
	return filepath.Join(s.cfg.Dir, "mirrors", environment)
}

// sendOrigin does the fetch of a box that can't: into the lead's mirror, then
// the objects the box lacks into its checkout, then its origin refs. The lead
// uses no login and none of its user's Git config.
func (s *Server) sendOrigin(ctx context.Context, w *workerConn, box string, r api.EnvironmentRepo) error {
	b, err := s.store.box(box)
	if err != nil {
		return err
	}
	mirror := filepath.Join(s.mirrorDir(b.Environment), fmt.Sprintf("%x.git", sha256.Sum256([]byte(r.Repo))))
	defer s.mirrors.lock(mirror)()
	if err := os.MkdirAll(mirror, 0o700); err != nil {
		return err
	}
	command := func(args ...string) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", mirror}, args...)...)
		cmd.Env = append(os.Environ(), "HOME="+mirror, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
		msg := &bytes.Buffer{}
		cmd.Stderr = msg
		return cmd, msg
	}
	git := func(input string, args ...string) (string, error) {
		cmd, msg := command(args...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			err = withOutput(err, msg.String())
		}
		return string(out), err
	}
	if _, err := git("", "init", "-q", "--bare"); err != nil {
		return err
	}
	if _, err := git("", "fetch", "-q", "--prune", remoteURL(r.Repo), "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		egress, _, _ := s.store.boxNetwork(box)
		host, _ := repoHost(r.Repo)
		return fmt.Errorf("the box's network (network.egress = %s) blocks %s, so Hutch fetched outside the box, without a login, and failed (a private repository needs the box to have the environment's GitHub account, or %s allowed): %w", egress, host, host, err)
	}

	// boxGit runs git in the box's checkout with input.
	boxGit := func(input io.Reader, args ...string) (string, error) {
		var out, msg bytes.Buffer
		code, err := execInWithStdin(ctx, w, api.ExecParams{ID: box, Dir: repoDir(r.Path), Argv: append([]string{"git"}, args...)}, input, &out, &msg)
		if err == nil && code != 0 {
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
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			has[ref] = sha
			held.WriteString(sha + "\n")
		}
	}
	// Those of the box's commits the mirror has too are what needn't be sent.
	known, err := git(held.String(), "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return err
	}
	ours, err := git("", "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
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
		if line = strings.TrimSpace(line); line != "" && !strings.HasSuffix(line, " missing") {
			want.WriteString("^" + line + "\n")
		}
	}
	pack, msg := command("pack-objects", "-q", "--revs", "--thin", "--stdout")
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
