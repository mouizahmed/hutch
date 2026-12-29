package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// callOperation is v1Operation for what has no route that follows its operation: creates and the machine's gc.
func callOperation(ctx context.Context, sess *yamux.Session, method string, params, result any, stdout, stderr io.Writer) error {
	var id string
	err := rpc.CallFollow(ctx, sess, method, params, result, stdout, stderr, func(op string) { id = op })
	if err != nil && ctx.Err() != nil && id != "" {
		switch method {
		case api.BoxBoot, api.BoxFork, api.BoxNewBatch:
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			err := v1Do(c, sess, http.MethodPost, v1Path("operations", id, "give-up"), nil, nil)
			if err == nil && method == api.BoxNewBatch {
				return fmt.Errorf("canceled the queued create; the boxes already made are kept (hutch ls)")
			}
			if err == nil {
				return fmt.Errorf("canceled the queued create")
			}
			if rpc.KindOf(err) != rpc.Conflict {
				return fmt.Errorf("could not give up the create: %w\n  hutch operations %s", err, id)
			}
		}
		return fmt.Errorf("stopped following; the operation keeps running\n  hutch operations %s", id)
	}
	if err != nil && id != "" && method == api.BoxBoot {
		return createError{id, err}
	}
	return err
}

const detachHelp = "print the operation's ID and don't wait for it"

// printStarted is all a --detach command prints: the ID alone on stdout, for a script.
func printStarted(id string) {
	fmt.Println(id)
	fmt.Fprintf(os.Stderr, "follow it: hutch operations %s --log\n", id)
}

func v1Start(ctx context.Context, sess *yamux.Session, path string, in any) error {
	id, err := client.V1(sess).Start(ctx, path, in)
	if err != nil {
		return v1Error(err)
	}
	printStarted(id)
	return nil
}

func startBoxes(ctx context.Context, sess *yamux.Session, p api.BoxBatchParams) error {
	p.Detach = true
	var started api.OperationStarted
	if err := rpc.Call(ctx, sess, api.BoxNewBatch, p, &started); err != nil {
		return err
	}
	printStarted(started.Operation)
	return nil
}

// createError is how a create failed, with its operation, which has the name
// hutchd gave a box given none.
type createError struct {
	op string
	error
}

func (e createError) Unwrap() error { return e.error }

// createdName is the name of the box a create that failed with err was making:
// name if one was typed, else the one its operation records, or "".
func createdName(ctx context.Context, sess *yamux.Session, name string, err error) string {
	var failed createError
	if name != "" || !errors.As(err, &failed) {
		return name
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var op api.Operation
	_ = v1Do(c, sess, http.MethodGet, v1Path("operations", failed.op), nil, &op)
	return op.Box
}

// callOperation for work nobody wants once its caller has gone, such as a throwaway box.
func callOperationOrCancel(ctx context.Context, sess *yamux.Session, method string, params, result any, stdout, stderr io.Writer) error {
	var id string
	err := rpc.CallFollow(ctx, sess, method, params, result, stdout, stderr, func(op string) { id = op })
	if err != nil && ctx.Err() != nil && id != "" {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = v1Do(c, sess, http.MethodPost, v1Path("operations", id, "cancel"), nil, nil)
	}
	if err != nil && id != "" {
		return createError{id, err}
	}
	return err
}

func operationsCommand() *cobra.Command {
	var all, asJSON, output bool
	var environment string
	cmd := &cobra.Command{
		Use:   "operations [id]",
		Short: "List the box operations hutchd is running, or show one",
		Long: `List the long operations hutchd is running: moves, resizes, template builds and
new boxes. They run on hutchd, not on your terminal: Ctrl-C stops following one,
and cancels only a new box that still waits for room. hutchd stopping waits for
them. --all adds the ended ones still
kept: 24 hours of them. --env lists the last 20 setups, builds, publishes and
doctor runs of an environment's template, however old. With an operation's ID,
show it, or with --log what it printed.`,
		GroupID: "boxes",
		Args:    cobra.MaximumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if len(args) == 1 {
				if output {
					// How it ended is in the operation, printed below.
					if _, err := client.V1(sess).FollowOperation(ctx, args[0], printOutput(os.Stdout)); ctx.Err() != nil {
						return v1Error(err)
					}
				}
				var op api.Operation
				if err := v1Do(ctx, sess, http.MethodGet, v1Path("operations", args[0]), nil, &op); err != nil {
					return err
				}
				if asJSON {
					return printJSON(op)
				}
				printOperation(op)
				return nil
			}
			path := "/v1/operations"
			if all {
				path += "?all=true"
			}
			if environment != "" {
				e, err := environmentFor(ctx, sess, environment)
				if err != nil {
					return err
				}
				path = "/v1/operations?all=true&environment=" + url.QueryEscape(e.ID)
			}
			var ops []api.Operation
			if err := v1Do(ctx, sess, http.MethodGet, path, nil, &ops); err != nil {
				return err
			}
			if asJSON {
				return printJSON(ops)
			}
			if len(ops) == 0 {
				fmt.Println(map[bool]string{false: "No operations running.", true: "No operations kept."}[all || environment != ""])
				return nil
			}
			return writeTable("ID\tKIND\tBOX\tSTATE\tSTARTED", func(tw io.Writer) {
				for _, op := range ops {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", op.ID, op.Kind, op.Box, cmp.Or(op.Waiting, op.Progress, string(op.State)), ago(op.Started))
				}
			})
		}),
	}
	cmd.Flags().BoolVar(&all, "all", false, "include the ended ones still kept")
	cmd.Flags().StringVar(&environment, "env", "", "list the history of an environment's template, by ID or slug")
	cmd.Flags().BoolVar(&output, "log", false, "with an ID, print its output first, following it while it runs")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	cmd.AddCommand(&cobra.Command{
		Use:   "cancel <id>",
		Short: "Cancel a running operation",
		Long: `Cancel a running operation through its own cancel path, as hutchd's stop does
for those still running after five minutes: a move gives its box back to where
it was.`,
		Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var op api.Operation
			if err := v1Do(ctx, sess, http.MethodPost, v1Path("operations", args[0], "cancel"), nil, &op); err != nil {
				return err
			}
			printOperation(op)
			return nil
		}),
	})
	return cmd
}

func operationSubject(op api.Operation) string {
	if op.Box == "" {
		return op.Kind
	}
	return op.Kind + " " + op.Box
}

func printOperation(op api.Operation) {
	fmt.Printf("%s  %s, %s", op.ID, operationSubject(op), op.State)
	if op.Ended != nil {
		fmt.Printf(" after %s", op.Ended.Sub(op.Started).Round(time.Second))
	} else {
		fmt.Printf(" for %s", time.Since(op.Started).Round(time.Second))
	}
	fmt.Println()
	if op.Progress != "" {
		fmt.Println(op.Progress)
	}
	if op.Waiting != "" {
		fmt.Println(op.Waiting)
	}
	if op.Error != "" {
		fmt.Println(op.Error)
	}
	if len(op.Result) > 0 {
		fmt.Println(strings.TrimSpace(string(op.Result)))
	}
}

func waitForOperations(ctx context.Context, sess *yamux.Session) error {
	seen := map[string]api.Operation{}
	for {
		var ops []api.Operation
		if err := v1Do(ctx, sess, http.MethodGet, "/v1/operations", nil, &ops); err != nil {
			return err
		}
		running := map[string]bool{}
		for _, op := range ops {
			running[op.ID] = true
			if _, ok := seen[op.ID]; !ok {
				if len(seen) == 0 {
					fmt.Println("  Waiting for running operations before restarting (Ctrl-C stops waiting and restarts nothing):")
				}
				fmt.Printf("    %s, running for %s: hutch operations %s\n", operationSubject(op), time.Since(op.Started).Round(time.Second), op.ID)
			}
			seen[op.ID] = op
		}
		for id, op := range seen {
			if !running[id] {
				fmt.Printf("    ✓ %s finished\n", operationSubject(op))
				delete(seen, id)
			}
		}
		if len(ops) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
