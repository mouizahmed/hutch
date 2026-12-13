package main

import (
	"context"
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
		Short: "Run notify.command with a test event now, once",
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
			if !res.OK {
				if res.ExitCode < 0 && res.Error != "" {
					return fmt.Errorf("notify.command failed: %s", res.Error)
				}
				return fmt.Errorf("notify.command exited with status %d", res.ExitCode)
			}
			fmt.Printf("notify.command exited with status %d.\n", res.ExitCode)
			return nil
		}),
	}
	testCmd.Flags().BoolVar(&testJSON, "json", false, "print as JSON")

	cmd.AddCommand(testCmd)
	return cmd
}
