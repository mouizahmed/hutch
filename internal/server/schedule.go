package server

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/cron"
)

// Scheduled tasks: schedules.<name> in the user config names a cron expression,
// an environment, an agent and a prompt. At each tick the lead starts an environment box
// with that agent and prompt, as POST /v1/boxes does; the verify loop and
// notifications then treat it as any other task.
//
// When a schedule's next tick is due is kept in memory only, worked out from
// when the lead first saw the schedule. Ticks missed while hutchd was down, or
// while this machine didn't lead, are skipped rather than replayed.

// scheduleCheck is how often the lead looks for due ticks.
const scheduleCheck = 10 * time.Second

// scheduleTask is one schedules.<name> entry.
type scheduleTask struct {
	Name, Cron, Environment, Agent, Prompt string
	sched                                  *cron.Schedule
}

// scheduleTasks reads the scheduled tasks from the config. One that is missing
// its cron, environment or prompt is left out, with a reason.
func scheduleTasks(cfg *config.Config) (tasks []scheduleTask, problems []string) {
	for name, st := range cfg.Named("schedules.*.cron") {
		t := scheduleTask{Name: name, Cron: st.Value.(string),
			Environment: strings.TrimSpace(cfg.String("schedules." + name + ".environment")),
			Agent:       strings.TrimSpace(cfg.String("schedules." + name + ".agent")),
			Prompt:      cfg.String("schedules." + name + ".prompt")}
		var missing []string
		if t.Environment == "" {
			missing = append(missing, "environment")
		}
		if strings.TrimSpace(t.Prompt) == "" {
			missing = append(missing, "prompt")
		}
		if len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("schedules.%s has no %s", name, strings.Join(missing, " or ")))
			continue
		}
		sc, err := cron.Parse(t.Cron)
		if err != nil {
			problems = append(problems, fmt.Sprintf("schedules.%s.cron: %v", name, err))
			continue
		}
		t.sched = sc
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name < tasks[j].Name })
	sort.Strings(problems)
	return tasks, problems
}

// scheduler tracks each scheduled task's next tick.
type scheduler struct {
	next map[string]time.Time
	cron map[string]string // the expression next was worked out from
	// warned holds the config problems already logged, so each is logged once.
	warned map[string]bool
}

func newScheduler() *scheduler {
	return &scheduler{next: map[string]time.Time{}, cron: map[string]string{}, warned: map[string]bool{}}
}

// scheduleGrace is how late the lead may notice a tick and still fire it; a
// tick noticed later (the machine slept, hutchd stalled) is skipped.
const scheduleGrace = time.Minute

// due returns the tasks whose tick has come by now, each once with the tick it
// is for, and moves each one's next tick past now. A task seen for the first
// time, or whose cron changed, starts counting from now, so it never fires for
// a tick before it was seen. A tick more than scheduleGrace old is skipped,
// and ticks in between aren't replayed.
func (sc *scheduler) due(now time.Time, tasks []scheduleTask) (fire []scheduleTask, ticks []time.Time) {
	seen := map[string]bool{}
	for _, t := range tasks {
		seen[t.Name] = true
		next, ok := sc.next[t.Name]
		if !ok || sc.cron[t.Name] != t.Cron {
			sc.next[t.Name], sc.cron[t.Name] = t.sched.Next(now), t.Cron
			continue
		}
		if next.IsZero() || now.Before(next) {
			continue
		}
		if now.Sub(next) <= scheduleGrace {
			fire, ticks = append(fire, t), append(ticks, next)
		}
		sc.next[t.Name] = t.sched.Next(now)
	}
	for name := range sc.next {
		if !seen[name] {
			delete(sc.next, name)
			delete(sc.cron, name)
		}
	}
	return fire, ticks
}

// scheduleLoop starts scheduled tasks' boxes at their ticks, while this machine
// leads.
func (s *Server) scheduleLoop(ctx context.Context) {
	sc := newScheduler()
	for {
		s.scheduleTick(ctx, sc, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(scheduleCheck):
		}
	}
}

// scheduleTick fires the tasks due at now.
func (s *Server) scheduleTick(ctx context.Context, sc *scheduler, now time.Time) {
	cfg, err := s.settings()
	if err != nil {
		return
	}
	tasks, problems := scheduleTasks(cfg)
	for _, p := range problems {
		if !sc.warned[p] {
			sc.warned[p] = true
			log.Printf("schedule: %s; it doesn't run", p)
		}
	}
	// A machine that no longer leads starts nothing; it keeps counting, so it
	// doesn't fire missed ticks if it leads again.
	fire, ticks := sc.due(now, tasks)
	if s.superseded.Load() != nil {
		return
	}
	for i, t := range fire {
		go s.startScheduled(ctx, t, ticks[i])
	}
}

// scheduleToken is who a scheduled task's box is created as: the lead itself,
// with every box in reach, as hutch new is.
var scheduleToken = &api.APIToken{Name: "hutch schedule", Scopes: []string{"admin"}}

// scheduledBoxID names a task's box after the task and its tick, like
// nightly-1211-0200.
func scheduledBoxID(name string, tick time.Time) string {
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if slug == "" {
		slug = "schedule"
	}
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	return slug + "-" + tick.Format("0102-1504")
}

// startScheduled starts one task's box and agent, as POST /v1/boxes with a
// thread does.
func (s *Server) startScheduled(ctx context.Context, t scheduleTask, tick time.Time) {
	id := scheduledBoxID(t.Name, tick)
	log.Printf("schedule %s: tick %s, starting %s in %s", t.Name, tick.Format(time.RFC3339), id, t.Environment)
	req := createBoxHTTPRequest{ID: id, Environment: t.Environment, Thread: &createThreadOpts{Agent: t.Agent, Prompt: t.Prompt}}
	resp, _, _, err := s.createBoxIdempotent(ctx, scheduleToken, "", req)
	if err == nil && resp.ThreadError != "" {
		err = fmt.Errorf("box %s started, but its agent didn't: %s", id, resp.ThreadError)
	}
	if err != nil {
		msg := fmt.Sprintf("schedules.%s (%s) couldn't start a box in %s: %v", t.Name, t.Cron, t.Environment, err)
		log.Printf("schedule %s: %v", t.Name, err)
		s.store.event(id, "schedule_failed", msg)
		s.notify("schedule_failed", id, "Scheduled task didn't start", msg)
		return
	}
	msg := fmt.Sprintf("started by schedules.%s (%s)", t.Name, t.Cron)
	if th := resp.Thread; th != nil {
		msg += fmt.Sprintf(": %s in %s/%d", th.Agent, resp.ID, th.N)
	}
	s.store.event(resp.ID, "scheduled", msg)
}
