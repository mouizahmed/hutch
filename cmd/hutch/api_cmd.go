package main

import (
	"context"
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

func apiCommands() *cobra.Command {
	apiCmd := &cobra.Command{
		Use:     "api",
		Short:   "Manage the HTTP API and scoped bearer tokens",
		GroupID: "setup",
	}

	var statusJSON bool
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show whether the HTTP API is active and its listen address",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var info api.APIInfoResult
			if err := rpc.Call(ctx, sess, api.APIInfo, struct{}{}, &info); err != nil {
				return err
			}
			if statusJSON {
				return writeJSON(os.Stdout, info)
			}
			if info.Active {
				fmt.Printf("HTTP API: active (%s)\n", info.Listen)
				return nil
			}
			fmt.Println("HTTP API: disabled")
			if info.Listen != "" {
				fmt.Printf("Configured listen address: %s (restart hutchd to apply)\n", info.Listen)
			} else {
				fmt.Println("Enable with: hutch config set --machine api.listen 127.0.0.1:7420")
			}
			return nil
		}),
	}
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "print as JSON")

	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Create, list, and revoke HTTP API bearer tokens",
	}

	var (
		createScopes []string
		createBoxes  []string
		createTTL    string
		createJSON   bool
	)
	tokenCreateCmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a scoped HTTP API bearer token",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var res api.TokenCreateResult
			err := rpc.Call(ctx, sess, api.TokenCreate, api.TokenCreateParams{
				Name:   args[0],
				Scopes: createScopes,
				Boxes:  createBoxes,
				TTL:    createTTL,
			}, &res)
			if err != nil {
				return err
			}
			if createJSON {
				return writeJSON(os.Stdout, res)
			}
			fmt.Printf("Created token %s (%s)\n", res.Token.Name, res.Token.ID)
			fmt.Printf("  Secret: %s\n", res.Secret)
			fmt.Printf("  Scopes: %s\n", strings.Join(res.Token.Scopes, ", "))
			if len(res.Token.Boxes) > 0 {
				fmt.Printf("  Boxes:  %s\n", strings.Join(res.Token.Boxes, ", "))
			} else {
				fmt.Println("  Boxes:  all")
			}
			if res.Token.Expires != nil && !res.Token.Expires.IsZero() {
				fmt.Printf("  Expires: %s\n", res.Token.Expires.UTC().Format(time.RFC3339))
			}
			fmt.Println("\nSave this token now; it will not be shown again.")
			return nil
		}),
	}
	tokenCreateCmd.Flags().StringSliceVar(&createScopes, "scopes", []string{"admin"}, "comma-separated scopes: admin, boxes:read, boxes:write, exec, run, events")
	tokenCreateCmd.Flags().StringSliceVar(&createBoxes, "boxes", nil, "optional box ID allowlist (default: all boxes)")
	tokenCreateCmd.Flags().StringVar(&createTTL, "ttl", "", "optional expiration duration, like 24h or 720h")
	tokenCreateCmd.Flags().BoolVar(&createJSON, "json", false, "print as JSON")

	var listJSON bool
	tokenListCmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List HTTP API bearer tokens",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var tokens []api.APIToken
			if err := rpc.Call(ctx, sess, api.TokenList, struct{}{}, &tokens); err != nil {
				return err
			}
			if listJSON {
				if tokens == nil {
					tokens = []api.APIToken{}
				}
				return writeJSON(os.Stdout, tokens)
			}
			if len(tokens) == 0 {
				fmt.Println("No API tokens configured. Create one with: hutch api token create <name>")
				return nil
			}
			return writeTable("ID\tNAME\tSCOPES\tBOXES\tEXPIRES\tLAST USED", func(w io.Writer) {
				for _, t := range tokens {
					boxes := "*"
					if len(t.Boxes) > 0 {
						boxes = strings.Join(t.Boxes, ",")
					}
					exp := "never"
					if t.Expires != nil && !t.Expires.IsZero() {
						if d := time.Until(*t.Expires).Round(time.Minute); d > 0 {
							exp = "in " + d.String()
						} else {
							exp = "expired"
						}
					}
					lastUsed := "-"
					if t.LastUsed != nil && !t.LastUsed.IsZero() {
						lastUsed = ago(*t.LastUsed)
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
						t.ID, t.Name, strings.Join(t.Scopes, ","), boxes, exp, lastUsed)
				}
			})
		}),
	}
	tokenListCmd.Flags().BoolVar(&listJSON, "json", false, "print as JSON")

	tokenRmCmd := &cobra.Command{
		Use:     "rm <id>",
		Aliases: []string{"delete"},
		Short:   "Revoke an HTTP API bearer token",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := rpc.Call(ctx, sess, api.TokenRm, api.IDParams{ID: args[0]}, nil); err != nil {
				return err
			}
			fmt.Printf("Removed token %s.\n", args[0])
			return nil
		}),
	}

	tokenCmd.AddCommand(tokenCreateCmd, tokenListCmd, tokenRmCmd)
	apiCmd.AddCommand(statusCmd, tokenCmd)
	return apiCmd
}
