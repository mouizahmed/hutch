package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
			var tr api.EventTranslator
			return watchEvents(ctx, sess, func(e api.Event) error {
				for _, se := range tr.Translate(e, time.Now()) {
					var err error
					if asJSON {
						err = enc.Encode(se)
					} else {
						_, err = fmt.Println(eventLine(se))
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

// eventLine is the event for a person to read.
func eventLine(e api.StableEvent) string {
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
