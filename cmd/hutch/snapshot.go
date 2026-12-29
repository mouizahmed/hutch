package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
)

func snapshotCommands() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Keep copies of boxes by name, to start others from",
		Long: `Keep copies of boxes by name, to start others from.

A snapshot holds a box's files and, if it was running, its memory, as they were
when it was saved. It stays until you delete it, after the box changes or is gone
too. Start a box from it with hutch new --from <name>.`,
		GroupID: "boxes",
	}
	var detach bool
	save := &cobra.Command{
		Use:   "save <box> <name>",
		Short: "Save a box as it is now; a running one runs on",
		Args:  cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			p := api.SnapshotParams{Box: args[0], Name: args[1]}
			if detach {
				return v1Start(ctx, sess, "/v1/snapshots", p)
			}
			var sn api.Snapshot
			if err := v1Do(ctx, sess, http.MethodPost, "/v1/snapshots", p, &sn); err != nil {
				return err
			}
			fmt.Printf("%s saved from %s, %s\n  hutch new --from %s\n", sn.Name, sn.Box, mib(int(sn.SizeBytes>>20)), sn.Name)
			return nil
		}),
	}
	save.Flags().BoolVar(&detach, "detach", false, detachHelp)
	var env string
	var asJSON bool
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List snapshots",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			path := "/v1/snapshots"
			if env != "" {
				e, err := environmentFor(ctx, sess, env)
				if err != nil {
					return err
				}
				path += "?environment=" + url.QueryEscape(e.ID)
			}
			var all []api.Snapshot
			if err := v1Do(ctx, sess, http.MethodGet, path, nil, &all); err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(all)
			}
			return writeTable("SNAPSHOT\tBOX\tSIZE\tDISK\tMACHINE\tBUCKET\tCREATED", func(tw io.Writer) {
				for _, sn := range all {
					bucket := "no"
					if sn.InBucket {
						bucket = "yes"
					}
					fmt.Fprintf(tw, "%s\t%s\t%d vCPU, %s\t%s\t%s\t%s\t%s\n", sn.Name, sn.Box, sn.VCPUs, mib(sn.MemMiB), mib(int(sn.SizeBytes>>20)), sn.Machine, bucket, ago(sn.Created))
				}
			})
		}),
	}
	ls.Flags().StringVar(&env, "env", "", "only those of this environment, ID or slug")
	ls.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	rm := &cobra.Command{
		Use:   "rm <name>",
		Short: "Delete a snapshot and its backup; boxes started from it stay",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			r, err := v1Delete(ctx, sess, "/v1/snapshots/"+url.PathEscape(args[0]), false, false, "")
			if err != nil {
				return err
			}
			fmt.Println(args[0], "deleted")
			sayPending(r)
			return nil
		}),
	}
	cmd.AddCommand(save, ls, rm)
	return cmd
}
