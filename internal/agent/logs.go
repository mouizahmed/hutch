package agent

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/userlayer"
)

const (
	defaultLogLines = 200
	maxLogLines     = 1000
)

// journal sends hutchd's own journal lines, the last n (since a zero since
// too), then new ones when follow is set, until emit fails or ctx ends. It is
// a variable so a test can replace it.
var journal = func(ctx context.Context, n int, since time.Time, follow bool, emit func(string) error) error {
	args := []string{"-u", "hutchd", "--no-pager", "-o", "short-iso", "-n", strconv.Itoa(n)}
	if !since.IsZero() {
		args = append(args, "--since=@"+strconv.FormatInt(since.Unix(), 10))
	}
	if follow {
		args = append(args, "-f")
	}
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("read the journal: %w", err)
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 1<<20)
	var stop error
	for sc.Scan() {
		if stop = emit(sc.Text()); stop != nil {
			break
		}
	}
	if stop == nil {
		stop = sc.Err()
	}
	if stop != nil {
		_ = cmd.Cancel()
	}
	if err := cmd.Wait(); stop == nil && ctx.Err() == nil && err != nil {
		return fmt.Errorf("read the journal: %w", err)
	}
	return stop
}

// serveLogs writes hutchd's recent log lines, with secrets redacted, to send.
func serveLogs(ctx context.Context, p api.MachineLogsParams, send func([]byte) error) error {
	n := p.Lines
	if n <= 0 {
		n = defaultLogLines
	}
	n = min(n, maxLogLines)
	var since time.Time
	if p.Since != "" {
		if d, err := time.ParseDuration(p.Since); err == nil && d > 0 {
			since = time.Now().Add(-d)
		} else if t, err := time.Parse(time.RFC3339, p.Since); err == nil {
			since = t
		} else {
			return rpc.Errorf(rpc.Invalid, "since %q: want a duration like 10m or an RFC 3339 time", p.Since)
		}
	}
	return journal(ctx, n, since, p.Follow, func(line string) error {
		return send([]byte(redactLog(line) + "\n"))
	})
}

var (
	logAuth     = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	logUserinfo = regexp.MustCompile(`(://[^/\s:@]+:)[^/\s@]+@`)
	logPair     = regexp.MustCompile(`([A-Za-z][A-Za-z0-9_.-]*)(["']?\s*[=:]\s*["']?)([^\s"'&,;]+)`)
	logKnown    = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[opsu]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|ht_[0-9a-f]{32})\b`)
)

const redacted = "[redacted]"

// redactLog hides what a log line shouldn't show: auth headers, passwords in
// URLs, values named like credentials (token=…, "api_key": "…"), and tokens of
// known shapes.
func redactLog(line string) string {
	line = logAuth.ReplaceAllString(line, "$1 "+redacted)
	line = logUserinfo.ReplaceAllString(line, "${1}"+redacted+"@")
	line = logPair.ReplaceAllStringFunc(line, func(m string) string {
		g := logPair.FindStringSubmatch(m)
		if g[3] == redacted || !userlayer.Secret(g[1], g[3]) {
			return m
		}
		return g[1] + g[2] + redacted
	})
	return logKnown.ReplaceAllString(line, redacted)
}
