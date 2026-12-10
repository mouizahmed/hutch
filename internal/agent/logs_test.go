package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestRedactLog(t *testing.T) {
	const key = "ht_0123456789abcdef0123456789abcdef"
	secrets := []string{key, "sk-ant-api03-realsecretvalue12345", "ghp_realgithubtoken1234567890", "s3cretpass", "AKIAREALKEYVALUE", "tok-abcdef123456"}
	for _, line := range []string{
		"2026-12-10T10:00:00+0000 vps hutchd[1]: api call with " + key,
		"hutchd[1]: login sk-ant-api03-realsecretvalue12345 refreshed",
		"hutchd[1]: GET /v1/boxes/x/attach?token=tok-abcdef123456&rows=24",
		`hutchd[1]: config {"api_key": "AKIAREALKEYVALUE", "name": "x"}`,
		"hutchd[1]: clone https://user:s3cretpass@github.com/o/r.git failed",
		"hutchd[1]: Authorization: Bearer ghp_realgithubtoken1234567890",
		"hutchd[1]: env AWS_SECRET_KEY=AKIAREALKEYVALUE",
	} {
		got := redactLog(line)
		for _, s := range secrets {
			if strings.Contains(got, s) {
				t.Errorf("redactLog(%q) = %q, which still has %q", line, got, s)
			}
		}
		if !strings.Contains(got, "hutchd[1]") {
			t.Errorf("redactLog(%q) = %q lost the line", line, got)
		}
	}
	for _, line := range []string{
		"2026-12-10T10:00:00+0000 vps hutchd[1]: link: connected to the lead at 10.0.0.1:7443",
		"hutchd[1]: uploaded box-1 gen 3 in 2s: 12 chunks; max_tokens=4096 rows=24",
		"hutchd[1]: memory: 91% used (high at 85%)",
	} {
		if got := redactLog(line); got != line {
			t.Errorf("redactLog(%q) = %q, want it unchanged", line, got)
		}
	}
}

func TestServeLogs(t *testing.T) {
	var gotN int
	var gotSince time.Time
	var gotFollow bool
	old := journal
	t.Cleanup(func() { journal = old })
	journal = func(_ context.Context, n int, since time.Time, follow bool, emit func(string) error) error {
		gotN, gotSince, gotFollow = n, since, follow
		for _, l := range []string{"started", "token=hunter2hunter2 ok"} {
			if err := emit(l); err != nil {
				return err
			}
		}
		return nil
	}
	var out strings.Builder
	send := func(b []byte) error { out.Write(b); return nil }

	if err := serveLogs(t.Context(), api.MachineLogsParams{}, send); err != nil {
		t.Fatal(err)
	}
	if out.String() != "started\ntoken=[redacted] ok\n" || gotN != defaultLogLines || !gotSince.IsZero() || gotFollow {
		t.Fatalf("defaults: %q n=%d since=%v follow=%v", out.String(), gotN, gotSince, gotFollow)
	}
	if err := serveLogs(t.Context(), api.MachineLogsParams{Lines: 1 << 20, Since: "10m", Follow: true}, send); err != nil {
		t.Fatal(err)
	}
	if gotN != maxLogLines || !gotFollow || time.Since(gotSince) < 9*time.Minute || time.Since(gotSince) > 11*time.Minute {
		t.Fatalf("bounded: n=%d since=%v follow=%v", gotN, gotSince, gotFollow)
	}
	if err := serveLogs(t.Context(), api.MachineLogsParams{Since: "2026-12-10T10:00:00Z"}, send); err != nil || gotSince.Unix() != 1796896800 {
		t.Fatalf("an RFC 3339 since: %v %v", gotSince, err)
	}
	for _, bad := range []string{"--vacuum-size=1", "yesterday", "-5m"} {
		if err := serveLogs(t.Context(), api.MachineLogsParams{Since: bad}, send); rpc.KindOf(err) != rpc.Invalid {
			t.Errorf("since %q: %v, want an invalid error", bad, err)
		}
	}
}
