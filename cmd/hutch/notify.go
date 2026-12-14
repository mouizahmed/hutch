package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func notifyCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "notify",
		Short:   "Test desktop or phone notifications",
		GroupID: "setup",
	}

	var testJSON bool
	testCmd := &cobra.Command{
		Use:   "test",
		Short: "Send a test notification: notify.command and Web Push to subscribed devices",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.NotifyTestResult
			if err := rpc.Call(ctx, sess, api.NotifyTest, struct{}{}, &res); err != nil {
				return err
			}
			if testJSON {
				return writeJSON(os.Stdout, res)
			}
			if res.Stdout != "" {
				fmt.Print(res.Stdout)
				if !strings.HasSuffix(res.Stdout, "\n") {
					fmt.Println()
				}
			}
			if res.Stderr != "" {
				fmt.Fprint(os.Stderr, res.Stderr)
				if !strings.HasSuffix(res.Stderr, "\n") {
					fmt.Fprintln(os.Stderr)
				}
			}
			var failed []string
			switch {
			case !res.Command:
				fmt.Println("notify.command isn't set.")
			case res.ExitCode < 0 && res.Error != "":
				failed = append(failed, "notify.command failed: "+res.Error)
			case res.ExitCode != 0:
				failed = append(failed, fmt.Sprintf("notify.command exited with status %d", res.ExitCode))
			default:
				fmt.Printf("notify.command exited with status %d.\n", res.ExitCode)
			}
			if p := res.Push; p.Devices > 0 {
				fmt.Printf("Web Push: sent to %d of %d device(s)", p.Sent, p.Devices)
				if p.Dropped > 0 {
					fmt.Printf(", dropped %d expired", p.Dropped)
				}
				fmt.Println(".")
				for _, e := range p.Errors {
					fmt.Fprintln(os.Stderr, "  "+e)
				}
				if len(p.Errors) > 0 {
					failed = append(failed, fmt.Sprintf("%d push(es) failed", len(p.Errors)))
				}
			} else {
				fmt.Println("Web Push: no device is subscribed (Notify this device, in the console's Config page).")
			}
			if len(failed) > 0 {
				return errors.New(strings.Join(failed, "; "))
			}
			return nil
		}),
	}
	testCmd.Flags().BoolVar(&testJSON, "json", false, "print as JSON")

	cmd.AddCommand(testCmd)
	return cmd
}
