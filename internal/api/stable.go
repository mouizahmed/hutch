package api

import (
	"fmt"
	"strings"
	"time"
)

// StableEvent is one line of hutch events --json, version 1, and the body of
// a webhook delivery.
type StableEvent struct {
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

// EventTranslator turns the machine's state diffs into stable events: it
// remembers each box's and terminal's last state, to report only changes and
// to tell when an agent went idle.
type EventTranslator struct {
	boxes   map[string]string // box -> state
	threads map[string]Thread
	usage   map[string]BoxUsage // box/login -> as last reported
	synced  bool
}

// usage is a usage event for each of a box's logins whose totals changed.
func (tr *EventTranslator) usageEvents(box string, us []BoxUsage, at string) []StableEvent {
	var out []StableEvent
	for _, u := range us {
		k := box + "/" + u.Login
		if prev, ok := tr.usage[k]; ok && prev.Requests == u.Requests && prev.Errors == u.Errors &&
			prev.InputTokens == u.InputTokens && prev.OutputTokens == u.OutputTokens {
			continue
		}
		tr.usage[k] = u
		out = append(out, StableEvent{V: 1, Type: "usage", Time: at, Box: box, Login: u.Login, Requests: u.Requests,
			Errors: u.Errors, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens})
	}
	return out
}

// Translate is the stable events for one of the machine's events.
func (tr *EventTranslator) Translate(e Event, now time.Time) []StableEvent {
	if tr.boxes == nil {
		tr.boxes, tr.threads, tr.usage = map[string]string{}, map[string]Thread{}, map[string]BoxUsage{}
	}
	at := now.UTC().Format(time.RFC3339)
	ev := func(typ, box string) StableEvent { return StableEvent{V: 1, Type: typ, Time: at, Box: box} }
	key := func(box string, n int) string { return fmt.Sprintf("%s/%d", box, n) }
	switch e.Type {
	case EventSynced:
		if tr.synced {
			return nil // a reconnect's resend
		}
		tr.synced = true
		return []StableEvent{ev("synced", "")}
	case EventBox:
		if e.Box == nil {
			return nil
		}
		b := *e.Box
		var events []StableEvent
		if prev, ok := tr.boxes[b.ID]; !ok || prev != string(b.State) {
			tr.boxes[b.ID] = string(b.State)
			out := ev("box", b.ID)
			out.State, out.Machine = string(b.State), b.Machine
			events = append(events, out)
		}
		return append(events, tr.usageEvents(b.ID, b.Usage, at)...)
	case EventUsage:
		return tr.usageEvents(e.ID, e.Usage, at)
	case EventBoxRemoved:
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
		return []StableEvent{ev("removed", e.ID)}
	case EventThread:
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
		events := []StableEvent{out}
		was := prev.State == ThreadWorking || prev.State == ThreadVerifying
		if had && t.Agent != "" && was && t.State == ThreadWaiting {
			i := ev("idle", t.Box)
			i.N, i.Agent = t.N, t.Agent
			events = append(events, i)
		}
		return events
	case EventThreadRemoved:
		delete(tr.threads, key(e.ID, e.N))
		out := ev("removed", e.ID)
		out.N = e.N
		return []StableEvent{out}
	case EventAlert:
		if e.Thread == nil {
			return nil
		}
		out := ev("attention", e.Thread.Box)
		out.N, out.Agent, out.Reason = e.Thread.N, e.Thread.Agent, "waiting"
		if e.Thread.State == ThreadExited {
			out.Reason = "exited"
		}
		return []StableEvent{out}
	case EventFinished:
		if e.Thread == nil || e.Finished == nil {
			return nil
		}
		out := ev("finished", e.Thread.Box)
		attempts := e.Finished.Attempts
		out.N, out.Agent, out.Verify, out.Attempts = e.Thread.N, e.Thread.Agent, e.Finished.Verify, &attempts
		return []StableEvent{out}
	case EventWorker, EventWorkerRemoved, EventOperation, EventUpgrade, EventMachineThreshold:
		// Machines, operations and upgrades aren't part of the stable stream; --raw has them.
	}
	return nil
}
