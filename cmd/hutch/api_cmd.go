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
		createScopes      []string
		createBoxes       []string
		createEnvironment string
		createProfiles    []string
		createTTL         string
		createJSON        bool
	)
	tokenCreateCmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a scoped HTTP API bearer token",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var res api.TokenCreateResult
			err := rpc.Call(ctx, sess, api.TokenCreate, api.TokenCreateParams{
				Name:        args[0],
				Scopes:      createScopes,
				Boxes:       createBoxes,
				Environment: createEnvironment,
				Profiles:    createProfiles,
				TTL:         createTTL,
			}, &res)
			if err != nil {
				return err
			}
			if createJSON {
				return writeJSON(os.Stdout, res)
			}
			fmt.Printf("Created token %s (%s)\n", res.Token.Name, res.Token.ID)
			fmt.Printf("  Secret:  %s\n", res.Secret)
			fmt.Printf("  Scopes:  %s\n", strings.Join(res.Token.Scopes, ", "))
			if res.Token.Environment != "" {
				fmt.Printf("  Environment: %s\n", environmentSlug(ctx, sess)(res.Token.Environment))
			} else {
				fmt.Println("  Environment: all")
			}
			if len(res.Token.Boxes) > 0 {
				fmt.Printf("  Boxes:   %s\n", strings.Join(res.Token.Boxes, ", "))
			} else {
				fmt.Println("  Boxes:   all")
			}
			fmt.Printf("  Profiles: %s\n", tokenProfiles(res.Token.Profiles, "all", ", "))
			if res.Token.Expires != nil && !res.Token.Expires.IsZero() {
				fmt.Printf("  Expires: %s\n", res.Token.Expires.UTC().Format(time.RFC3339))
			}
			fmt.Println("\nSave this token now; it will not be shown again.")
			return nil
		}),
	}
	tokenCreateCmd.Flags().StringSliceVar(&createScopes, "scopes", []string{"admin"}, "comma-separated scopes: admin, boxes:read, boxes:write, exec, run, events, logins")
	tokenCreateCmd.Flags().StringSliceVar(&createBoxes, "boxes", nil, "optional box ID allowlist (default: all boxes)")
	tokenCreateCmd.Flags().StringVar(&createEnvironment, "env", "", "optional environment slug or repo (default: all environments)")
	tokenCreateCmd.Flags().StringSliceVar(&createProfiles, "profiles", nil, "optional credential profiles whose logins it may give boxes; not for admin tokens (default: all profiles)")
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
			slug := environmentSlug(ctx, sess)
			return writeTable("ID\tNAME\tSCOPES\tENVIRONMENT\tBOXES\tPROFILES\tEXPIRES\tLAST USED", func(w io.Writer) {
				for _, t := range tokens {
					environment := "*"
					if t.Environment != "" {
						environment = slug(t.Environment)
					}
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
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
						t.ID, t.Name, strings.Join(t.Scopes, ","), environment, boxes, tokenProfiles(t.Profiles, "*", ","), exp, lastUsed)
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

// tokenProfiles shows the credential profiles a token may use: all without a
// list, "none" for an empty one.
func tokenProfiles(profiles []string, all, sep string) string {
	switch {
	case profiles == nil:
		return all
	case len(profiles) == 0:
		return "none"
	}
	return strings.Join(profiles, sep)
}

func webCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "web",
		Short:   "Print a one-time signed-in URL for the Hutch Web Console",
		GroupID: "setup",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.WebLoginResult
			if err := rpc.Call(ctx, sess, api.WebLogin, struct{}{}, &res); err != nil {
				return err
			}
			listen := res.Listen
			if strings.HasPrefix(listen, ":") {
				listen = "127.0.0.1" + listen
			}
			fmt.Println("Hutch Web Console (one-time login link, expires in 2m)")
			if listen != "" {
				fmt.Printf("  URL: http://%s/#/login?code=%s\n", listen, res.Code)
			}
			if res.TailnetURL != "" {
				fmt.Printf("  Tailnet URL: %s#/login?code=%s\n", res.TailnetURL, res.Code)
			}
			if listen != "" && res.PreviewListen != "" {
				fmt.Printf("  Preview origin: http://%s\n", res.PreviewListen)
			}
			if target := machineTarget(); target != "" && (strings.HasPrefix(listen, "127.0.0.1:") || strings.HasPrefix(listen, "localhost:")) {
				_, port, _ := strings.Cut(listen, ":")
				tunnel := fmt.Sprintf("ssh -N -L %s:127.0.0.1:%s", port, port)
				if res.PreviewListen != "" && (strings.HasPrefix(res.PreviewListen, "127.0.0.1:") || strings.HasPrefix(res.PreviewListen, "localhost:")) {
					_, pport, _ := strings.Cut(res.PreviewListen, ":")
					tunnel += fmt.Sprintf(" -L %s:127.0.0.1:%s", pport, pport)
				}
				fmt.Printf("  SSH tunnel: %s %s\n", tunnel, target)
			}
			return nil
		}),
	}
	return cmd
}
