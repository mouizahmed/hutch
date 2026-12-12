package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

func eventsCommand() *cobra.Command {
	var asJSON, raw bool
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Follow boxes and agents as they change",
		Long: `Follow boxes and agents as they change: first every box and terminal as it is
now, then each change as it happens, until interrupted.

--json prints a stable stream for scripts: one JSON object per line, with "v": 1,
"type", "time" (RFC 3339) and, except for synced, "box". Fields may be added;
existing ones keep their meaning while "v" is 1.

The types: box, a box appeared or changed state ("state", "machine"); thread, a
terminal appeared or changed state ("n", "agent", empty for a command, "title",
and "state": working, verifying, waiting or exited); idle, an agent finished its
turn and waits for you ("n", "agent"); finished, an agent's task ended, from the
machine: it ended a turn and the verify loop, if it checked the turn, settled, or
it exited ("n", "agent", "verify": passed, failed, pending when CI was still
running at verify.ci_timeout, or none when nothing was checked, and "attempts",
how many times the checks ran); attention, an agent wants you: it rang the bell, a verify round ended, or it
exited while nobody was looking ("n", "agent", and "reason": waiting or exited);
usage, a box's model requests through the keys proxy came to new totals for one
login ("login", "requests", "errors", "input_tokens", "output_tokens"; at most
every 10 seconds per box); removed, a box was removed, or with "n" one of its
terminals; synced, the current state has been sent and changes follow.

--raw prints the machine's own stream, whole box, thread and worker objects,
for tools that mirror its state.`,
		GroupID: "boxes",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			enc := json.NewEncoder(os.Stdout)
			if raw {
				return watchEvents(ctx, sess, func(e api.Event) error { return enc.Encode(e) })
			}
			var tr eventTranslator
			return watchEvents(ctx, sess, func(e api.Event) error {
				for _, se := range tr.translate(e, time.Now()) {
					var err error
					if asJSON {
						err = enc.Encode(se)
					} else {
						_, err = fmt.Println(se.line())
					}
					if err != nil {
						return err
					}
				}
				return nil
			})
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "a stable JSON line per event, for scripts")
	cmd.Flags().BoolVar(&raw, "raw", false, "the machine's stream of whole box, thread and worker objects")
	cmd.MarkFlagsMutuallyExclusive("json", "raw")
	return cmd
}

// stableEvent is one line of hutch events --json, version 1.
type stableEvent struct {
	V       int    `json:"v"`
	Type    string `json:"type"`
	Time    string `json:"time"`
	Box     string `json:"box,omitempty"`
	State   string `json:"state,omitempty"`
	Machine string `json:"machine,omitempty"`
	N       int    `json:"n,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Title   string `json:"title,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// A finished event's: how verify went, and how many times the checks ran.
	Verify   string `json:"verify,omitempty"`
	Attempts *int   `json:"attempts,omitempty"`
	// A usage event's: one login's totals from the box.
	Login        string `json:"login,omitempty"`
	Requests     int64  `json:"requests,omitempty"`
	Errors       int64  `json:"errors,omitempty"`
	InputTokens  int64  `json:"input_tokens,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
}

// line is the event for a person to read.
func (e stableEvent) line() string {
	t := e.Time
	if ts, err := time.Parse(time.RFC3339, e.Time); err == nil {
		t = ts.Local().Format("15:04:05")
	}
	what := e.Box
	if e.N > 0 {
		what = fmt.Sprintf("%s/%d", e.Box, e.N)
	}
	who := e.Agent
	if who == "" && e.N > 0 {
		who = "command"
	}
	switch e.Type {
	case "synced":
		return t + "  (up to date; changes follow)"
	case "box":
		on := ""
		if e.Machine != "" {
			on = " on " + e.Machine
		}
		return fmt.Sprintf("%s  %s %s%s", t, what, e.State, on)
	case "thread":
		state := e.State
		if state == "" {
			state = "(box asleep)"
		}
		return fmt.Sprintf("%s  %s %s %s", t, what, who, state)
	case "attention":
		return fmt.Sprintf("%s  %s %s wants you (%s)", t, what, who, e.Reason)
	case "finished":
		how := "nothing to verify"
		if e.Verify != api.VerifyNone {
			how = "verify " + e.Verify
			if e.Attempts != nil && *e.Attempts > 0 {
				how += ", " + plural(fmt.Sprint(*e.Attempts), "attempt")
			}
		}
		return fmt.Sprintf("%s  %s %s finished (%s)", t, what, who, how)
	case "usage":
		return fmt.Sprintf("%s  %s used %s: %s, %d in / %d out tokens", t, what, e.Login,
			plural(fmt.Sprint(e.Requests), "request"), e.InputTokens, e.OutputTokens)
	}
	return fmt.Sprintf("%s  %s %s %s", t, what, who, e.Type)
}

// eventTranslator turns the machine's state diffs into stable events: it
// remembers each box's and terminal's last state, to report only changes and
// to tell when an agent went idle.
type eventTranslator struct {
	boxes   map[string]string // box -> state
	threads map[string]api.Thread
	usage   map[string]api.BoxUsage // box/login -> as last reported
	synced  bool
}

// usage is a usage event for each of a box's logins whose totals changed.
func (tr *eventTranslator) usageEvents(box string, us []api.BoxUsage, at string) []stableEvent {
	var out []stableEvent
	for _, u := range us {
		k := box + "/" + u.Login
		if prev, ok := tr.usage[k]; ok && prev.Requests == u.Requests && prev.Errors == u.Errors &&
			prev.InputTokens == u.InputTokens && prev.OutputTokens == u.OutputTokens {
			continue
		}
		tr.usage[k] = u
		out = append(out, stableEvent{V: 1, Type: "usage", Time: at, Box: box, Login: u.Login, Requests: u.Requests,
			Errors: u.Errors, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens})
	}
	return out
}

func (tr *eventTranslator) translate(e api.Event, now time.Time) []stableEvent {
	if tr.boxes == nil {
		tr.boxes, tr.threads, tr.usage = map[string]string{}, map[string]api.Thread{}, map[string]api.BoxUsage{}
	}
	at := now.UTC().Format(time.RFC3339)
	ev := func(typ, box string) stableEvent { return stableEvent{V: 1, Type: typ, Time: at, Box: box} }
	key := func(box string, n int) string { return fmt.Sprintf("%s/%d", box, n) }
	switch e.Type {
	case api.EventSynced:
		if tr.synced {
			return nil // a reconnect's resend
		}
		tr.synced = true
		return []stableEvent{ev("synced", "")}
	case api.EventBox:
		if e.Box == nil {
			return nil
		}
		b := *e.Box
		var events []stableEvent
		if prev, ok := tr.boxes[b.ID]; !ok || prev != string(b.State) {
			tr.boxes[b.ID] = string(b.State)
			out := ev("box", b.ID)
			out.State, out.Machine = string(b.State), b.Machine
			events = append(events, out)
		}
		return append(events, tr.usageEvents(b.ID, b.Usage, at)...)
	case api.EventUsage:
		return tr.usageEvents(e.ID, e.Usage, at)
	case api.EventBoxRemoved:
		delete(tr.boxes, e.ID)
		for k := range tr.usage {
			if strings.HasPrefix(k, e.ID+"/") {
				delete(tr.usage, k)
			}
		}
		for k, t := range tr.threads {
			if t.Box == e.ID {
				delete(tr.threads, k)
			}
		}
		return []stableEvent{ev("removed", e.ID)}
	case api.EventThread:
		if e.Thread == nil {
			return nil
		}
		t := *e.Thread
		prev, had := tr.threads[key(t.Box, t.N)]
		tr.threads[key(t.Box, t.N)] = t
		if had && prev.State == t.State {
			return nil
		}
		out := ev("thread", t.Box)
		out.N, out.Agent, out.Title, out.State = t.N, t.Agent, t.Title, string(t.State)
		events := []stableEvent{out}
		was := prev.State == api.ThreadWorking || prev.State == api.ThreadVerifying
		if had && t.Agent != "" && was && t.State == api.ThreadWaiting {
			i := ev("idle", t.Box)
			i.N, i.Agent = t.N, t.Agent
			events = append(events, i)
		}
		return events
	case api.EventThreadRemoved:
		delete(tr.threads, key(e.ID, e.N))
		out := ev("removed", e.ID)
		out.N = e.N
		return []stableEvent{out}
	case api.EventAlert:
		if e.Thread == nil {
			return nil
		}
		out := ev("attention", e.Thread.Box)
		out.N, out.Agent, out.Reason = e.Thread.N, e.Thread.Agent, "waiting"
		if e.Thread.State == api.ThreadExited {
			out.Reason = "exited"
		}
		return []stableEvent{out}
	case api.EventFinished:
		if e.Thread == nil || e.Finished == nil {
			return nil
		}
		out := ev("finished", e.Thread.Box)
		attempts := e.Finished.Attempts
		out.N, out.Agent, out.Verify, out.Attempts = e.Thread.N, e.Thread.Agent, e.Finished.Verify, &attempts
		return []stableEvent{out}
	case api.EventWorker, api.EventWorkerRemoved, api.EventOperation:
		// Machines and operations aren't part of the stable stream; --raw has them.
	}
	return nil
}

// watchEvents calls f with each event from the machine until the stream ends.
func watchEvents(ctx context.Context, sess *yamux.Session, f func(api.Event) error) error {
	conn, err := rpc.OpenStream(ctx, sess, api.Events, struct{}{})
	if err != nil {
		return err
	}
	defer conn.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()
	for {
		var e struct {
			api.Event
			Error string `json:"error"`
		}
		if err := wire.Read(conn, &e); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if e.Type == rpc.FrameError {
			return errors.New(e.Error)
		}
		if err := f(e.Event); err != nil {
			return err
		}
	}
}
