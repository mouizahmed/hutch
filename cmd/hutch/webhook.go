package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func webhookCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "webhook",
		Short: "Send box events to URLs, signed",
		Long: `Send box events to URLs: each delivery is a POST of one hutch events --json
line, with the headers Hutch-Event (the event below it matched), Hutch-Delivery
(the same on each retry) and Hutch-Signature: "t=<unix time>,v1=<hex HMAC-SHA256
of the time, a dot and the body, keyed with the endpoint's secret>".

The events: created, asleep, awake, removed (a box), failed (a box failed or
crashed), attention and finished. A delivery that doesn't get a 2xx answer is
tried 5 times over about 7 minutes; a hutchd restart drops the ones still waiting.`,
		GroupID: "setup",
	}

	var (
		events  []string
		secret  string
		addJSON bool
	)
	addCmd := &cobra.Command{
		Use:   "add <url>",
		Short: "Add an endpoint, and print its secret once",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var res api.WebhookAddResult
			if err := rpc.Call(ctx, sess, api.WebhookAdd, api.WebhookAddParams{URL: args[0], Events: events, Secret: secret}, &res); err != nil {
				return err
			}
			if addJSON {
				return writeJSON(os.Stdout, res)
			}
			fmt.Printf("Added webhook %s for %s\n", res.Webhook.ID, webhookEvents(res.Webhook))
			fmt.Printf("  Secret: %s\n", res.Secret)
			fmt.Println("\nSave this secret now; it will not be shown again.")
			return nil
		}),
	}
	addCmd.Flags().StringSliceVar(&events, "events", nil, "comma-separated events to send: "+strings.Join(api.WebhookEvents, ", ")+" (default: all)")
	addCmd.Flags().StringVar(&secret, "secret", "", "the secret to sign with (default: a new one)")
	addCmd.Flags().BoolVar(&addJSON, "json", false, "print as JSON")

	var lsJSON bool
	lsCmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List endpoints and their last delivery",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var hooks []api.Webhook
			if err := rpc.Call(ctx, sess, api.WebhookList, struct{}{}, &hooks); err != nil {
				return err
			}
			if lsJSON {
				if hooks == nil {
					hooks = []api.Webhook{}
				}
				return writeJSON(os.Stdout, hooks)
			}
			if len(hooks) == 0 {
				fmt.Println("No webhooks. Add one with: hutch webhook add <url>")
				return nil
			}
			return writeTable("ID\tURL\tEVENTS\tLAST DELIVERY", func(w io.Writer) {
				for _, h := range hooks {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", h.ID, h.URL, webhookEvents(h), lastDelivery(h))
				}
			})
		}),
	}
	lsCmd.Flags().BoolVar(&lsJSON, "json", false, "print as JSON")

	rmCmd := &cobra.Command{
		Use:     "rm <id>",
		Aliases: []string{"delete"},
		Short:   "Remove an endpoint",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := rpc.Call(ctx, sess, api.WebhookRm, api.IDParams{ID: args[0]}, nil); err != nil {
				return err
			}
			fmt.Printf("Removed webhook %s.\n", args[0])
			return nil
		}),
	}

	testCmd := &cobra.Command{
		Use:   "test <id>",
		Short: `Send an endpoint a "test" event now, once`,
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var h api.Webhook
			if err := rpc.Call(ctx, sess, api.WebhookTest, api.IDParams{ID: args[0]}, &h); err != nil {
				return err
			}
			if h.LastError != "" {
				return fmt.Errorf("%s: %s", h.URL, h.LastError)
			}
			fmt.Printf("%s took the test event (%d).\n", h.URL, h.LastStatus)
			return nil
		}),
	}

	cmd.AddCommand(addCmd, lsCmd, rmCmd, testCmd)
	return cmd
}

func webhookEvents(h api.Webhook) string {
	if len(h.Events) == 0 {
		return "all events"
	}
	return strings.Join(h.Events, ",")
}

func lastDelivery(h api.Webhook) string {
	switch {
	case h.LastAt == nil:
		return "-"
	case h.LastError != "":
		return fmt.Sprintf("failed %s: %s", ago(*h.LastAt), h.LastError)
	}
	return fmt.Sprintf("%d %s", h.LastStatus, ago(*h.LastAt))
}
