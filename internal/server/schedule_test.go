package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/cron"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func clock(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.UTC)
	if err != nil {
		panic(err)
	}
	return t
}

func scheduleConfig(t *testing.T, text string) *config.Config {
	t.Helper()
	d, err := config.Parse(config.User, "user", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return config.New(d)
}

func TestScheduleTasksFromConfig(t *testing.T) {
	tasks, problems := scheduleTasks(scheduleConfig(t, `
[schedules.nightly]
cron = "0 2 * * *"
environment = "github.com/me/app"
agent = "codex"
prompt = "bump the dependencies"

[schedules.broken]
cron = "@hourly"
environment = "github.com/me/app"
`))
	if len(tasks) != 1 || tasks[0].Name != "nightly" || tasks[0].Environment != "github.com/me/app" || tasks[0].Agent != "codex" || tasks[0].Prompt != "bump the dependencies" {
		t.Fatalf("tasks = %+v", tasks)
	}
	if len(problems) != 1 || problems[0] != "schedules.broken has no prompt" {
		t.Fatalf("problems = %q", problems)
	}
}

func everyFive(t *testing.T) []scheduleTask {
	tasks, _ := scheduleTasks(scheduleConfig(t, `
[schedules.often]
cron = "*/5 * * * *"
environment = "p"
prompt = "go"
`))
	return tasks
}

// A task every five minutes fires once at each tick, whenever in the check
// interval the lead notices it.
func TestScheduleFiresEachTick(t *testing.T) {
	tasks := everyFive(t)
	sc := newScheduler()
	var got []string
	for now := clock("2026-12-11 10:02:00"); now.Before(clock("2026-12-11 10:21:00")); now = now.Add(scheduleCheck) {
		_, ticks := sc.due(now, tasks)
		for _, tick := range ticks {
			got = append(got, tick.Format("15:04")+"@"+now.Format("15:04:05"))
		}
	}
	want := []string{"10:05@10:05:00", "10:10@10:10:00", "10:15@10:15:00", "10:20@10:20:00"}
	if !slices.Equal(got, want) {
		t.Fatalf("fired %q, want %q", got, want)
	}
}

// Ticks missed while the lead is down aren't replayed: a lead that starts
// again counts from then, and a lead that stalled past a tick skips it, not
// firing once per tick it missed.
func TestScheduleSkipsMissedTicks(t *testing.T) {
	tasks := everyFive(t)

	sc := newScheduler()
	sc.due(clock("2026-12-11 10:02:00"), tasks)
	if fire, _ := sc.due(clock("2026-12-11 10:05:00"), tasks); len(fire) != 1 {
		t.Fatalf("10:05 fired %d", len(fire))
	}
	// Restarted at 13:47: a new scheduler, as hutchd starts with.
	sc = newScheduler()
	for _, now := range []string{"2026-12-11 13:47:00", "2026-12-11 13:47:10", "2026-12-11 13:49:50"} {
		if fire, _ := sc.due(clock(now), tasks); len(fire) != 0 {
			t.Fatalf("restarted lead fired %d at %s", len(fire), now)
		}
	}
	if _, ticks := sc.due(clock("2026-12-11 13:50:00"), tasks); len(ticks) != 1 || !ticks[0].Equal(clock("2026-12-11 13:50:00")) {
		t.Fatalf("13:50 ticks = %v", ticks)
	}
	// Stalled from 13:50 until 15:12:30: the old tick is skipped and the next
	// counts from now.
	if fire, _ := sc.due(clock("2026-12-11 15:12:30"), tasks); len(fire) != 0 {
		t.Fatalf("stalled lead fired %d", len(fire))
	}
	if _, ticks := sc.due(clock("2026-12-11 15:15:05"), tasks); len(ticks) != 1 || !ticks[0].Equal(clock("2026-12-11 15:15:00")) {
		t.Fatalf("15:15 ticks = %v", ticks)
	}
}

// A changed cron counts from when it changed; a removed schedule is forgotten.
func TestScheduleConfigChanges(t *testing.T) {
	tasks := everyFive(t)
	sc := newScheduler()
	sc.due(clock("2026-12-11 10:02:00"), tasks)
	tasks[0].Cron, tasks[0].sched = "0 * * * *", mustCron(t, "0 * * * *")
	if fire, _ := sc.due(clock("2026-12-11 10:05:00"), tasks); len(fire) != 0 {
		t.Fatalf("changed cron fired at its old tick")
	}
	if fire, _ := sc.due(clock("2026-12-11 11:00:00"), tasks); len(fire) != 1 {
		t.Fatalf("changed cron didn't fire at its new tick")
	}
	sc.due(clock("2026-12-11 11:00:10"), nil)
	if len(sc.next) != 0 {
		t.Fatalf("removed schedule kept: %v", sc.next)
	}
}

func mustCron(t *testing.T, expr string) *cron.Schedule {
	t.Helper()
	tasks, problems := scheduleTasks(scheduleConfig(t, "[schedules.x]\ncron = \""+expr+"\"\nenvironment = \"p\"\nprompt = \"go\"\n"))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	return tasks[0].sched
}

func TestScheduledBoxID(t *testing.T) {
	tick := clock("2026-12-11 02:00:00")
	for name, want := range map[string]string{
		"nightly":               "nightly-1211-0200",
		"Deps_Bump":             "deps-bump-1211-0200",
		"__":                    "schedule-1211-0200",
		strings.Repeat("a", 60): strings.Repeat("a", 40) + "-1211-0200",
	} {
		if got := scheduledBoxID(name, tick); got != want {
			t.Errorf("scheduledBoxID(%q) = %q, want %q", name, got, want)
		}
	}
}

// At each tick the lead starts an environment box with the task's agent and prompt,
// through the same code as POST /v1/boxes, and records why it started.
func TestScheduleStartsBoxAtEachTick(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const environment = "github.com/me/app"
	var (
		mu    sync.Mutex
		forks []api.ForkParams
		ops   []api.ThreadOpParams
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Class: "c1", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forks = append(forks, p)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: "base", VCPUs: 2, MemMiB: 2048, Created: time.Now().UTC()}, nil
		},
		api.BoxExec: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return rpc.ExitCode(0), nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			ops = append(ops, p)
			mu.Unlock()
			return &guestproto.ThreadStatus{N: 1}, nil
		},
	}, rpc.Streams{})
	if _, err := s.store.addTestEnvironment(environment, "app"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{Environment: environment, Version: 1, Commits: map[string]string{api.RootPath: "abc"}, Box: "tpl", VCPUs: 2, MemMiB: 2048, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "tpl", Worker: "w1", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplateBuild(environment, 1, "c1", "tpl"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putConfig("user", 0, `version = 1
[schedules.often]
cron = "*/5 * * * *"
environment = "`+environment+`"
agent = "codex"
prompt = "hunt flaky tests"
`); err != nil {
		t.Fatal(err)
	}

	sc := newScheduler()
	for _, now := range []string{"10:02:00", "10:05:00", "10:05:10", "10:10:00"} {
		s.scheduleTick(t.Context(), sc, clock("2026-12-11 "+now))
	}
	want := []string{"often-1211-1005", "often-1211-1010"}
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		n := len(ops)
		mu.Unlock()
		if n >= len(want) || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	var forked []string
	for _, p := range forks {
		forked = append(forked, p.ID)
		if p.Store == nil || p.Store.Environment != environment {
			t.Errorf("fork %s store = %+v, want environment %s", p.ID, p.Store, environment)
		}
	}
	slices.Sort(forked)
	if !slices.Equal(forked, want) {
		t.Fatalf("forked %q, want %q", forked, want)
	}
	if len(ops) != 2 {
		t.Fatalf("thread ops = %+v", ops)
	}
	for _, op := range ops {
		if op.Op.Op != "new" || op.Op.Agent != "codex" || op.Op.Prompt != "hunt flaky tests" {
			t.Errorf("thread op = %+v", op)
		}
	}
	for _, id := range want {
		b, err := s.store.box(id)
		if err != nil || b.Environment != environment {
			t.Errorf("box %s = %+v, %v", id, b, err)
		}
		waitEvent(t, s, id, "scheduled", "started by schedules.often (*/5 * * * *): codex in "+id+"/1")
	}
}

// A tick that can't start its box notifies, once, with why.
func TestScheduleFailureNotifies(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "notified")
	if _, _, err := s.store.putConfig("user", 0, `version = 1
notify.command = 'echo "$HUTCH_EVENT $HUTCH_BOX $HUTCH_MESSAGE" >> `+out+`'
[schedules.nightly]
cron = "0 2 * * *"
environment = "github.com/me/none"
prompt = "bump"
`); err != nil {
		t.Fatal(err)
	}
	sc := newScheduler()
	s.scheduleTick(t.Context(), sc, clock("2026-12-11 01:59:55"))
	s.scheduleTick(t.Context(), sc, clock("2026-12-11 02:00:05"))
	waitEvent(t, s, "nightly-1211-0200", "schedule_failed", "schedules.nightly (0 2 * * *) couldn't start a box in github.com/me/none")
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(out)
		if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(b) > 0 {
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "schedule_failed nightly-1211-0200 schedules.nightly") {
				t.Fatalf("notified %q", b)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no notification")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A machine another lead replaced starts nothing.
func TestScheduleNotWhenSuperseded(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putConfig("user", 0, `version = 1
[schedules.nightly]
cron = "0 2 * * *"
environment = "github.com/me/none"
prompt = "bump"
`); err != nil {
		t.Fatal(err)
	}
	s.superseded.Store(&link.Record{Term: 9})
	sc := newScheduler()
	s.scheduleTick(t.Context(), sc, clock("2026-12-11 01:59:55"))
	s.scheduleTick(t.Context(), sc, clock("2026-12-11 02:00:05"))
	time.Sleep(200 * time.Millisecond)
	if evs := eventsOf(t, s, "nightly-1211-0200"); len(evs) != 0 {
		t.Fatalf("superseded lead started a task: %+v", evs)
	}
}

type boxEvent struct{ Kind, Message string }

// eventsOf reads a box's entries in the events log.
func eventsOf(t *testing.T, s *Server, box string) []boxEvent {
	t.Helper()
	rows, err := s.store.readDB.Query(`SELECT kind, message FROM events WHERE box_id = ? ORDER BY id`, box)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []boxEvent
	for rows.Next() {
		var e boxEvent
		if err := rows.Scan(&e.Kind, &e.Message); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func waitEvent(t *testing.T, s *Server, box, kind, prefix string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, e := range eventsOf(t, s, box) {
			if e.Kind == kind && strings.HasPrefix(e.Message, prefix) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: no %s event starting %q in %+v", box, kind, prefix, eventsOf(t, s, box))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
