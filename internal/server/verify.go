package server

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The verification loop: when an agent finishes a turn unwatched, hutchd runs
// the project's .hutch/verify.sh in its box. A failure goes back to the agent
// as its next message, up to verify.attempts times; you hear about the turn
// once, when verify passes or the attempts run out, not at every stop.

// verifyOutputMax is how much of verify.sh's output, from the end, goes back to
// the agent.
const verifyOutputMax = 6000

// verifyRun is the loop's state for one thread, guarded by s.mu.
type verifyRun struct {
	running bool // verify.sh is running now
	// active: the thread is in a round, from its turn ending until verify
	// passes or gives up; its alerts are held meanwhile.
	active bool
	fails  int         // failures sent back to the agent this round
	held   *api.Thread // the last alert held this round
	green  string      // fingerprint of the last code that passed
}

func verifyKey(box string, n int) string { return fmt.Sprintf("%s/%d", box, n) }

// verifyTurn reports whether a thread's report ends an agent's turn that the
// loop checks: it rang the bell, which Claude Code and Codex do (as Hutch sets
// them up) when a turn ends, and waits, with nobody watching. Going quiet alone
// isn't the end: an agent is quiet between its tool calls. An agent that asks
// before acting may be waiting on a permission prompt, which a message would
// answer, so it is left alone.
func verifyTurn(prev, t api.ThreadState, known bool) bool {
	return known && t.Agent != "" && !t.Viewed && t.Autonomy != agents.AutonomyAsk &&
		t.State == api.ThreadWaiting && t.Bell.After(prev.Bell)
}

// noteVerify updates a thread's round from its report, with s.mu held. It
// reports whether its alert, if any, is held, and whether verify should start.
func (s *Server) noteVerify(box string, prev, t api.ThreadState, known bool) (hold, start bool) {
	k := verifyKey(box, t.N)
	if s.verifies == nil {
		s.verifies = map[string]*verifyRun{}
	}
	v := s.verifies[k]
	if t.Viewed || t.State == api.ThreadExited {
		// You're looking, or it's gone: nothing to hold for.
		if v != nil {
			v.active, v.fails, v.held = false, 0, nil
		}
		return false, false
	}
	if verifyTurn(prev, t, known) {
		if v == nil {
			v = &verifyRun{}
			s.verifies[k] = v
		}
		v.active = true
		if !v.running {
			v.running = true
			start = true
		}
	}
	return v != nil && v.active, start
}

// showVerifying marks threads whose verify.sh runs, in a list of boxes, with
// s.mu held: busy, and not yet unread.
func (s *Server) showVerifying(b *api.Box) {
	for j := range b.Threads {
		if v := s.verifies[verifyKey(b.ID, b.Threads[j].N)]; v != nil && v.running {
			b.Threads[j].State, b.Threads[j].Unread = api.ThreadVerifying, false
		}
	}
}

// resetVerify starts a thread's next round afresh: you sent it a message.
func (s *Server) resetVerify(box string, n int) {
	s.mu.Lock()
	if v := s.verifies[verifyKey(box, n)]; v != nil {
		v.active, v.fails, v.held = false, 0, nil
	}
	s.mu.Unlock()
}

// verifySettings resolves verify.* for a box: machine and user settings, with
// the project's .hutch/hutch.toml from the box's checkout over them.
func (s *Server) verifySettings(ctx context.Context, w *workerConn, box, dir string) (*config.Config, error) {
	base, err := s.settings()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{ID: box, Dir: dir,
		Argv: []string{"sh", "-c", "cat .hutch/hutch.toml 2>/dev/null || true"}}, &out, &bytes.Buffer{})
	if err != nil || code != 0 || out.Len() == 0 {
		return base, nil
	}
	pdoc, err := config.Parse(config.Project, ".hutch/hutch.toml", out.Bytes())
	if err != nil {
		return base, nil // a broken project file is the template build's to report
	}
	return config.New(base.Doc(config.Machine), base.Doc(config.User), pdoc), nil
}

// verifyDir is where a thread's checkout is: its worktree, or /workspace.
func verifyDir(t api.Thread) string {
	if t.Dir == workspace || strings.HasPrefix(t.Dir, workspace+"/") {
		return t.Dir
	}
	return workspace
}

// fingerprintScript prints a hash of the checkout's commit and changes, or
// exits 3 when the project has no verify.sh.
const fingerprintScript = `test -f .hutch/verify.sh || exit 3
{ git rev-parse HEAD; git status --porcelain=v1 -uall; git diff HEAD; } 2>/dev/null | sha256sum | cut -c1-64`

// runVerify runs one round's check after a thread's turn ended.
func (s *Server) runVerify(t api.Thread) {
	k := verifyKey(t.Box, t.N)
	s.changed() // shows the thread as verifying
	outcome := func(f func(v *verifyRun)) {
		s.mu.Lock()
		v := s.verifies[k]
		if v != nil {
			v.running = false
			f(v)
		}
		s.mu.Unlock()
		s.changed()
	}
	// release ends the round without a verdict: the held alert, if any, goes out.
	release := func() {
		var held *api.Thread
		outcome(func(v *verifyRun) { held, v.active, v.fails, v.held = v.held, false, 0, nil })
		if held != nil {
			s.alert(*held)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	w, err := s.awake(ctx, t.Box)
	if err != nil {
		cancel()
		release()
		return
	}
	dir := verifyDir(t)
	cfg, err := s.verifySettings(ctx, w, t.Box, dir)
	if err != nil || cfg.Int("verify.attempts") <= 0 {
		cancel()
		release()
		return
	}
	attempts, timeout := int(cfg.Int("verify.attempts")), cfg.Duration("verify.timeout")
	var fp bytes.Buffer
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{ID: t.Box, Dir: dir,
		Argv: []string{"bash", "-c", fingerprintScript}}, &fp, &bytes.Buffer{})
	cancel()
	print := strings.TrimSpace(fp.String())
	s.mu.Lock()
	var green string
	if v := s.verifies[k]; v != nil {
		green = v.green
	}
	s.mu.Unlock()
	if err != nil || code != 0 || print == "" || print == green {
		// No verify.sh, or nothing changed since it last passed.
		release()
		return
	}

	vctx, vcancel := context.WithTimeout(context.Background(), timeout)
	defer vcancel()
	tail := &tailBuffer{max: verifyOutputMax}
	start := time.Now()
	code, err = rpc.Exec(vctx, w.sess, api.BoxExec, api.ExecParams{ID: t.Box, Dir: dir,
		Argv: []string{"bash", "-eo", "pipefail", ".hutch/verify.sh"}}, tail, tail)
	took := time.Since(start).Round(time.Second)
	if err == nil && code == 0 {
		s.store.event(t.Box, "verify", fmt.Sprintf("%d passed in %s", t.N, took))
		outcome(func(v *verifyRun) { v.green, v.active, v.fails, v.held = print, false, 0, nil })
		s.verifyAlert(t, "verified", "Verified", fmt.Sprintf("%s/%d: verify.sh passed (%s)", t.Box, t.N, t.Title))
		return
	}
	why := fmt.Sprintf("exit %d", code)
	if vctx.Err() != nil {
		why = "timed out after " + timeout.String()
	} else if err != nil {
		why = err.Error()
	}
	var fails int
	s.mu.Lock()
	if v := s.verifies[k]; v != nil {
		fails = v.fails
	}
	s.mu.Unlock()
	if fails >= attempts {
		s.store.event(t.Box, "verify", fmt.Sprintf("%d failed (%s); gave up after %d fixes", t.N, why, attempts))
		outcome(func(v *verifyRun) { v.active, v.fails, v.held = false, 0, nil })
		s.verifyAlert(t, "verify_failed", "Verify still fails",
			fmt.Sprintf("%s/%d: verify.sh still fails after %d fixes (%s)", t.Box, t.N, attempts, why))
		return
	}
	s.store.event(t.Box, "verify", fmt.Sprintf("%d failed (%s); fix %d of %d", t.N, why, fails+1, attempts))
	msg := fmt.Sprintf(".hutch/verify.sh failed (%s) after your changes; this is fix %d of %d. "+
		"Fix what it reports, then stop. Its output:\n\n%s", why, fails+1, attempts, strings.TrimSpace(tail.String()))
	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, err = s.threadOp(sctx, w, t.Box, guestproto.ThreadOp{Op: guestproto.ThreadSend, N: t.N, Message: msg})
	scancel()
	if err != nil {
		log.Printf("verify %s: sending the failure back: %v", k, err)
		outcome(func(v *verifyRun) { v.active, v.fails, v.held = false, 0, nil })
		s.verifyAlert(t, "verify_failed", "Verify failed",
			fmt.Sprintf("%s/%d: verify.sh failed (%s), and the agent couldn't be told", t.Box, t.N, why))
		return
	}
	// The agent works on it; its next turn's end starts the next check.
	outcome(func(v *verifyRun) { v.fails++ })
}

// verifyAlert ends a round with its verdict: the agent wants you now.
func (s *Server) verifyAlert(t api.Thread, event, title, message string) {
	s.events.send(api.Event{Type: api.EventAlert, Thread: &t})
	s.notify(event, t.Box, title, message)
}

// tailBuffer keeps the last max bytes written to it, from stdout and stderr at once.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
	cut bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.buf, b.cut = b.buf[over:], true
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cut {
		return "…" + string(b.buf)
	}
	return string(b.buf)
}
