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
// the environment's verify.sh in its box, then waits for the checks of the
// branch's open pull request. A failure of either goes back to the agent as its
// next message, up to verify.attempts times in all; you hear about the turn
// once, when both pass or the attempts run out, not at every stop.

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
	// ciGreen and ciFailed are the pull request heads whose checks last passed,
	// and last failed and went back to the agent.
	ciGreen, ciFailed string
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

// resetVerify starts a thread's next round afresh: you sent it a message, a
// new task, so its last finish is gone too.
func (s *Server) resetVerify(box string, n int) {
	s.mu.Lock()
	s.clearFinish(box, n)
	if v := s.verifies[verifyKey(box, n)]; v != nil {
		v.active, v.fails, v.held = false, 0, nil
	}
	s.mu.Unlock()
}

// verifySettings resolves verify.* for a box: machine and user settings, with
// the environment's hutch.toml over them: the box's checkout's, or the one it
// was built with for a recipe Hutch keeps.
func (s *Server) verifySettings(ctx context.Context, w *workerConn, box, dir string) (*config.Config, error) {
	base, err := s.settings()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{ID: box, Dir: dir,
		Argv: []string{"sh", "-c", `cat "$1" 2>/dev/null || true`, "sh", recipeScript(s.boxRecipeSource(box), "hutch.toml")}}, &out, &bytes.Buffer{})
	if err != nil || code != 0 || out.Len() == 0 {
		return base, nil
	}
	pdoc, err := config.Parse(config.Environment, ".hutch/hutch.toml", out.Bytes())
	if err != nil {
		return base, nil // a broken environment file is the template build's to report
	}
	return config.New(base.Doc(config.Machine), base.Doc(config.User), pdoc), nil
}

// boxRecipeSource is where box's recipe is.
func (s *Server) boxRecipeSource(box string) string {
	// What the box was built with, whatever the environment has since.
	if m, err := s.store.meta(box); err == nil && m.recipeSource != "" {
		return m.recipeSource
	}
	e, err := s.boxEnvironment(box)
	if err != nil {
		return api.RecipeRepo
	}
	return e.RecipeSource
}

// verifyDir is where a thread's checkout is: its worktree, or /workspace.
func verifyDir(t api.Thread) string {
	if t.Dir == workspace || strings.HasPrefix(t.Dir, workspace+"/") {
		return t.Dir
	}
	return workspace
}

// fingerprintScript prints a hash of the checkout's commit and changes, or
// exits 3 when there is no verify.sh at $1. Outside a checkout every turn counts
// as a change.
const fingerprintScript = `test -f "$1" || exit 3
git rev-parse --git-dir >/dev/null 2>&1 || { date +%s%N; exit; }
{ git rev-parse HEAD; git status --porcelain=v1 -uall; git diff HEAD; } 2>/dev/null | sha256sum | cut -c1-64`

// runVerify runs one round's check after a thread's turn ended: verify.sh,
// then the checks of the branch's pull request (verify_ci.go).
func (s *Server) runVerify(t api.Thread) {
	k := verifyKey(t.Box, t.N)
	s.changed() // shows the thread as verifying
	// release ends the round without a verdict: the held alert, if any, goes out.
	release := func() {
		var held *api.Thread
		s.endRound(t, api.VerifyNone, false, func(v *verifyRun) { held = v.held })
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
	script := recipeScript(s.boxRecipeSource(t.Box), "verify.sh")
	var fp bytes.Buffer
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{ID: t.Box, Dir: dir,
		Argv: []string{"bash", "-c", fingerprintScript, "bash", script}}, &fp, &bytes.Buffer{})
	cancel()
	print := strings.TrimSpace(fp.String())
	s.mu.Lock()
	var green string
	if v := s.verifies[k]; v != nil {
		green = v.green
	}
	s.mu.Unlock()
	if err != nil || (code != 0 && code != 3) || (code == 0 && print == "") {
		release()
		return
	}
	// ran: verify.sh ran and passed this round; with no verify.sh, or nothing
	// changed since it last passed, the round goes straight to CI.
	ran := false
	if code == 0 && print != green {
		vctx, vcancel := context.WithTimeout(context.Background(), timeout)
		tail := &tailBuffer{max: verifyOutputMax}
		start := time.Now()
		code, err = rpc.Exec(vctx, w.sess, api.BoxExec, api.ExecParams{ID: t.Box, Dir: dir,
			Argv: []string{"bash", "-eo", "pipefail", script}}, tail, tail)
		took := time.Since(start).Round(time.Second)
		timedOut := vctx.Err() != nil
		vcancel()
		if err != nil || code != 0 {
			why := fmt.Sprintf("exit %d", code)
			if timedOut {
				why = "timed out after " + timeout.String()
			} else if err != nil {
				why = err.Error()
			}
			s.verifyFailed(t, w, attempts, verifyFailure{
				what: "verify.sh", why: why,
				msg: func(n, of int) string {
					return fmt.Sprintf("%s failed (%s) after your changes; this is fix %d of %d. "+
						"Fix what it reports, then stop. Its output:\n\n%s", script, why, n, of, strings.TrimSpace(tail.String()))
				},
			})
			return
		}
		s.store.event(t.Box, "verify", fmt.Sprintf("%d passed in %s", t.N, took))
		s.verifyOutcome(k, func(v *verifyRun) { v.green, v.running = print, true })
		ran = true
	}

	ci := ciResult{}
	if cfg.Bool("verify.ci") {
		ci = s.watchCI(t, dir, cfg.Duration("verify.ci_timeout"))
	}
	switch {
	case ci.stopped:
		// You came back to it, or sent it a message: the round is over.
		s.verifyOutcome(k, func(*verifyRun) {})
	case ci.failed != "":
		s.verifyFailed(t, w, attempts, verifyFailure{what: "CI", why: ci.failed, msg: ci.msg, head: ci.head})
	case ci.pending:
		s.store.event(t.Box, "verify", fmt.Sprintf("%d: CI still running after %s", t.N, cfg.Duration("verify.ci_timeout")))
		s.endRound(t, api.VerifyPending, true, nil)
		s.verifyAlert(t, "ci_pending", "CI still running",
			fmt.Sprintf("%s/%d: %s's checks are still running after %s (%s)", t.Box, t.N, ci.url, cfg.Duration("verify.ci_timeout"), t.Title))
	case ci.passed && (ran || !ci.cached):
		s.store.event(t.Box, "verify", fmt.Sprintf("%d: CI passed on %s", t.N, ci.url))
		s.endRound(t, api.VerifyPassed, true, func(v *verifyRun) { v.ciGreen = ci.head })
		what := "CI passed"
		if ran {
			what = "verify.sh and CI passed"
		}
		s.verifyAlert(t, "verified", "Verified", fmt.Sprintf("%s/%d: %s (%s)", t.Box, t.N, what, t.Title))
	case ran:
		s.endRound(t, api.VerifyPassed, true, nil)
		s.verifyAlert(t, "verified", "Verified", fmt.Sprintf("%s/%d: verify.sh passed (%s)", t.Box, t.N, t.Title))
	case code == 0 && print == green || ci.passed:
		// Nothing changed since verify.sh passed, or the pull request's checks
		// already passed on this head: the turn's code is verified, with
		// nothing run.
		var held *api.Thread
		s.endRound(t, api.VerifyPassed, false, func(v *verifyRun) { held = v.held })
		if held != nil {
			s.alert(*held)
		}
	default:
		// Nothing to check: no verify.sh, and no pull request or checks that
		// already passed.
		release()
	}
}

// endRound ends a thread's round with its verdict, verify: also, if given,
// records more on its state first. When the round was still on (nobody took
// the thread over meanwhile), a finished event goes out, counting the check
// that just ran when checked.
func (s *Server) endRound(t api.Thread, verify string, checked bool, also func(v *verifyRun)) {
	var on bool
	var attempts int
	s.verifyOutcome(verifyKey(t.Box, t.N), func(v *verifyRun) {
		on, attempts = v.active, v.fails
		if checked {
			attempts++
		}
		if also != nil {
			also(v)
		}
		v.active, v.fails, v.held = false, 0, nil
	})
	if on {
		s.finished(t, api.Finished{Verify: verify, Attempts: attempts})
	}
}

// finished tells clients an agent's task ended, and keeps how as the thread's
// last finish until a new task starts.
func (s *Server) finished(t api.Thread, f api.Finished) {
	s.mu.Lock()
	s.noteFinish(t.Box, t.N, f)
	s.mu.Unlock()
	// The thread's state as it ended, no longer verifying, goes out first.
	_ = s.refreshEvents()
	s.events.send(api.Event{Type: api.EventFinished, Thread: &t, Finished: &f})
}

// noteFinish keeps a thread's last finish, with s.mu held.
func (s *Server) noteFinish(box string, n int, f api.Finished) {
	if s.finishes == nil {
		s.finishes = map[string]map[int]api.Finished{}
	}
	if s.finishes[box] == nil {
		s.finishes[box] = map[int]api.Finished{}
	}
	if err := s.store.putFinish(box, n, f); err != nil {
		log.Printf("finish %s/%d: %v", box, n, err)
	}
	s.finishes[box][n] = f
}

// clearFinish forgets a thread's last finish, with s.mu held.
func (s *Server) clearFinish(box string, n int) {
	if err := s.store.deleteFinish(box, n); err != nil {
		log.Printf("clear finish %s/%d: %v", box, n, err)
	}
	delete(s.finishes[box], n)
}

// lastFinish is how a thread's task last ended, if it hasn't worked since.
func (s *Server) lastFinish(box string, n int) (api.Finished, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.finishes[box][n]
	return f, ok
}

// verifyOutcome records how a round's check went: it's no longer running.
func (s *Server) verifyOutcome(k string, f func(v *verifyRun)) {
	s.mu.Lock()
	if v := s.verifies[k]; v != nil {
		v.running = false
		f(v)
	}
	s.mu.Unlock()
	s.changed()
}

// verifyFailure is a failed check: verify.sh or CI.
type verifyFailure struct {
	what, why string
	// msg is what goes to the agent, given the fix's number and the attempts.
	msg  func(n, of int) string
	head string // CI: the pull request's head commit the checks failed on
}

// verifyFailed sends a failure back to the agent, or gives up when the round's
// attempts are spent.
func (s *Server) verifyFailed(t api.Thread, w *workerConn, attempts int, f verifyFailure) {
	k := verifyKey(t.Box, t.N)
	var fails int
	var lastHead string
	s.mu.Lock()
	if v := s.verifies[k]; v != nil {
		fails, lastHead = v.fails, v.ciFailed
	}
	s.mu.Unlock()
	if fails >= attempts {
		s.store.event(t.Box, "verify", fmt.Sprintf("%d: %s failed (%s); gave up after %d fixes", t.N, f.what, f.why, attempts))
		s.endRound(t, api.VerifyFailed, true, nil)
		s.verifyAlert(t, "verify_failed", f.what+" still fails",
			fmt.Sprintf("%s/%d: %s still fails after %d fixes (%s)", t.Box, t.N, f.what, attempts, f.why))
		return
	}
	s.store.event(t.Box, "verify", fmt.Sprintf("%d: %s failed (%s); fix %d of %d", t.N, f.what, f.why, fails+1, attempts))
	msg := f.msg(fails+1, attempts)
	if f.head != "" && f.head == lastHead {
		msg = fmt.Sprintf("The pull request's head is still %.12s, the commit that failed last time: commit and push your fix.\n\n", f.head) + msg
	}
	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, err := s.threadOp(sctx, w, t.Box, guestproto.ThreadOp{Op: guestproto.ThreadSend, N: t.N, Message: msg})
	scancel()
	if err != nil {
		log.Printf("verify %s: sending the failure back: %v", k, err)
		s.endRound(t, api.VerifyFailed, true, nil)
		s.verifyAlert(t, "verify_failed", f.what+" failed",
			fmt.Sprintf("%s/%d: %s failed (%s), and the agent couldn't be told", t.Box, t.N, f.what, f.why))
		return
	}
	// The agent works on it; its next turn's end starts the next check.
	s.verifyOutcome(k, func(v *verifyRun) {
		v.fails++
		if f.head != "" {
			v.ciFailed = f.head
		}
	})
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
