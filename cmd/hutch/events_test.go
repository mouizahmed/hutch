package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
)

// hutch events --json reports changes, not every resend of the state, and turns
// an agent's state changes into idle, and passes the machine's finished on.
func TestEventTranslator(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var tr api.EventTranslator
	box := func(state api.BoxState) api.Event {
		return api.Event{Type: api.EventBox, Box: &api.Box{ID: "b", State: state, Machine: "home"}}
	}
	thread := func(n int, agent string, state api.ThreadStatus) api.Event {
		return api.Event{Type: api.EventThread, Thread: &api.Thread{Box: "b", N: n, Agent: agent, Title: "t", State: state}}
	}
	types := func(es []api.StableEvent) string {
		var ts []string
		for _, e := range es {
			if e.V != 1 || e.Time != "2026-12-10T12:00:00Z" {
				t.Fatalf("event without v 1 and its time: %+v", e)
			}
			ts = append(ts, e.Type)
		}
		return strings.Join(ts, ",")
	}
	for _, step := range []struct {
		e    api.Event
		want string
	}{
		{api.Event{Type: api.EventWorker, Worker: &api.Worker{ID: "w"}}, ""},
		{box(api.BoxRunning), "box"},
		{thread(1, "claude", api.ThreadWorking), "thread"},
		{thread(2, "", api.ThreadWorking), "thread"},
		{api.Event{Type: api.EventSynced}, "synced"},
		{box(api.BoxRunning), ""},                    // nothing changed
		{thread(1, "claude", api.ThreadWorking), ""}, // nothing changed
		{thread(1, "claude", api.ThreadVerifying), "thread"},
		{thread(1, "claude", api.ThreadWaiting), "thread,idle"},
		{thread(2, "", api.ThreadWaiting), "thread"}, // a command isn't an agent
		{api.Event{Type: api.EventAlert, Thread: &api.Thread{Box: "b", N: 1, Agent: "claude", State: api.ThreadWaiting}}, "attention"},
		{thread(1, "claude", api.ThreadExited), "thread"}, // finished comes from the machine
		{api.Event{Type: api.EventFinished, Thread: &api.Thread{Box: "b", N: 1, Agent: "claude"}, Finished: &api.Finished{Verify: api.VerifyNone}}, "finished"},
		{api.Event{Type: api.EventThreadRemoved, ID: "b", N: 2}, "removed"},
		{box(api.BoxAsleep), "box"},
		{api.Event{Type: api.EventSynced}, ""},
		{api.Event{Type: api.EventBoxRemoved, ID: "b"}, "removed"},
		{thread(1, "claude", api.ThreadWaiting), "thread"}, // a new box's terminal: no idle
	} {
		if got := types(tr.Translate(step.e, now)); got != step.want {
			t.Fatalf("%s %+v: got %q, want %q", step.e.Type, step.e, got, step.want)
		}
	}

	es := tr.Translate(api.Event{Type: api.EventAlert, Thread: &api.Thread{Box: "b", N: 3, Agent: "codex", State: api.ThreadExited}}, now)
	b, _ := json.Marshal(es[0])
	if string(b) != `{"v":1,"type":"attention","time":"2026-12-10T12:00:00Z","box":"b","n":3,"agent":"codex","reason":"exited"}` {
		t.Fatalf("attention as JSON: %s", b)
	}
	if line := eventLine(es[0]); !strings.HasSuffix(line, "b/3 codex wants you (exited)") {
		t.Fatalf("line: %q", line)
	}

	fin := func(verify string, attempts int) api.StableEvent {
		es := tr.Translate(api.Event{Type: api.EventFinished, Thread: &api.Thread{Box: "b", N: 3, Agent: "codex", State: api.ThreadWaiting},
			Finished: &api.Finished{Verify: verify, Attempts: attempts}}, now)
		if len(es) != 1 {
			t.Fatalf("finished: %+v", es)
		}
		return es[0]
	}
	b, _ = json.Marshal(fin(api.VerifyPassed, 2))
	if string(b) != `{"v":1,"type":"finished","time":"2026-12-10T12:00:00Z","box":"b","n":3,"agent":"codex","verify":"passed","attempts":2}` {
		t.Fatalf("finished as JSON: %s", b)
	}
	b, _ = json.Marshal(fin(api.VerifyNone, 0))
	if string(b) != `{"v":1,"type":"finished","time":"2026-12-10T12:00:00Z","box":"b","n":3,"agent":"codex","verify":"none","attempts":0}` {
		t.Fatalf("unchecked finished as JSON: %s", b)
	}
	for _, c := range []struct {
		e    api.StableEvent
		want string
	}{
		{fin(api.VerifyPassed, 2), "b/3 codex finished (verify passed, 2 attempts)"},
		{fin(api.VerifyFailed, 1), "b/3 codex finished (verify failed, 1 attempt)"},
		{fin(api.VerifyPassed, 0), "b/3 codex finished (verify passed)"},
		{fin(api.VerifyNone, 0), "b/3 codex finished (nothing to verify)"},
	} {
		if line := eventLine(c.e); !strings.HasSuffix(line, c.want) {
			t.Fatalf("line: %q, want %q", line, c.want)
		}
	}
}

func TestParseNumstat(t *testing.T) {
	files, err := parseNumstat("3\t1\tmain.go\x00-\t-\tlogo.png\x000\t5\tdir/with\ttab.txt\x00")
	if err != nil {
		t.Fatal(err)
	}
	want := []diffFile{{Path: "main.go", Added: 3, Removed: 1}, {Path: "logo.png", Binary: true}, {Path: "dir/with\ttab.txt", Removed: 5}}
	if len(files) != len(want) {
		t.Fatalf("got %+v", files)
	}
	for i := range want {
		if files[i] != want[i] {
			t.Fatalf("file %d: got %+v, want %+v", i, files[i], want[i])
		}
	}
	if files, err := parseNumstat(""); err != nil || files == nil || len(files) != 0 {
		t.Fatalf("no changes: %v %v", files, err)
	}
	if _, err := parseNumstat("x\ty\tz\x00"); err == nil {
		t.Fatal("bad counts parsed")
	}
}

func TestSettingJSON(t *testing.T) {
	b, err := json.Marshal(api.ConfigSettingOf(config.Setting{Path: "size.cpu", Raw: int64(4), Layer: config.Environment, Source: ".hutch/config.toml", Withheld: int64(2)}))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"key":"size.cpu","value":4,"display":"4","layer":"environment","source":".hutch/config.toml","withheld":2}` {
		t.Fatalf("got %s", b)
	}
}

// Usage events: a box's usage on first sight and each login whose totals change,
// from box events and the machine's usage events.
func TestEventTranslatorUsage(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var tr api.EventTranslator
	u := func(login string, req, in, out int64) api.BoxUsage {
		return api.BoxUsage{Login: login, Requests: req, InputTokens: in, OutputTokens: out}
	}
	es := tr.Translate(api.Event{Type: api.EventBox, Box: &api.Box{ID: "b", State: api.BoxRunning, Usage: []api.BoxUsage{u("claude", 1, 10, 2)}}}, now)
	if len(es) != 2 || es[0].Type != "box" || es[1].Type != "usage" || es[1].Login != "claude" || es[1].Requests != 1 {
		t.Fatalf("box with usage: %+v", es)
	}
	if es := tr.Translate(api.Event{Type: api.EventUsage, ID: "b", Usage: []api.BoxUsage{u("claude", 1, 10, 2)}}, now); len(es) != 0 {
		t.Fatalf("unchanged usage: %+v", es)
	}
	es = tr.Translate(api.Event{Type: api.EventUsage, ID: "b", Usage: []api.BoxUsage{u("claude", 3, 40, 9), u("provider/vercel", 1, 5, 1)}}, now)
	if len(es) != 2 || es[0].Requests != 3 || es[1].Login != "provider/vercel" {
		t.Fatalf("changed usage: %+v", es)
	}
	b, _ := json.Marshal(es[0])
	if string(b) != `{"v":1,"type":"usage","time":"2026-12-10T12:00:00Z","box":"b","login":"claude","requests":3,"input_tokens":40,"output_tokens":9}` {
		t.Fatalf("usage as JSON: %s", b)
	}
	if line := eventLine(es[0]); !strings.HasSuffix(line, "b used claude: 3 requests, 40 in / 9 out tokens") {
		t.Fatalf("line: %q", line)
	}
}
