package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// machineTailnetCommand shows, joins and leaves the lead's embedded Tailscale node.
func machineTailnetCommand() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "tailnet",
		Short: "Show the lead's own tailnet node, which serves the console, /v1 and previews on your tailnet",
		Long: `The lead can join your tailnet itself, as an embedded Tailscale node named
hutch-<machine>, with no tailscaled installed: the console, /v1 and box previews
are then reachable from your laptop or phone on the tailnet, alongside api.listen.
You still sign in to the console (hutch web prints a link).

  hutch machine tailnet                     its state and URL
  hutch machine tailnet up                  join, approving the node in a browser
  hutch machine tailnet up --auth-key -     join with an auth key read from stdin
  hutch machine tailnet down                leave: the node logs out and its listeners close

The node's state stays in the lead's database, so after hutch machine lead the
new lead is the same node, under the same name.`,
		Args: cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var st api.TailnetStatus
			if err := rpc.Call(ctx, sess, api.TailnetGet, struct{}{}, &st); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(os.Stdout, st)
			}
			printTailnet(st)
			return nil
		}),
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print as JSON")

	var authKey, controlURL string
	var wait time.Duration
	up := &cobra.Command{
		Use:   "up",
		Short: "Join the lead to your tailnet, with an auth key or by approving it in a browser",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			key, err := readAuthKey(authKey, os.Stdin)
			if err != nil {
				return err
			}
			var st api.TailnetStatus
			if err := rpc.Call(ctx, sess, api.TailnetUp, api.TailnetUpParams{AuthKey: key, ControlURL: controlURL}, &st); err != nil {
				return err
			}
			shown := ""
			deadline := time.Now().Add(wait)
			for st.State != api.TailnetRunning && st.State != api.TailnetError && time.Now().Before(deadline) {
				if st.AuthURL != "" && st.AuthURL != shown {
					fmt.Printf("To add %s to your tailnet, open:\n\n  %s\n\nWaiting for approval...\n", st.Hostname, st.AuthURL)
					shown = st.AuthURL
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Second):
				}
				if err := rpc.Call(ctx, sess, api.TailnetGet, struct{}{}, &st); err != nil {
					return err
				}
			}
			printTailnet(st)
			if st.State == api.TailnetRunning {
				fmt.Println("\nhutch web prints a sign-in link for it.")
			}
			return nil
		}),
	}
	up.Flags().StringVar(&authKey, "auth-key", "", "a Tailscale or Headscale auth key, or - to read it from stdin; stored sealed on the lead")
	up.Flags().StringVar(&controlURL, "control-url", "", "the coordination server, for Headscale (default: Tailscale's)")
	up.Flags().DurationVar(&wait, "wait", 5*time.Minute, "how long to wait for the node to join, or for you to approve it")

	down := &cobra.Command{
		Use:   "down",
		Short: "Leave the tailnet: the node logs out, its listeners close, and its state is deleted",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			if err := rpc.Call(ctx, sess, api.TailnetDown, struct{}{}, nil); err != nil {
				return err
			}
			fmt.Println("Left the tailnet; the console is reached by api.listen only.")
			return nil
		}),
	}
	c.AddCommand(up, down)
	return c
}

// readAuthKey is the --auth-key value, read from stdin when it's -.
func readAuthKey(flag string, stdin io.Reader) (string, error) {
	if flag != "-" {
		return strings.TrimSpace(flag), nil
	}
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	key := strings.TrimSpace(line)
	if key == "" {
		return "", errors.New("--auth-key -: no key on stdin")
	}
	return key, nil
}

func printTailnet(st api.TailnetStatus) {
	_ = writeTable("", func(tw io.Writer) {
		fmt.Fprintf(tw, "Tailnet\t%s\n", st.State)
		if st.Hostname != "" {
			fmt.Fprintf(tw, "Name\t%s\n", st.Hostname)
		}
		if st.DNSName != "" {
			fmt.Fprintf(tw, "MagicDNS\t%s\n", st.DNSName)
		}
		if len(st.IPs) > 0 {
			fmt.Fprintf(tw, "Addresses\t%s\n", strings.Join(st.IPs, ", "))
		}
		if st.URL != "" {
			fmt.Fprintf(tw, "Console\t%s\n", st.URL)
		}
		if st.AuthURL != "" {
			fmt.Fprintf(tw, "Approve at\t%s\n", st.AuthURL)
		}
		if st.ControlURL != "" {
			fmt.Fprintf(tw, "Control\t%s\n", st.ControlURL)
		}
		if st.Hostname != "" {
			fmt.Fprintf(tw, "Auth key\t%s\n", map[bool]string{true: "stored (sealed)", false: "none"}[st.AuthKeyStored])
		}
		if st.Error != "" {
			fmt.Fprintf(tw, "Error\t%s\n", st.Error)
		}
	})
	if st.State == api.TailnetOff {
		fmt.Println("Join with: hutch machine tailnet up")
	}
}
