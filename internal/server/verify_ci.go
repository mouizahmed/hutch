package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The loop's second check: once verify.sh passes (or there is none), a round
// waits for the checks of the branch's open pull request, read with gh in the
// box under its GitHub login, and sends a failed check's log to the agent.

const (
	// ciPollEvery is how often a round re-reads a pull request's checks.
	ciPollEvery = 20 * time.Second
	// ciNoChecksGrace is how long a round waits for checks to show up on a
	// pull request that has none yet, as after a push, before it takes the
	// pull request to have no CI.
	ciNoChecksGrace = 90 * time.Second
	// ciLogsMax is how many failed checks' logs go to the agent.
	ciLogsMax = 3
)

// ciResult is how a round's wait for CI ended. The zero value is no CI to wait
// for: no pull request, or no gh login.
type ciResult struct {
	url, head string // the pull request, and the commit its checks ran on
	passed    bool
	cached    bool // passed: these checks had already passed in an earlier round
	pending   bool // still running at verify.ci_timeout
	stopped   bool // the round ended while it waited
	failed    string
	msg       func(n, of int) string // failed: what goes to the agent
}

// ciPR is what gh pr view reports of a branch's pull request.
type ciPR struct {
	Number     int    `json:"number"`
	State      string `json:"state"`
	URL        string `json:"url"`
	HeadRefOid string `json:"headRefOid"`
}

// ciCheck is one of gh pr checks' rows.
type ciCheck struct {
	Name     string `json:"name"`
	Workflow string `json:"workflow"`
	Bucket   string `json:"bucket"` // pass, fail, pending, skipping or cancel
	Link     string `json:"link"`
}

// ciJob finds the Actions job in a check's link, whose log gh can read.
var ciJob = regexp.MustCompile(`/actions/runs/\d+/job(?:s)?/(\d+)`)

// boxRun runs argv in a box's checkout, waking the box when it slept, and
// returns its stdout, stderr and exit code.
func (s *Server) boxRun(ctx context.Context, box, dir string, argv ...string) (string, string, int, error) {
	w, err := s.awake(ctx, box)
	if err != nil {
		return "", "", 0, err
	}
	var out, errout bytes.Buffer
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{ID: box, Dir: dir, Argv: argv}, &out, &errout)
	return out.String(), errout.String(), code, err
}

// watchCI waits up to timeout for the checks of the open pull request of the
// thread's branch, and reports how they ended.
func (s *Server) watchCI(t api.Thread, dir string, timeout time.Duration) ciResult {
	k := verifyKey(t.Box, t.N)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	out, errout, code, err := s.boxRun(ctx, t.Box, dir, "gh", "pr", "view", "--json", "number,state,url,headRefOid")
	cancel()
	var pr ciPR
	if err != nil || code != 0 || json.Unmarshal([]byte(out), &pr) != nil || pr.State != "OPEN" {
		if err == nil && code != 0 && !strings.Contains(errout, "no pull requests found") {
			log.Printf("verify %s: gh pr view: exit %d: %s", k, code, strings.TrimSpace(errout))
		}
		return ciResult{}
	}
	r := ciResult{url: pr.URL, head: pr.HeadRefOid}
	s.mu.Lock()
	if v := s.verifies[k]; v != nil && v.ciGreen != "" && v.ciGreen == pr.HeadRefOid {
		r.passed, r.cached = true, true
	}
	s.mu.Unlock()
	if r.passed {
		return r
	}

	every := s.ciPoll
	if every <= 0 {
		every = ciPollEvery
	}
	start := time.Now()
	for {
		s.mu.Lock()
		v := s.verifies[k]
		stopped := v == nil || !v.active
		s.mu.Unlock()
		if stopped {
			r.stopped = true
			return r
		}
		checks, ok := s.ciChecks(t.Box, dir, pr.Number)
		if ok {
			var failed []ciCheck
			pending := false
			for _, c := range checks {
				switch c.Bucket {
				case "fail":
					failed = append(failed, c)
				case "pending":
					pending = true
				}
			}
			switch {
			case len(failed) > 0 && !pending:
				r.failed, r.msg = s.ciFailure(t.Box, dir, pr, failed)
				return r
			case !pending && len(checks) > 0:
				r.passed = true
				return r
			case len(checks) == 0 && time.Since(start) >= ciNoChecksGrace:
				return ciResult{} // a pull request with no CI
			}
		}
		if time.Since(start)+every > timeout {
			r.pending = true
			return r
		}
		time.Sleep(every)
	}
}

// ciChecks reads a pull request's checks; ok is false when gh couldn't.
func (s *Server) ciChecks(box, dir string, pr int) ([]ciCheck, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// gh pr checks exits 8 while checks are pending and 1 when one failed or
	// there are none; its JSON says which.
	out, errout, _, err := s.boxRun(ctx, box, dir, "gh", "pr", "checks", fmt.Sprint(pr), "--json", "name,workflow,bucket,link")
	if err != nil {
		return nil, false
	}
	if strings.TrimSpace(out) == "" {
		return nil, strings.Contains(errout, "no checks reported")
	}
	var checks []ciCheck
	if json.Unmarshal([]byte(out), &checks) != nil {
		return nil, false
	}
	return checks, true
}

// ciFailure describes failed checks for the agent, with the end of each
// Actions job's failed steps' log.
func (s *Server) ciFailure(box, dir string, pr ciPR, failed []ciCheck) (why string, msg func(n, of int) string) {
	names := make([]string, len(failed))
	for i, c := range failed {
		names[i] = c.Name
		if c.Workflow != "" {
			names[i] = c.Workflow + " / " + c.Name
		}
	}
	why = strings.Join(names, ", ")
	var b strings.Builder
	fmt.Fprintf(&b, "Fix it, commit and push to the pull request's branch, then stop.")
	per := verifyOutputMax / min(len(failed), ciLogsMax)
	for i, c := range failed {
		if i == ciLogsMax {
			fmt.Fprintf(&b, "\n\n%d more failed; `gh pr checks %d` lists them.", len(failed)-i, pr.Number)
			break
		}
		fmt.Fprintf(&b, "\n\n## %s\n%s\n", names[i], c.Link)
		m := ciJob.FindStringSubmatch(c.Link)
		if m == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		out, _, code, err := s.boxRun(ctx, box, dir, "gh", "run", "view", "--job", m[1], "--log-failed")
		cancel()
		if err != nil || code != 0 || strings.TrimSpace(out) == "" {
			continue
		}
		tail := &tailBuffer{max: per}
		_, _ = tail.Write([]byte(ciLog(out)))
		fmt.Fprintf(&b, "\n%s", tail.String())
	}
	rest := b.String()
	return why, func(n, of int) string {
		return fmt.Sprintf("CI failed on your pull request %s (commit %.12s): %s. This is fix %d of %d. ", pr.URL, pr.HeadRefOid, why, n, of) + rest
	}
}

// ciLogLine is the start of a line of gh run view --log: the job, the step,
// and the runner's timestamp, after a byte order mark on a step's first line.
var ciLogLine = regexp.MustCompile(`(?m)^[^\t\n]*\t[^\t\n]*\t\x{feff}?\d{4}-\d\d-\d\dT[\d:.]+Z ?`)

// ciANSI matches the colors in a runner's log, which gh writes as ^[ when
// its output isn't a terminal.
var ciANSI = regexp.MustCompile(`(?:\x1b|\^\[)\[[0-9;]*m`)

// ciLog trims a job's failed steps' log to what explains the failure: it ends
// at the last error the runner marked, before the job's cleanup, without each
// line's job, step and timestamp, or colors.
func ciLog(out string) string {
	out = ciANSI.ReplaceAllString(ciLogLine.ReplaceAllString(out, ""), "")
	if i := strings.LastIndex(out, "##[error]"); i >= 0 {
		if j := strings.IndexByte(out[i:], '\n'); j >= 0 {
			out = out[:i+j]
		}
	}
	return strings.TrimSpace(out)
}
